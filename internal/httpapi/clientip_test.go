package httpapi

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"testing"
)

// Addresses as deploy/docker-compose.yml pins them: nginx reaches ah from
// the default network's gateway, and the renderer sits on the render network.
const (
	proxyPeer    = "172.28.70.1:41000"
	rendererPeer = "172.28.71.2:41000"
)

func TestParseTrustedProxies(t *testing.T) {
	got, err := ParseTrustedProxies("172.28.70.1/32, 10.0.0.0/8 ::1")
	if err != nil {
		t.Fatal(err)
	}
	want := []netip.Prefix{netip.MustParsePrefix("172.28.70.1/32"), netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("::1/128")}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
	if got, err := ParseTrustedProxies(""); err != nil || got != nil {
		t.Fatalf("empty: %v %v", got, err)
	}
	for _, bad := range []string{"proxy-a", "172.28.70.1/33", "172.28.70"} {
		if _, err := ParseTrustedProxies(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}

func TestClientIPReadsXFFOnlyFromATrustedProxy(t *testing.T) {
	trusted := []netip.Prefix{netip.MustParsePrefix("172.28.70.1/32"), netip.MustParsePrefix("::1/128")}
	for _, c := range []struct {
		name    string
		trusted []netip.Prefix
		peer    string
		xff     string
		want    string
	}{
		{"trusted proxy: the entry it appended", trusted, proxyPeer, "6.6.6.6, 203.0.113.9", "203.0.113.9"},
		{"trusted IPv6 proxy", trusted, "[::1]:41000", "203.0.113.9", "203.0.113.9"},
		{"trusted proxy, no header", trusted, proxyPeer, "", "172.28.70.1"},
		{"trusted proxy, garbage entry", trusted, proxyPeer, "not-an-ip", "172.28.70.1"},
		{"renderer subnet: header ignored", trusted, rendererPeer, "203.0.113.9", "172.28.71.2"},
		{"nothing configured: header ignored", nil, proxyPeer, "203.0.113.9", "172.28.70.1"},
	} {
		s := &Server{TrustedProxies: c.trusted}
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = c.peer
		if c.xff != "" {
			r.Header.Set("X-Forwarded-For", c.xff)
		}
		if got := s.clientIP(r); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// V9: the renderer shares a network with ah and can reach it without nginx.
// Rotating X-Forwarded-For must not buy it more password guesses, and its
// failures must not lock out viewers who come through the proxy.
func TestPasswordLimitIgnoresXFFFromUntrustedPeer(t *testing.T) {
	f := newContentFixture(t)
	f.srv.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("172.28.70.1/32")}
	site := f.site()
	f.setPassword(site, goodPassword)
	for i := range loginMaxFail {
		w := f.login(loginReq{site: site, password: "wrong password", peer: rendererPeer, ip: "198.51.100." + strconv.Itoa(10+i)})
		wantStatus(t, w, http.StatusUnauthorized)
	}
	wantStatus(t, f.login(loginReq{site: site, password: goodPassword, peer: rendererPeer, ip: "198.51.100.99"}), http.StatusTooManyRequests)
	wantStatus(t, f.login(loginReq{site: site, password: goodPassword, peer: proxyPeer, ip: "203.0.113.9"}), http.StatusSeeOther)
}

func TestAdminLoginLimitIgnoresXFFFromUntrustedPeer(t *testing.T) {
	s, _, _ := testServer(t)
	s.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("172.28.70.1/32")}
	h := s.Handler()
	login := func(peer, xff string) string {
		form := url.Values{"csrf": {"c"}, "token": {"wrong-admin-token"}}
		r := httptest.NewRequest(http.MethodPost, "/admin/login", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.AddCookie(&http.Cookie{Name: cookieCSRF, Value: "c"})
		r.RemoteAddr = peer
		r.Header.Set("X-Forwarded-For", xff)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Header().Get("Location")
	}
	for i := range loginMaxFail {
		if got := login(rendererPeer, "198.51.100."+strconv.Itoa(10+i)); got != "/admin/login?err=bad_token" {
			t.Fatalf("attempt %d: %q", i, got)
		}
	}
	if got := login(rendererPeer, "198.51.100.99"); got != "/admin/login?err=rate" {
		t.Fatalf("renderer with a new X-Forwarded-For: %q, want rate limited", got)
	}
	if got := login(proxyPeer, "203.0.113.9"); got != "/admin/login?err=bad_token" {
		t.Fatalf("viewer through the proxy: %q, want its own budget", got)
	}
}
