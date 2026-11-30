package render

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/noomz/artifact-host/internal/domain"
)

// Thumbnail bounds (V20).
const (
	Width  = 1280
	Height = 800
	MaxPNG = 512 << 10
)

// DefaultTimeout bounds one job (V19).
const DefaultTimeout = 15 * time.Second

// ErrInterrupted means the browser went away or stopped answering partway
// through a job: the DevTools connection closed, or the job ran out of time.
// It wraps domain.ErrUnavailable. Unlike a sidecar that never answered, the
// page may be the cause, so the worker retries it only a few times.
var ErrInterrupted = fmt.Errorf("%w: render interrupted", domain.ErrUnavailable)

// OpenFunc reads one file of the version being drawn, by the URL path the
// page asked for. A missing file is domain.ErrNotFound.
type OpenFunc func(ctx context.Context, path string) (io.ReadCloser, string, error)

// Report is what one job's page asked for and what ah did with it. Denied
// names URLs, so a Report is for tests and debugging; log Summary instead.
type Report struct {
	Requests int
	Own      int
	CDN      int
	// Refused counts every denial by reason; Denied keeps the first
	// maxDenied of them.
	Refused map[string]int
	Denied  []Denial
}

// maxDenied bounds the denials a Report keeps, so a page that floods ah
// with requests does not grow its memory.
const maxDenied = 50

// Denial is one request or target the job refused, and why.
type Denial struct {
	URL    string
	Reason string
}

// Summary counts the report without naming any URL.
func (r Report) Summary() string {
	keys := make([]string, 0, len(r.Refused))
	total := 0
	for k, n := range r.Refused {
		keys = append(keys, k)
		total += n
	}
	sort.Strings(keys)
	var b strings.Builder
	fmt.Fprintf(&b, "requests=%d own=%d cdn=%d denied=%d", r.Requests, r.Own, r.CDN, total)
	for _, k := range keys {
		fmt.Fprintf(&b, " [%s]=%d", k, r.Refused[k])
	}
	return b.String()
}

// Renderer draws pages in the headless Chromium sidecar, one job at a time.
type Renderer struct {
	Limits  Limits
	Timeout time.Duration
	// Settle is how long the page must make no request, after its load
	// event, before it is drawn.
	Settle time.Duration

	port     string
	devtools *http.Client
	cdn      *http.Client
	mu       sync.Mutex
}

// New returns a renderer for the sidecar's DevTools endpoint, as
// ARTIFACT_HOST_RENDERER_URL names it: http://host:port.
func New(raw string) (*Renderer, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.Port() == "" || u.Hostname() == "" || (u.Path != "" && u.Path != "/") {
		return nil, fmt.Errorf("renderer URL %q: want http://host:port", raw)
	}
	addr := u.Host
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	// Chrome answers DevTools only to a Host of localhost or an IP, so every
	// DevTools URL names localhost and the transport dials the sidecar.
	devtools := &http.Client{Transport: &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, addr)
		},
	}}
	return &Renderer{
		Limits:   DefaultLimits,
		Timeout:  DefaultTimeout,
		Settle:   500 * time.Millisecond,
		port:     u.Port(),
		devtools: devtools,
		cdn:      newCDNClient(nil),
	}, nil
}

// Render draws the page at the root of site's synthetic origin, answering
// its own requests through open, and returns a PNG of at most Width by
// Height and MaxPNG bytes. An error wrapping domain.ErrUnavailable means the
// sidecar did not answer, so the job may be retried; one wrapping
// ErrInterrupted means it was lost partway.
func (r *Renderer) Render(parent context.Context, site domain.SiteID, open OpenFunc) ([]byte, Report, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ctx, cancel := context.WithTimeout(parent, r.Timeout)
	defer cancel()
	ws, err := r.browserURL(ctx)
	if err != nil {
		return nil, Report{}, fmt.Errorf("%w: renderer: %v", domain.ErrUnavailable, err)
	}
	j := newJob(ctx, r, site, open)
	c, err := dialCDP(ctx, ws, r.devtools, j.event)
	if err != nil {
		return nil, Report{}, fmt.Errorf("%w: renderer: %v", domain.ErrUnavailable, err)
	}
	j.c = c
	out, err := j.run(ctx)
	lost := c.closed() || errors.Is(err, context.DeadlineExceeded)
	// The job ends here: its requests in flight are cancelled, the browser
	// context goes with the connection, and no handler outlives the call.
	cancel()
	c.close()
	j.wg.Wait()
	if err != nil && lost && parent.Err() == nil {
		err = fmt.Errorf("%w: %v", ErrInterrupted, err)
	}
	return out, j.report(), err
}

// browserURL asks the sidecar for its browser's DevTools websocket.
func (r *Renderer) browserURL(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost:"+r.port+"/json/version", nil)
	if err != nil {
		return "", err
	}
	res, err := r.devtools.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	var v struct {
		URL string `json:"webSocketDebuggerUrl"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&v); err != nil {
		return "", err
	}
	u, err := url.Parse(v.URL)
	if err != nil || !strings.HasPrefix(u.Path, "/devtools/browser/") {
		return "", fmt.Errorf("bad debugger URL %q", v.URL)
	}
	return "ws://localhost:" + r.port + u.Path, nil
}

// job is one render: one browser context, one page, and every target the
// page starts.
type job struct {
	r    *Renderer
	site domain.SiteID
	open OpenFunc
	ctx  context.Context
	c    *conn
	b    *budget
	wg   sync.WaitGroup

	created  chan struct{} // closed once mainTarget is set
	ready    chan string   // the page's session, once it is intercepted
	failed   chan error    // the first error that ends the job
	loaded   chan struct{} // closed on the page's load event
	spent    chan struct{} // closed when the page passes Limits.Requests
	activity chan struct{} // poked when a request starts or ends

	mu          sync.Mutex
	browserCtx  string
	mainTarget  string
	mainSession string
	loadOnce    sync.Once
	spendOnce   sync.Once
	inflight    int
	rep         Report
}

func newJob(ctx context.Context, r *Renderer, site domain.SiteID, open OpenFunc) *job {
	return &job{
		r: r, site: site, open: open, ctx: ctx, b: newBudget(r.Limits),
		created:  make(chan struct{}),
		ready:    make(chan string, 1),
		failed:   make(chan error, 1),
		loaded:   make(chan struct{}),
		spent:    make(chan struct{}),
		activity: make(chan struct{}, 1),
	}
}

func (j *job) fail(err error) {
	select {
	case j.failed <- err:
	default:
	}
}

func (j *job) report() Report {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := j.rep
	out.Denied = append([]Denial(nil), j.rep.Denied...)
	out.Refused = make(map[string]int, len(j.rep.Refused))
	for k, n := range j.rep.Refused {
		out.Refused[k] = n
	}
	return out
}

func (j *job) deny(raw, reason string) {
	if len(raw) > 200 {
		raw = raw[:200]
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.rep.Refused == nil {
		j.rep.Refused = map[string]int{}
	}
	j.rep.Refused[reason]++
	if len(j.rep.Denied) < maxDenied {
		j.rep.Denied = append(j.rep.Denied, Denial{URL: raw, Reason: reason})
	}
}

// pausedRequest is what ah reads of a Fetch.requestPaused event. Decoding
// it on the read loop drops the rest, such as post data, before a handler
// holds it.
type pausedRequest struct {
	ID      string `json:"requestId"`
	Request struct {
		URL     string            `json:"url"`
		Method  string            `json:"method"`
		Headers map[string]string `json:"headers"`
	} `json:"request"`
}

// event runs on the connection's read loop, so anything that calls Chrome
// runs in its own goroutine. It admits each target and request against the
// job's caps before it starts one, so a page cannot make ah hold more than
// Limits.Targets plus Limits.Requests handlers, and a flood past them costs
// one decode each.
func (j *job) event(m message) {
	switch m.Method {
	case "Target.attachedToTarget":
		if !j.b.target() {
			var p struct {
				Target targetInfo `json:"targetInfo"`
			}
			_ = json.Unmarshal(m.Params, &p)
			j.deny(p.Target.URL, "cap: targets")
			return
		}
		j.spawn(func() { j.attached(m.Params) })
	case "Fetch.requestPaused":
		var p pausedRequest
		if err := json.Unmarshal(m.Params, &p); err != nil {
			return
		}
		if !j.b.request() {
			// Left paused: the job ends and its browser context goes.
			j.mu.Lock()
			j.rep.Requests++
			j.mu.Unlock()
			j.deny(p.Request.URL, "cap: requests")
			j.spendOnce.Do(func() { close(j.spent) })
			return
		}
		done := j.track()
		j.spawn(func() {
			defer done()
			j.paused(m.SessionID, p)
		})
	case "Page.loadEventFired":
		if j.isMain(m.SessionID) {
			j.loadOnce.Do(func() { close(j.loaded) })
		}
	case "Inspector.targetCrashed":
		if j.isMain(m.SessionID) {
			j.fail(errors.New("render: page crashed"))
		}
	}
}

func (j *job) spawn(f func()) {
	j.wg.Add(1)
	go func() {
		defer j.wg.Done()
		f()
	}()
}

func (j *job) isMain(session string) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return session != "" && session == j.mainSession
}

// autoAttach makes Chrome attach ah to every target the session starts,
// paused until ah has intercepted it. Tabs and the browser are not targets a
// page starts.
var autoAttach = map[string]any{
	"autoAttach":             true,
	"waitForDebuggerOnStart": true,
	"flatten":                true,
	"filter":                 []map[string]any{{"type": "browser", "exclude": true}, {"type": "tab", "exclude": true}, {}},
}

func (j *job) run(ctx context.Context) ([]byte, error) {
	var bc struct {
		ID string `json:"browserContextId"`
	}
	if err := j.c.call(ctx, "", "Target.createBrowserContext", map[string]any{"disposeOnDetach": true}, &bc); err != nil {
		return nil, err
	}
	j.mu.Lock()
	j.browserCtx = bc.ID
	j.mu.Unlock()
	defer func() {
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		_ = j.c.call(dctx, "", "Target.disposeBrowserContext", map[string]any{"browserContextId": bc.ID}, nil)
	}()
	if err := j.c.call(ctx, "", "Target.setAutoAttach", autoAttach, nil); err != nil {
		return nil, err
	}
	var t struct {
		ID string `json:"targetId"`
	}
	if err := j.c.call(ctx, "", "Target.createTarget", map[string]any{"url": "about:blank", "browserContextId": bc.ID}, &t); err != nil {
		return nil, err
	}
	j.mu.Lock()
	j.mainTarget = t.ID
	j.mu.Unlock()
	close(j.created)

	var session string
	select {
	case session = <-j.ready:
	case err := <-j.failed:
		return nil, err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	var nav struct {
		ErrorText string `json:"errorText"`
	}
	if err := j.c.call(ctx, session, "Page.navigate", map[string]any{"url": Origin(j.site) + "/"}, &nav); err != nil {
		return nil, err
	}
	if nav.ErrorText != "" {
		return nil, fmt.Errorf("render: navigate: %s", nav.ErrorText)
	}
	if err := j.settle(ctx); err != nil {
		return nil, err
	}
	return j.capture(ctx, session)
}

// settle waits for the page's load event, or for the page to pass its
// request cap, and then for Settle with no request in flight. A page that
// never settles is drawn as it stands at three quarters of the job's time.
func (j *job) settle(ctx context.Context) error {
	deadline := time.NewTimer(j.r.Timeout * 3 / 4)
	defer deadline.Stop()
	select {
	case <-j.loaded:
	case <-j.spent:
	case <-deadline.C:
		return nil
	case err := <-j.failed:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
	quiet := time.NewTimer(j.r.Settle)
	defer quiet.Stop()
	for {
		select {
		case <-j.activity:
			quiet.Reset(j.r.Settle)
		case <-quiet.C:
			j.mu.Lock()
			idle := j.inflight == 0
			j.mu.Unlock()
			if idle {
				return nil
			}
			quiet.Reset(j.r.Settle)
		case <-deadline.C:
			return nil
		case err := <-j.failed:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// track counts a request in flight until the returned func runs.
func (j *job) track() (done func()) {
	j.mu.Lock()
	j.inflight++
	j.rep.Requests++
	j.mu.Unlock()
	j.poke()
	return func() {
		j.mu.Lock()
		j.inflight--
		j.mu.Unlock()
		j.poke()
	}
}

func (j *job) poke() {
	select {
	case j.activity <- struct{}{}:
	default:
	}
}

// capture takes the screenshot, and a half-scale one when the first is over
// MaxPNG.
func (j *job) capture(ctx context.Context, session string) ([]byte, error) {
	for _, scale := range []float64{1, 0.5} {
		var shot struct {
			Data string `json:"data"`
		}
		params := map[string]any{"format": "png"}
		if scale != 1 {
			params["clip"] = map[string]any{"x": 0, "y": 0, "width": Width, "height": Height, "scale": scale}
		}
		if err := j.c.call(ctx, session, "Page.captureScreenshot", params, &shot); err != nil {
			return nil, err
		}
		b, err := base64.StdEncoding.DecodeString(shot.Data)
		if err != nil {
			return nil, err
		}
		if len(b) <= MaxPNG {
			return b, CheckPNG(b)
		}
	}
	return nil, errors.New("render: screenshot over the size limit at half scale")
}

// CheckPNG reports whether b is a PNG within the thumbnail bounds.
func CheckPNG(b []byte) error {
	if len(b) > MaxPNG {
		return fmt.Errorf("render: PNG is %d bytes, over %d", len(b), MaxPNG)
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(b))
	if err != nil {
		return fmt.Errorf("render: not a PNG: %w", err)
	}
	if cfg.Width < 1 || cfg.Height < 1 || cfg.Width > Width || cfg.Height > Height {
		return fmt.Errorf("render: PNG is %dx%d, over %dx%d", cfg.Width, cfg.Height, Width, Height)
	}
	return nil
}

type targetInfo struct {
	ID         string `json:"targetId"`
	Type       string `json:"type"`
	URL        string `json:"url"`
	BrowserCtx string `json:"browserContextId"`
}

// attached intercepts a target before it runs (V19). The job's page and
// everything it starts get Fetch and auto-attach before they resume; a
// popup is closed and a service worker never resumes. A target that cannot
// be intercepted stays paused, so it never runs.
func (j *job) attached(raw json.RawMessage) {
	var p struct {
		Session string     `json:"sessionId"`
		Target  targetInfo `json:"targetInfo"`
		Waiting bool       `json:"waitingForDebugger"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return
	}
	j.mu.Lock()
	ours := p.Target.BrowserCtx == j.browserCtx
	j.mu.Unlock()
	if !ours && !p.Waiting {
		// Already running before the job and outside its context.
		_ = j.c.call(j.ctx, "", "Target.detachFromTarget", map[string]any{"sessionId": p.Session}, nil)
		return
	}
	main := false
	switch p.Target.Type {
	case "page":
		select {
		case <-j.created:
		case <-j.ctx.Done():
			return
		}
		j.mu.Lock()
		main = p.Target.ID == j.mainTarget
		if main {
			j.mainSession = p.Session
		}
		j.mu.Unlock()
		if !main {
			// A popup can share the page's process, so it must not stay
			// paused: it is intercepted, resumed, and closed.
			j.deny(p.Target.URL, "popup")
			_ = j.intercept(p.Session, p.Target.Type, false)
			_ = j.c.call(j.ctx, "", "Target.closeTarget", map[string]any{"targetId": p.Target.ID}, nil)
			return
		}
	case "service_worker":
		j.deny(p.Target.URL, "service worker")
		return
	}
	if err := j.intercept(p.Session, p.Target.Type, main); err != nil {
		if main {
			j.fail(err)
		}
		j.deny(p.Target.URL, "not intercepted: "+p.Target.Type+": "+err.Error())
		return
	}
	if main {
		j.ready <- p.Session
	}
}

// noFetchDomain are target types Chrome gives no Fetch domain. Their
// requests pause on the Fetch of the page that started them instead.
var noFetchDomain = map[string]bool{"worker": true}

func (j *job) intercept(session, typ string, main bool) error {
	type step struct {
		method string
		params any
	}
	var steps []step
	if !noFetchDomain[typ] {
		steps = append(steps, step{"Fetch.enable", map[string]any{"patterns": []map[string]any{{"urlPattern": "*", "requestStage": "Request"}}}})
	}
	steps = append(steps, step{"Target.setAutoAttach", autoAttach})
	if main {
		steps = append(steps,
			step{"Page.enable", nil},
			step{"Emulation.setDeviceMetricsOverride", map[string]any{"width": Width, "height": Height, "deviceScaleFactor": 1, "mobile": false}},
		)
	}
	steps = append(steps, step{"Runtime.runIfWaitingForDebugger", nil})
	for _, s := range steps {
		if err := j.c.call(j.ctx, session, s.method, s.params, nil); err != nil {
			return err
		}
	}
	return nil
}

// paused answers one request the page made: from the pinned version, from
// a listed CDN, or failed. Every admitted request gets an answer.
func (j *job) paused(session string, p pausedRequest) {
	u := p.Request.URL
	for k := range p.Request.Headers {
		if strings.EqualFold(k, "Service-Worker") {
			j.failRequest(session, p.ID, u, "service worker")
			return
		}
	}
	route, parsed := classify(p.Request.Method, u, j.site)
	var res response
	var err error
	switch route {
	case own:
		res, err = j.serveOwn(p.Request.Method, parsed)
	case cdn:
		res, err = fetchCDN(j.ctx, j.r.cdn, j.b, parsed)
	default:
		j.failRequest(session, p.ID, u, "off list")
		return
	}
	if err != nil {
		reason := "fetch failed"
		if errors.Is(err, errCap) || errors.Is(err, errRedirect) {
			reason = strings.TrimPrefix(err.Error(), "render: ")
		}
		j.failRequest(session, p.ID, u, reason)
		return
	}
	j.mu.Lock()
	if route == own {
		j.rep.Own++
	} else {
		j.rep.CDN++
	}
	j.mu.Unlock()
	headers := make([]map[string]string, 0, len(res.header))
	for _, h := range res.header {
		headers = append(headers, map[string]string{"name": h[0], "value": h[1]})
	}
	_ = j.c.call(j.ctx, session, "Fetch.fulfillRequest", map[string]any{
		"requestId":       p.ID,
		"responseCode":    res.status,
		"responseHeaders": headers,
		"body":            base64.StdEncoding.EncodeToString(res.body),
	}, nil)
}

func (j *job) serveOwn(method string, u *url.URL) (response, error) {
	release, err := j.b.slot(j.ctx)
	if err != nil {
		return response{}, err
	}
	defer release()
	body, ctype, err := j.open(j.ctx, u.Path)
	if errors.Is(err, domain.ErrNotFound) || errors.Is(err, domain.ErrInvalid) {
		return response{status: http.StatusNotFound, header: [][2]string{{"Content-Type", "text/plain; charset=utf-8"}}}, nil
	}
	if err != nil {
		return response{}, err
	}
	defer body.Close()
	res := response{status: http.StatusOK, header: [][2]string{{"Content-Type", ctype}}}
	if method == http.MethodHead {
		return res, nil
	}
	res.body, err = j.b.readBody(body)
	return res, err
}

func (j *job) failRequest(session, id, raw, reason string) {
	j.deny(raw, reason)
	_ = j.c.call(j.ctx, session, "Fetch.failRequest", map[string]any{"requestId": id, "errorReason": "BlockedByClient"}, nil)
}
