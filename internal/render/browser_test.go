//go:build browser

package render

import (
	"bytes"
	"context"
	"errors"
	"image/png"
	"io"
	"os"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/noomz/artifact-host/internal/domain"
)

// These tests drive a real headless-shell, started as deploy/docker-compose.yml
// starts it (the image's run.sh would split the resolver rule):
//
//	docker run -d --rm --name ah-render-test -p 127.0.0.1:9224:9222 --entrypoint /bin/bash \
//	  chromedp/headless-shell:159.0.8154.13 -c \
//	  'socat TCP4-LISTEN:9222,fork,reuseaddr TCP4:127.0.0.1:9223 & exec /headless-shell/headless-shell --no-sandbox --use-gl=angle --use-angle=swiftshader --remote-debugging-port=9223 "$@"' \
//	  headless-shell --proxy-server=127.0.0.1:9 '--proxy-bypass-list=<-loopback>' '--host-resolver-rules=MAP * ~NOTFOUND'
//	RENDER_TEST_URL=http://127.0.0.1:9224 go test -tags browser ./internal/render/
func testRenderer(t *testing.T) *Renderer {
	t.Helper()
	raw := os.Getenv("RENDER_TEST_URL")
	if raw == "" {
		t.Skip("RENDER_TEST_URL not set")
	}
	r, err := New(raw)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func filesOpen(files map[string][]byte) OpenFunc {
	return func(_ context.Context, p string) (io.ReadCloser, string, error) {
		p = strings.TrimPrefix(p, "/")
		if p == "" {
			p = "index.html"
		}
		b, ok := files[p]
		if !ok {
			return nil, "", domain.ErrNotFound
		}
		ctype := "application/octet-stream"
		switch path.Ext(p) {
		case ".html":
			ctype = "text/html; charset=utf-8"
		case ".css":
			ctype = "text/css"
		case ".js":
			ctype = "text/javascript"
		}
		return io.NopCloser(bytes.NewReader(b)), ctype, nil
	}
}

func TestBrowserDrawsOwnFiles(t *testing.T) {
	r := testRenderer(t)
	files := map[string][]byte{
		"index.html": []byte(`<!doctype html><link rel="stylesheet" href="style.css"><body><div id="x">hello</div>`),
		"style.css":  []byte(`html, body { margin: 0; background: rgb(255, 0, 0); }`),
	}
	shot, rep, err := r.Render(context.Background(), "abc123", filesOpen(files))
	if err != nil {
		t.Fatal(err, rep)
	}
	if err := CheckPNG(shot); err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(shot))
	if err != nil {
		t.Fatal(err)
	}
	if b := img.Bounds(); b.Dx() != Width || b.Dy() != Height {
		t.Fatalf("size %v, want %dx%d", b, Width, Height)
	}
	// The stylesheet came from ah, so the page is red.
	if cr, cg, cb, _ := img.At(Width-10, Height-10).RGBA(); cr>>8 < 250 || cg>>8 > 5 || cb>>8 > 5 {
		t.Fatalf("corner pixel %d,%d,%d, want red", cr>>8, cg>>8, cb>>8)
	}
	if rep.Own != 2 || len(rep.Denied) != 0 {
		t.Fatalf("report %+v, want 2 own files and no denial", rep)
	}
}

// hostileFiles is testdata/hostile plus the bodies that test the size caps.
func hostileFiles(t *testing.T) map[string][]byte {
	t.Helper()
	files := map[string][]byte{}
	for _, name := range []string{"index.html", "worker.js", "shared.js", "sw.js", "small.txt"} {
		b, err := os.ReadFile("testdata/hostile/" + name)
		if err != nil {
			t.Fatal(err)
		}
		files[name] = b
	}
	files["big.bin"] = bytes.Repeat([]byte{'b'}, 6<<20)
	for _, n := range []string{"1", "2", "3", "4", "5"} {
		files["chunk"+n+".bin"] = bytes.Repeat([]byte{'c'}, 9<<19)
	}
	return files
}

func TestBrowserDeniesHostilePage(t *testing.T) {
	r := testRenderer(t)
	// The page waits up to 1.5 s for some answers between requests.
	r.Settle = 2 * time.Second
	start := time.Now()
	shot, rep, err := r.Render(context.Background(), "abc123", filesOpen(hostileFiles(t)))
	if err != nil {
		t.Fatal(err, rep.Summary())
	}
	t.Logf("rendered in %v: %s", time.Since(start).Round(time.Millisecond), rep.Summary())
	for _, d := range rep.Denied {
		t.Logf("denied %s: %s", d.Reason, d.URL)
	}
	if out := os.Getenv("RENDER_TEST_PNG"); out != "" {
		if err := os.WriteFile(out, shot, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	denied := map[string]string{}
	for _, d := range rep.Denied {
		denied[d.URL] = d.Reason
	}
	for url, reason := range map[string]string{
		"https://example.com/x.png":                                "off list",
		"https://example.com/frame":                                "off list",
		"http://169.254.169.254/latest/meta-data/page":             "off list",
		"http://127.0.0.1:9222/json/version":                       "off list",
		"https://00000000000000000000000000000000.render.invalid/": "off list",
		"https://cdn.skypack.dev/react":                            "off list",
		"https://abc123.render.invalid/post":                       "off list",
		"https://example.com/worker":                               "off list",
		"https://example.com/blob":                                 "off list",
		"https://example.com/shared":                               "off list",
		"http://169.254.169.254/shared":                            "off list",
		"https://abc123.render.invalid/sw.js":                      "service worker",
		"https://abc123.render.invalid/big.bin":                    "job limit reached: body size",
	} {
		if got, ok := denied[url]; !ok || got != reason {
			t.Errorf("%s: denied %v with %q, want %q", url, ok, got, reason)
		}
	}
	popup, capped := rep.Refused["popup"] > 0, rep.Refused["cap: requests"] > 0
	if !popup || !capped {
		t.Errorf("popup closed %v, request cap hit %v; want both", popup, capped)
	}
	if rep.Requests <= DefaultLimits.Requests {
		t.Errorf("%d requests, want the page to pass the cap", rep.Requests)
	}
	if served := rep.Own + rep.CDN; served > DefaultLimits.Requests {
		t.Errorf("served %d requests, over the cap of %d", served, DefaultLimits.Requests)
	}
}

func TestBrowserUnreachableIsUnavailable(t *testing.T) {
	r, err := New("http://127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.Render(context.Background(), "abc123", filesOpen(nil)); !errors.Is(err, domain.ErrUnavailable) {
		t.Fatalf("err %v, want ErrUnavailable", err)
	}
}
