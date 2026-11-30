package render

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// countingTransport counts the body bytes the client reads.
type countingTransport struct {
	http.RoundTripper
	read atomic.Int64
}

type countingBody struct {
	io.ReadCloser
	n *atomic.Int64
}

func (b countingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.n.Add(int64(n))
	return n, err
}

func (c *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	res, err := c.RoundTripper.RoundTrip(r)
	if err == nil {
		res.Body = countingBody{res.Body, &c.read}
	}
	return res, err
}

// fakeCDN serves h for every CDN host over TLS.
func fakeCDN(t *testing.T, h http.HandlerFunc) (*http.Client, *countingTransport) {
	t.Helper()
	ts := httptest.NewTLSServer(h)
	t.Cleanup(ts.Close)
	tr := ts.Client().Transport.(*http.Transport).Clone()
	addr := ts.Listener.Addr().String()
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	tr.TLSClientConfig.ServerName = "example.com"
	ct := &countingTransport{RoundTripper: tr}
	return newCDNClient(ct), ct
}

func mustURL(t *testing.T, s string) *url.URL {
	t.Helper()
	u, err := url.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestFetchCDNPassesOnlyListedHeaders(t *testing.T) {
	var gotUA, gotCookie string
	client, _ := fakeCDN(t, func(w http.ResponseWriter, r *http.Request) {
		gotUA, gotCookie = r.UserAgent(), r.Header.Get("Cookie")
		w.Header().Set("Content-Type", "text/javascript")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Set-Cookie", "track=1")
		w.Header().Set("X-Other", "1")
		_, _ = io.WriteString(w, "ok()")
	})
	res, err := fetchCDN(context.Background(), client, newBudget(DefaultLimits), mustURL(t, "https://cdn.jsdelivr.net/npm/x.js"))
	if err != nil {
		t.Fatal(err)
	}
	if res.status != 200 || string(res.body) != "ok()" {
		t.Fatalf("got %d %q", res.status, res.body)
	}
	want := [][2]string{{"Content-Type", "text/javascript"}, {"Access-Control-Allow-Origin", "*"}}
	if len(res.header) != len(want) || res.header[0] != want[0] || res.header[1] != want[1] {
		t.Fatalf("headers %v, want %v", res.header, want)
	}
	if gotUA != userAgent || gotCookie != "" {
		t.Fatalf("CDN saw user agent %q cookie %q", gotUA, gotCookie)
	}
}

func TestFetchCDNRedirectsOnlyWithinTheList(t *testing.T) {
	client, _ := fakeCDN(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, r.URL.Query().Get("to"), http.StatusFound)
	})
	b := newBudget(DefaultLimits)
	for to, want := range map[string]string{
		"https://unpkg.com/react@18/index.js": "https://unpkg.com/react@18/index.js",
		"/npm/y.js":                           "https://cdn.jsdelivr.net/npm/y.js",
	} {
		res, err := fetchCDN(context.Background(), client, b, mustURL(t, "https://cdn.jsdelivr.net/npm/x.js?to="+url.QueryEscape(to)))
		if err != nil || res.status != http.StatusFound || len(res.header) != 1 || res.header[0] != [2]string{"Location", want} {
			t.Errorf("redirect to %s: %+v %v", to, res, err)
		}
	}
	for _, to := range []string{"https://example.com/x", "http://cdn.jsdelivr.net/x", "https://169.254.169.254/", "https://abc.render.invalid/"} {
		if _, err := fetchCDN(context.Background(), client, b, mustURL(t, "https://cdn.jsdelivr.net/x?to="+url.QueryEscape(to))); !errors.Is(err, errRedirect) {
			t.Errorf("redirect to %s: %v, want errRedirect", to, err)
		}
	}
}

func TestFetchCDNFifthConcurrentWaitsForASlot(t *testing.T) {
	release := make(chan struct{})
	var arrived sync.WaitGroup
	arrived.Add(DefaultLimits.Concurrent)
	client, _ := fakeCDN(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			arrived.Done()
			<-release
		}
		_, _ = io.WriteString(w, "x")
	})
	b := newBudget(DefaultLimits)
	errs := make(chan error, DefaultLimits.Concurrent+1)
	fetch := func(path string) {
		_, err := fetchCDN(context.Background(), client, b, mustURL(t, "https://unpkg.com"+path))
		errs <- err
	}
	for i := 0; i < DefaultLimits.Concurrent; i++ {
		go fetch("/slow")
	}
	arrived.Wait()
	go fetch("/fast")
	select {
	case err := <-errs:
		t.Fatalf("a fetch finished while %d were in flight: %v", DefaultLimits.Concurrent, err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	for i := 0; i <= DefaultLimits.Concurrent; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("fetch: %v", err)
		}
	}
	full := newBudget(Limits{Concurrent: 1, Requests: 1, TotalBytes: 1, ResponseBytes: 1})
	if _, err := full.slot(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := fetchCDN(ctx, client, full, mustURL(t, "https://unpkg.com/fast")); !errors.Is(err, context.Canceled) {
		t.Fatalf("waiting fetch at job end: %v, want context.Canceled", err)
	}
}

func TestFetchCDNResponseCapStreams(t *testing.T) {
	lim := DefaultLimits
	client, counted := fakeCDN(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/exact":
			_, _ = w.Write(make([]byte, lim.ResponseBytes))
		case "/over":
			_, _ = w.Write(make([]byte, lim.ResponseBytes+1))
		case "/endless":
			buf := make([]byte, 64<<10)
			for {
				if _, err := w.Write(buf); err != nil {
					return
				}
			}
		}
	})
	res, err := fetchCDN(context.Background(), client, newBudget(lim), mustURL(t, "https://esm.sh/exact"))
	if err != nil || int64(len(res.body)) != lim.ResponseBytes {
		t.Fatalf("exactly 5 MiB: %d bytes, %v", len(res.body), err)
	}
	if _, err := fetchCDN(context.Background(), client, newBudget(lim), mustURL(t, "https://esm.sh/over")); !errors.Is(err, errCap) {
		t.Fatalf("5 MiB + 1: %v, want errCap", err)
	}
	counted.read.Store(0)
	start := time.Now()
	if _, err := fetchCDN(context.Background(), client, newBudget(lim), mustURL(t, "https://esm.sh/endless")); !errors.Is(err, errCap) {
		t.Fatalf("endless body: %v, want errCap", err)
	}
	if n := counted.read.Load(); n > lim.ResponseBytes+64<<10 {
		t.Fatalf("read %d bytes of an endless body, want at most one chunk past %d", n, lim.ResponseBytes)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("endless body took %v", d)
	}
}

func TestFetchCDNTotalCap(t *testing.T) {
	lim := DefaultLimits
	sizes := map[string]int64{"/five": lim.ResponseBytes, "/one": 1}
	client, _ := fakeCDN(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(make([]byte, sizes[r.URL.Path]))
	})
	b := newBudget(lim)
	for i := 0; i < 4; i++ {
		if _, err := fetchCDN(context.Background(), client, b, mustURL(t, "https://cdnjs.cloudflare.com/five")); err != nil {
			t.Fatalf("fetch %d of 5 MiB within 20 MiB: %v", i+1, err)
		}
	}
	if _, err := fetchCDN(context.Background(), client, b, mustURL(t, "https://cdnjs.cloudflare.com/one")); !errors.Is(err, errCap) {
		t.Fatalf("one byte past 20 MiB: %v, want errCap", err)
	}
}

// Bytes count as they stream, so concurrent responses cannot each pass and
// together exceed the total.
func TestFetchCDNConcurrentBodiesShareTheTotal(t *testing.T) {
	lim := Limits{Requests: 200, Concurrent: 4, TotalBytes: 6 << 20, ResponseBytes: 5 << 20}
	client, _ := fakeCDN(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(make([]byte, 4<<20))
	})
	b := newBudget(lim)
	var wg sync.WaitGroup
	var got atomic.Int64
	var failed atomic.Int32
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := fetchCDN(context.Background(), client, b, mustURL(t, "https://fonts.gstatic.com/f"))
			if err != nil {
				failed.Add(1)
				return
			}
			got.Add(int64(len(res.body)))
		}()
	}
	wg.Wait()
	if got.Load() > lim.TotalBytes || failed.Load() == 0 {
		t.Fatalf("handed %d bytes with %d failures, total cap %d", got.Load(), failed.Load(), lim.TotalBytes)
	}
}
