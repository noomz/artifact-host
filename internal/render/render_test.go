package render

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/noomz/artifact-host/internal/domain"
)

// fakeChrome plays the browser side of one job: it attaches a page, a
// popup, a worker, a service worker, and a target from before the job, then
// pauses the requests in reqs on the page and records every command.
type fakeChrome struct {
	t    *testing.T
	reqs []fakeReq
	shot []byte
	// hangUp closes the connection when the page navigates, as a browser
	// that crashes or restarts mid-job does.
	hangUp bool

	mu       sync.Mutex
	calls    []call
	answered map[string][]string // request id -> Fetch methods that answered it
	bodies   map[string]string
	codes    map[string]int
	allDone  chan struct{}
}

type fakeReq struct {
	url, method string
	headers     map[string]string
}

type call struct{ session, method string }

func newFakeChrome(t *testing.T, reqs []fakeReq) *fakeChrome {
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, Width, Height))); err != nil {
		t.Fatal(err)
	}
	return &fakeChrome{t: t, reqs: reqs, shot: buf.Bytes(), answered: map[string][]string{}, bodies: map[string]string{}, codes: map[string]int{}, allDone: make(chan struct{})}
}

func (f *fakeChrome) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/json/version" {
		if !strings.HasPrefix(r.Host, "localhost:") {
			http.Error(w, "Host header is specified and is not an IP address or localhost.", 500)
			return
		}
		fmt.Fprint(w, `{"webSocketDebuggerUrl": "ws://localhost/devtools/browser/fake"}`)
		return
	}
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	ws.SetReadLimit(maxMessage)
	defer ws.CloseNow()
	ctx := r.Context()
	var wmu sync.Mutex
	send := func(v any) {
		b, _ := json.Marshal(v)
		wmu.Lock()
		defer wmu.Unlock()
		_ = ws.Write(ctx, websocket.MessageText, b)
	}
	event := func(session, method string, params any) {
		send(map[string]any{"method": method, "params": params, "sessionId": session})
	}
	attach := func(session, id, typ, bctx string, waiting bool) {
		event("", "Target.attachedToTarget", map[string]any{
			"sessionId":          session,
			"targetInfo":         map[string]any{"targetId": id, "type": typ, "url": "https://x/" + id, "browserContextId": bctx},
			"waitingForDebugger": waiting,
		})
	}
	for {
		_, data, err := ws.Read(ctx)
		if err != nil {
			return
		}
		var m message
		if err := json.Unmarshal(data, &m); err != nil {
			f.t.Errorf("bad command %s", data)
			return
		}
		f.mu.Lock()
		f.calls = append(f.calls, call{m.SessionID, m.Method})
		f.mu.Unlock()
		result := map[string]any{}
		var after func() // events Chrome sends once it has replied
		switch m.Method {
		case "Target.createBrowserContext":
			result["browserContextId"] = "ctx"
		case "Target.createTarget":
			result["targetId"] = "main"
			after = func() { attach("s-main", "main", "page", "ctx", true) }
		case "Runtime.runIfWaitingForDebugger":
			if m.SessionID == "s-main" {
				after = func() {
					attach("s-old", "old", "page", "other", false)
					attach("s-pop", "pop", "page", "ctx", true)
					attach("s-w", "w", "worker", "ctx", true)
					attach("s-sw", "sw", "service_worker", "ctx", true)
				}
			}
		case "Fetch.enable":
			if m.SessionID == "s-w" {
				send(map[string]any{"id": m.ID, "error": map[string]any{"code": -32601, "message": "'Fetch.enable' wasn't found"}})
				continue
			}
		case "Page.navigate":
			if f.hangUp {
				return
			}
			after = func() {
				for i, r := range f.reqs {
					event("s-main", "Fetch.requestPaused", map[string]any{
						"requestId": fmt.Sprint(i),
						"request":   map[string]any{"url": r.url, "method": r.method, "headers": r.headers},
					})
				}
			}
		case "Fetch.fulfillRequest", "Fetch.failRequest":
			var p struct {
				ID   string `json:"requestId"`
				Code int    `json:"responseCode"`
				Body string `json:"body"`
			}
			_ = json.Unmarshal(m.Params, &p)
			b, _ := base64.StdEncoding.DecodeString(p.Body)
			f.mu.Lock()
			f.answered[p.ID] = append(f.answered[p.ID], m.Method)
			f.bodies[p.ID], f.codes[p.ID] = string(b), p.Code
			if len(f.answered) == len(f.reqs) {
				close(f.allDone)
				after = func() { event("s-main", "Page.loadEventFired", map[string]any{}) }
			}
			f.mu.Unlock()
		case "Page.captureScreenshot":
			result["data"] = base64.StdEncoding.EncodeToString(f.shot)
		}
		send(map[string]any{"id": m.ID, "result": result, "sessionId": m.SessionID})
		if after != nil {
			after()
		}
	}
}

// index is the position of the first call of method on session, or -1.
func (f *fakeChrome) index(session, method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, c := range f.calls {
		if c.session == session && c.method == method {
			return i
		}
	}
	return -1
}

func runFake(t *testing.T, reqs []fakeReq, files map[string]string) (*fakeChrome, Report) {
	t.Helper()
	f := newFakeChrome(t, reqs)
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	defer srv.Close()
	r, err := New(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	r.Settle = 10 * time.Millisecond
	open := func(_ context.Context, p string) (io.ReadCloser, string, error) {
		body, ok := files[strings.TrimPrefix(p, "/")]
		if !ok {
			return nil, "", domain.ErrNotFound
		}
		return io.NopCloser(strings.NewReader(body)), "text/html", nil
	}
	shot, rep, err := r.Render(context.Background(), "abc", open)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(shot, f.shot) {
		t.Fatal("screenshot not returned")
	}
	return f, rep
}

func TestRenderInterceptsEveryTargetBeforeItRuns(t *testing.T) {
	f, rep := runFake(t, []fakeReq{{url: "https://abc.render.invalid/", method: "GET"}}, map[string]string{"": "hi"})
	for _, s := range []string{"s-main", "s-pop"} {
		fetch, attach, run := f.index(s, "Fetch.enable"), f.index(s, "Target.setAutoAttach"), f.index(s, "Runtime.runIfWaitingForDebugger")
		if fetch < 0 || attach < fetch || run < attach {
			t.Errorf("%s: Fetch.enable at %d, setAutoAttach at %d, resume at %d; want them in that order", s, fetch, attach, run)
		}
	}
	// Chrome has no Fetch on a dedicated worker: its requests pause on the
	// page. It still gets auto-attach before it resumes.
	if attach, run := f.index("s-w", "Target.setAutoAttach"), f.index("s-w", "Runtime.runIfWaitingForDebugger"); attach < 0 || run < attach {
		t.Errorf("worker: setAutoAttach at %d, resume at %d", attach, run)
	}
	if nav, run := f.index("s-main", "Page.navigate"), f.index("s-main", "Runtime.runIfWaitingForDebugger"); nav < run {
		t.Errorf("navigated at %d before the page was intercepted at %d", nav, run)
	}
	if f.index("", "Target.closeTarget") < 0 {
		t.Error("popup not closed")
	}
	if f.index("s-sw", "Runtime.runIfWaitingForDebugger") >= 0 || f.index("s-sw", "Fetch.enable") >= 0 {
		t.Error("service worker resumed")
	}
	if f.index("", "Target.detachFromTarget") < 0 || f.index("s-old", "Runtime.runIfWaitingForDebugger") >= 0 {
		t.Error("target from before the job not left alone")
	}
	if f.index("", "Target.disposeBrowserContext") < 0 {
		t.Error("browser context not disposed")
	}
	var reasons []string
	for _, d := range rep.Denied {
		reasons = append(reasons, d.Reason)
	}
	if strings.Join(reasons, ",") != "popup,service worker" && strings.Join(reasons, ",") != "service worker,popup" {
		t.Errorf("denied %v, want the popup and the service worker", reasons)
	}
}

// site-data V9: the renderer never reaches site data. A GET of a data path
// is a file lookup in the pinned version, where publish refuses __ah/, and
// a write is never let through.
func TestRenderNeverServesSiteData(t *testing.T) {
	own := "https://abc.render.invalid/__ah/data/notes"
	reqs := []fakeReq{
		{url: own, method: "GET"},
		{url: own + "/a", method: "GET"},
		{url: own + "/a", method: "PUT"},
		{url: own, method: "POST"},
		{url: own + "/a", method: "DELETE"},
	}
	f, _ := runFake(t, reqs, map[string]string{"": "index"})
	want := map[string]string{
		"0": "Fetch.fulfillRequest 404 ",
		"1": "Fetch.fulfillRequest 404 ",
		"2": "Fetch.failRequest",
		"3": "Fetch.failRequest",
		"4": "Fetch.failRequest",
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, w := range want {
		got := strings.Join(f.answered[id], ",")
		if got == "Fetch.fulfillRequest" {
			got = fmt.Sprintf("%s %d %s", got, f.codes[id], f.bodies[id])
		}
		if got != w {
			t.Errorf("request %s (%s %s): %q, want %q", id, reqs[mustAtoi(id)].method, reqs[mustAtoi(id)].url, got, w)
		}
	}
}

func TestRenderAnswersEveryAdmittedRequest(t *testing.T) {
	own := "https://abc.render.invalid/"
	reqs := []fakeReq{
		{url: own, method: "GET"},
		{url: own + "missing.css", method: "GET"},
		{url: own + "a.html", method: "HEAD"},
		{url: own + "form", method: "POST"},
		{url: own + "sw.js", method: "GET", headers: map[string]string{"service-worker": "script"}},
		{url: "https://other.render.invalid/", method: "GET"},
		{url: "http://169.254.169.254/latest/meta-data/", method: "GET"},
		{url: "http://127.0.0.1:9223/json", method: "GET"},
		{url: "https://example.com/x.png", method: "GET"},
	}
	for len(reqs) < DefaultLimits.Requests+5 {
		reqs = append(reqs, fakeReq{url: own + "a.html", method: "GET"})
	}
	f, rep := runFake(t, reqs, map[string]string{"": "index", "a.html": "page a"})
	want := map[string]string{
		"0": "Fetch.fulfillRequest 200 index",
		"1": "Fetch.fulfillRequest 404 ",
		"2": "Fetch.fulfillRequest 200 ",
		"3": "Fetch.failRequest",
		"4": "Fetch.failRequest",
		"5": "Fetch.failRequest",
		"6": "Fetch.failRequest",
		"7": "Fetch.failRequest",
		"8": "Fetch.failRequest",
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, methods := range f.answered {
		if len(methods) != 1 {
			t.Errorf("request %s answered %v, want once", id, methods)
		}
	}
	for id, w := range want {
		got := f.answered[id][0]
		if got == "Fetch.fulfillRequest" {
			got = fmt.Sprintf("%s %d %s", got, f.codes[id], f.bodies[id])
		}
		if got != w {
			t.Errorf("%s (%s): %q, want %q", id, reqs[mustAtoi(id)].url, got, w)
		}
	}
	served, failed := 0, 0
	for _, methods := range f.answered {
		if methods[0] == "Fetch.fulfillRequest" {
			served++
		} else {
			failed++
		}
	}
	// 200 admitted and answered: 194 served and the 6 denials above. The 5
	// past the cap end the job and stay paused until its context goes.
	if rep.Requests != len(reqs) || served+failed != DefaultLimits.Requests {
		t.Errorf("report counts %d requests, fake saw %d answers, want %d and %d", rep.Requests, served+failed, len(reqs), DefaultLimits.Requests)
	}
	for i := DefaultLimits.Requests; i < len(reqs); i++ {
		if a := f.answered[fmt.Sprint(i)]; a != nil {
			t.Errorf("request %d past the cap answered %v", i, a)
		}
	}
	capped := rep.Refused["cap: requests"]
	total := 0
	for _, n := range rep.Refused {
		total += n
	}
	// The failed requests, the 5 past the cap, the popup and the service worker.
	if total != failed+5+2 || len(rep.Denied) != min(total, maxDenied) {
		t.Errorf("report counts %d denials and keeps %d, want %d and at most %d", total, len(rep.Denied), failed+5+2, maxDenied)
	}
	if capped != 5 || served != DefaultLimits.Requests-6 {
		t.Errorf("%d over the cap and %d served, want 5 and %d", capped, served, DefaultLimits.Requests-6)
	}
}

// A page that floods requests ends its job at the cap with a screenshot,
// and ah starts a handler only for those it admitted, so the flood cannot
// grow ah's goroutines.
func TestRequestFloodEndsTheJobAtTheCap(t *testing.T) {
	var opened atomic.Int32
	reqs := make([]fakeReq, 5000)
	for i := range reqs {
		reqs[i] = fakeReq{url: fmt.Sprintf("https://abc.render.invalid/f%d", i), method: "GET"}
	}
	f := newFakeChrome(t, reqs)
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	defer srv.Close()
	r, err := New(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	r.Settle = 10 * time.Millisecond
	open := func(context.Context, string) (io.ReadCloser, string, error) {
		opened.Add(1)
		return io.NopCloser(strings.NewReader("x")), "text/plain", nil
	}
	start := time.Now()
	shot, rep, err := r.Render(context.Background(), "abc", open)
	if err != nil || !bytes.Equal(shot, f.shot) {
		t.Fatalf("flood: %v, screenshot returned %v", err, bytes.Equal(shot, f.shot))
	}
	if n := opened.Load(); n != int32(DefaultLimits.Requests) {
		t.Fatalf("opened %d files, want the cap of %d", n, DefaultLimits.Requests)
	}
	if rep.Refused["cap: requests"] == 0 || len(rep.Denied) > maxDenied {
		t.Fatalf("report %s", rep.Summary())
	}
	if d := time.Since(start); d > r.Timeout/2 {
		t.Fatalf("flood took %v; the cap should end the job", d)
	}
}

// A target past the cap stays paused: ah never resumes it.
func TestTargetPastTheCapNeverRuns(t *testing.T) {
	f := newFakeChrome(t, []fakeReq{{url: "https://abc.render.invalid/", method: "GET"}})
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	defer srv.Close()
	r, err := New(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	r.Settle = 10 * time.Millisecond
	r.Limits.Targets = 3 // the page, the target from before the job, the popup
	open := func(context.Context, string) (io.ReadCloser, string, error) {
		return io.NopCloser(strings.NewReader("hi")), "text/html", nil
	}
	_, rep, err := r.Render(context.Background(), "abc", open)
	if err != nil {
		t.Fatal(err)
	}
	if f.index("s-w", "Runtime.runIfWaitingForDebugger") >= 0 || f.index("s-w", "Target.setAutoAttach") >= 0 {
		t.Error("worker past the cap was touched")
	}
	if n := rep.Refused["cap: targets"]; n != 2 {
		t.Errorf("%d targets refused, want the worker and the service worker", n)
	}
}

func mustAtoi(s string) int {
	var n int
	fmt.Sscan(s, &n)
	return n
}

func TestCheckPNG(t *testing.T) {
	enc := func(w, h int) []byte {
		var buf bytes.Buffer
		if err := png.Encode(&buf, image.NewGray(image.Rect(0, 0, w, h))); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	for name, tc := range map[string]struct {
		b  []byte
		ok bool
	}{
		"full size":   {enc(Width, Height), true},
		"half scale":  {enc(Width/2, Height/2), true},
		"too wide":    {enc(Width+1, 10), false},
		"too tall":    {enc(10, Height+1), false},
		"not a PNG":   {[]byte("GIF89a"), false},
		"over 512KiB": {append(enc(10, 10), make([]byte, MaxPNG)...), false},
	} {
		if err := CheckPNG(tc.b); (err == nil) != tc.ok {
			t.Errorf("%s: err %v, want ok %v", name, err, tc.ok)
		}
	}
}

func TestNewRendererURL(t *testing.T) {
	for raw, ok := range map[string]bool{
		"http://renderer:9222":   true,
		"http://10.0.0.5:9222/":  true,
		"http://renderer":        false,
		"https://renderer:9222":  false,
		"ws://renderer:9222":     false,
		"http://renderer:9222/x": false,
		"renderer:9222":          false,
	} {
		if _, err := New(raw); (err == nil) != ok {
			t.Errorf("New(%q): err %v, want ok %v", raw, err, ok)
		}
	}
}

// A browser lost mid-job is ErrInterrupted, which the worker retries a few
// times; a sidecar that never answered is ErrUnavailable alone.
func TestRenderLostMidJobIsInterrupted(t *testing.T) {
	f := newFakeChrome(t, nil)
	f.hangUp = true
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	defer srv.Close()
	r, err := New(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = r.Render(context.Background(), "abc", nil)
	if !errors.Is(err, ErrInterrupted) || !errors.Is(err, domain.ErrUnavailable) {
		t.Fatalf("err %v, want ErrInterrupted and ErrUnavailable", err)
	}
	srv.Close()
	_, _, err = r.Render(context.Background(), "abc", nil)
	if !errors.Is(err, domain.ErrUnavailable) || errors.Is(err, ErrInterrupted) {
		t.Fatalf("unreachable sidecar: %v, want ErrUnavailable only", err)
	}
}

// V19: own files and CDN fetches share the job's Concurrent slots, held
// across the open or fetch and the body read.
func TestOwnAndCDNRequestsShareTheSlots(t *testing.T) {
	var inflight, peak atomic.Int32
	hold := func() {
		n := inflight.Add(1)
		for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
		}
		time.Sleep(20 * time.Millisecond)
		inflight.Add(-1)
	}
	var reqs []fakeReq
	for i := 0; i < 8; i++ {
		reqs = append(reqs, fakeReq{url: fmt.Sprintf("https://abc.render.invalid/p%d", i), method: "GET"}, fakeReq{url: fmt.Sprintf("https://unpkg.com/c%d", i), method: "GET"})
	}
	f := newFakeChrome(t, reqs)
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	defer srv.Close()
	r, err := New(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	r.Settle = 10 * time.Millisecond
	r.cdn, _ = fakeCDN(t, func(w http.ResponseWriter, _ *http.Request) {
		hold()
		_, _ = io.WriteString(w, "cdn")
	})
	open := func(context.Context, string) (io.ReadCloser, string, error) {
		hold()
		return io.NopCloser(strings.NewReader("own")), "text/plain", nil
	}
	_, rep, err := r.Render(context.Background(), "abc", open)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Own != 8 || rep.CDN != 8 {
		t.Fatalf("served %d own and %d CDN, want 8 and 8: %s", rep.Own, rep.CDN, rep.Summary())
	}
	if p := peak.Load(); p > int32(DefaultLimits.Concurrent) || p < 2 {
		t.Fatalf("%d requests in flight at once, want 2 to %d", p, DefaultLimits.Concurrent)
	}
}
