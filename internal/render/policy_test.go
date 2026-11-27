package render

import (
	"net/netip"
	"testing"
)

func TestClassify(t *testing.T) {
	const site = "abc123"
	tests := []struct {
		name, method, url string
		want              route
	}{
		{"own file", "GET", "https://abc123.render.invalid/style.css", own},
		{"own root", "GET", "https://abc123.render.invalid/", own},
		{"own HEAD", "HEAD", "https://abc123.render.invalid/a.png", own},
		{"own with port 443", "GET", "https://abc123.render.invalid:443/a.png", own},
		{"own POST", "POST", "https://abc123.render.invalid/form", deny},
		{"another job's origin", "GET", "https://other.render.invalid/", deny},
		{"own over http", "GET", "http://abc123.render.invalid/", deny},
		{"CDN", "GET", "https://cdn.jsdelivr.net/npm/x.js", cdn},
		{"every listed CDN", "GET", "https://fonts.gstatic.com/s/f.woff2", cdn},
		{"CDN port 443", "GET", "https://unpkg.com:443/x", cdn},
		{"CDN other port", "GET", "https://unpkg.com:8443/x", deny},
		{"CDN over http", "GET", "http://unpkg.com/x", deny},
		{"CDN POST", "POST", "https://esm.sh/x", deny},
		{"CDN HEAD", "HEAD", "https://esm.sh/x", deny},
		{"CDN with userinfo", "GET", "https://u:p@cdn.jsdelivr.net/x", deny},
		{"CDN name as suffix", "GET", "https://cdn.jsdelivr.net.evil.example/x", deny},
		{"CDN name in path", "GET", "https://evil.example/cdn.jsdelivr.net/x", deny},
		{"CDN with trailing dot", "GET", "https://cdn.jsdelivr.net./x", deny},
		{"CDN in upper case", "GET", "https://CDN.JSDELIVR.NET/x", deny},
		{"off-list host", "GET", "https://example.com/x.png", deny},
		{"data URL", "GET", "data:image/png;base64,AAAA", deny},
		{"blob URL", "GET", "blob:https://abc123.render.invalid/uuid", deny},
		{"WebSocket", "GET", "ws://ah:8080/", deny},
		{"secure WebSocket", "GET", "wss://cdn.jsdelivr.net/", deny},
		{"loopback", "GET", "http://127.0.0.1/", deny},
		{"loopback over https", "GET", "https://127.0.0.1/", deny},
		{"CDP port", "GET", "http://127.0.0.1:9222/json/version", deny},
		{"CDP port by name", "GET", "http://localhost:9223/json", deny},
		{"ah", "GET", "http://ah:8080/healthz", deny},
		{"cloud metadata", "GET", "http://169.254.169.254/latest/meta-data/", deny},
		{"file", "GET", "file:///etc/passwd", deny},
		{"garbage", "GET", "https://%zz", deny},
	}
	for _, tc := range tests {
		if got, _ := classify(tc.method, tc.url, site); got != tc.want {
			t.Errorf("%s: %s %s: got %v, want %v", tc.name, tc.method, tc.url, got, tc.want)
		}
	}
}

func TestPublicAddr(t *testing.T) {
	for addr, want := range map[string]bool{
		"104.16.85.20":    true,
		"2606:4700::6810": true,
		"127.0.0.1":       false,
		"10.0.0.8":        false,
		"172.18.0.2":      false,
		"192.168.1.1":     false,
		"169.254.169.254": false,
		"100.100.1.1":     false,
		"0.0.0.0":         false,
		"::1":             false,
		"fd00::1":         false,
		"fe80::1":         false,
		"::ffff:10.0.0.1": false,
		"224.0.0.1":       false,
	} {
		if got := publicAddr(netip.MustParseAddr(addr)); got != want {
			t.Errorf("%s: %v, want %v", addr, got, want)
		}
	}
	if err := publicOnly("tcp", "127.0.0.1:443", nil); err == nil {
		t.Error("dial to loopback allowed")
	}
	if err := publicOnly("tcp", "104.16.85.20:443", nil); err != nil {
		t.Errorf("dial to a public address refused: %v", err)
	}
}
