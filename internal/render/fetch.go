package render

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sync"
	"syscall"
	"time"
)

// Limits bound what one job may make ah do (V19).
type Limits struct {
	// Requests counts every request the page makes, own or CDN. The first
	// one past it ends the job: the page is drawn as it stands once the
	// requests already taken are answered.
	Requests int
	// Targets counts the frames, workers, and popups ah attaches to. One
	// past it stays paused, so it never runs.
	Targets int
	// Concurrent is the most requests ah answers at once, own and CDN; the
	// rest wait for a slot.
	Concurrent int
	// TotalBytes bounds the bodies ah hands the page in one job, own and CDN.
	TotalBytes int64
	// ResponseBytes bounds one body.
	ResponseBytes int64
}

// DefaultLimits are the per-job caps of V19.
var DefaultLimits = Limits{Requests: 200, Targets: 32, Concurrent: 4, TotalBytes: 20 << 20, ResponseBytes: 5 << 20}

var (
	errCap      = errors.New("render: job limit reached")
	errSize     = fmt.Errorf("%w: body size", errCap)
	errRedirect = errors.New("render: redirect off the CDN list")
)

// budget is one job's use of its Limits. Its methods are safe for concurrent
// use.
type budget struct {
	lim      Limits
	slots    chan struct{}
	mu       sync.Mutex
	requests int
	targets  int
	bytes    int64
}

func newBudget(l Limits) *budget { return &budget{lim: l, slots: make(chan struct{}, l.Concurrent)} }

// request counts one request and reports whether it is within the cap.
func (b *budget) request() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.requests++
	return b.requests <= b.lim.Requests
}

// target counts one target and reports whether it is within the cap.
func (b *budget) target() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.targets++
	return b.targets <= b.lim.Targets
}

// slot waits for one of the job's Concurrent slots and returns its release.
// Own and CDN requests share them and hold one from the open or dial to the
// end of the body (V19), so at most Concurrent bodies are being read.
func (b *budget) slot(ctx context.Context) (release func(), err error) {
	select {
	case b.slots <- struct{}{}:
		return func() { <-b.slots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// charge adds n body bytes to the job's total and reports whether the total
// is still within the cap.
func (b *budget) charge(n int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.bytes += n
	return b.bytes <= b.lim.TotalBytes
}

// readBody reads one body, charging each chunk to the job's total as it
// arrives, and stops at the first chunk that would pass either cap, so no
// more than one chunk past ResponseBytes is ever read.
func (b *budget) readBody(r io.Reader) ([]byte, error) {
	var buf bytes.Buffer
	chunk := make([]byte, 32<<10)
	for {
		n, err := r.Read(chunk)
		if n > 0 {
			if int64(buf.Len()+n) > b.lim.ResponseBytes || !b.charge(int64(n)) {
				return nil, errSize
			}
			buf.Write(chunk[:n])
		}
		if errors.Is(err, io.EOF) {
			return buf.Bytes(), nil
		}
		if err != nil {
			return nil, err
		}
	}
}

// response is what ah hands Chrome for one request.
type response struct {
	status int
	header [][2]string
	body   []byte
}

// passHeaders are the only CDN response headers the page sees. Set-Cookie
// never passes, so no cookie exists in the browser.
var passHeaders = []string{"Content-Type", "Access-Control-Allow-Origin"}

const userAgent = "artifact-host-thumbnailer"

// newCDNClient returns the client for CDN fetches: no proxy, public
// addresses only, and no redirect following, so each hop comes back through
// classify and the caps. rt replaces the transport in tests.
func newCDNClient(rt http.RoundTripper) *http.Client {
	if rt == nil {
		dialer := &net.Dialer{Timeout: 5 * time.Second, Control: publicOnly}
		rt = &http.Transport{
			Proxy:                  nil,
			DialContext:            dialer.DialContext,
			ForceAttemptHTTP2:      true,
			TLSHandshakeTimeout:    5 * time.Second,
			ResponseHeaderTimeout:  10 * time.Second,
			MaxResponseHeaderBytes: 64 << 10,
			IdleConnTimeout:        30 * time.Second,
		}
	}
	return &http.Client{
		Transport:     rt,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// fetchCDN gets u for the page within the job's budget. A redirect goes back
// to Chrome as is when its target is a listed origin, so the next hop is
// intercepted, classified, and counted again; any other redirect fails.
func fetchCDN(ctx context.Context, client *http.Client, b *budget, u *url.URL) (response, error) {
	release, err := b.slot(ctx)
	if err != nil {
		return response{}, err
	}
	defer release()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return response{}, err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "*/*")
	res, err := client.Do(req)
	if err != nil {
		return response{}, err
	}
	defer res.Body.Close()
	out := response{status: res.StatusCode}
	if res.StatusCode >= 300 && res.StatusCode < 400 {
		loc, err := u.Parse(res.Header.Get("Location"))
		if err != nil || !isCDN(loc) {
			return response{}, errRedirect
		}
		out.header = [][2]string{{"Location", loc.String()}}
		return out, nil
	}
	for _, k := range passHeaders {
		if v := res.Header.Get(k); v != "" {
			out.header = append(out.header, [2]string{k, v})
		}
	}
	if out.body, err = b.readBody(res.Body); err != nil {
		return response{}, err
	}
	return out, nil
}

// blocked are address ranges a CDN name must never resolve to.
var blocked = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"),
}

// publicAddr reports whether ip is a public unicast address.
func publicAddr(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() || !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false
	}
	for _, p := range blocked {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

// publicOnly refuses a connection to anything but a public address, so a CDN
// name that resolves inside ah's network cannot be used to reach it.
func publicOnly(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil || !publicAddr(ap.Addr()) {
		return fmt.Errorf("render: refusing to dial %s", address)
	}
	return nil
}
