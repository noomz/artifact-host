package httpapi

import (
	"crypto/tls"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/noomz/artifact-host/internal/domain"
)

// basic is the Authorization value curl -u sends. The username is free text:
// the token in the password field is the secret.
func basic(user, token string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+token))
}

// https marks a request that came through the TLS proxy, where a challenge
// would have been sent if the server sent one.
func https(v string) map[string]string {
	return map[string]string{"Authorization": v, "X-Forwarded-Proto": "https"}
}

func tlsOnly() map[string]string { return map[string]string{"X-Forwarded-Proto": "https"} }

// Basic is the bearer token in another header: a protected read opens with it,
// and a wrong one fails the same way.
func TestBasicReadsProtectedPage(t *testing.T) {
	f := newContentFixture(t)
	site := f.site() // owner-only
	path := "/s/" + string(site) + "/"

	for _, tc := range []struct {
		name string
		auth string
		want int
	}{
		{"owner token", basic("ada", f.token), http.StatusOK},
		{"admin token", basic("admin", "admintok"), http.StatusOK},
		{"any username", basic("", f.token), http.StatusOK},
		{"wrong token", basic("ada", "nope-token"), http.StatusUnauthorized},
		{"bearer still works", "Bearer " + f.token, http.StatusOK},
	} {
		w := f.do(contentReq{host: "artifacts.test", path: path, headers: https(tc.auth)})
		if w.Code != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, w.Code, tc.want)
		}
		if tc.want == http.StatusOK && w.Body.String() != "site home" {
			t.Errorf("%s: body %q", tc.name, w.Body)
		}
	}
}

// HEAD is a read, so Basic opens it the same way.
func TestBasicReadsHead(t *testing.T) {
	f := newContentFixture(t)
	site := f.site()
	w := f.do(contentReq{method: http.MethodHead, host: "artifacts.test", path: "/s/" + string(site) + "/", headers: https(basic("ada", f.token))})
	if w.Code != http.StatusOK {
		t.Errorf("HEAD with Basic: %d, want 200", w.Code)
	}
}

// The server never asks for Basic, so a browser never prompts for the token and
// never caches it to resend on its own, including from another site's tags.
func TestNoBasicChallenge(t *testing.T) {
	f := newContentFixture(t)
	site := f.site()
	for _, path := range []string{"/v1/sites", "/s/" + string(site) + "/"} {
		for _, h := range []map[string]string{tlsOnly(), https(basic("ada", "nope-token"))} {
			w := f.do(contentReq{host: "artifacts.test", path: path, headers: h})
			if w.Code != http.StatusUnauthorized {
				t.Errorf("GET %s: %d, want 401", path, w.Code)
			}
			if got := w.Header().Get("WWW-Authenticate"); got != "" {
				t.Errorf("GET %s: WWW-Authenticate %q, want none", path, got)
			}
		}
	}
}

// With a content domain, a valid Basic token keeps a read on /s/ like a bearer
// token does, so curl -u reads a granted or public site without a redirect it
// would follow without the credential.
func TestBasicReadsLikeBearerOnAdminHost(t *testing.T) {
	f := newContentFixture(t)
	public := f.publish("", domain.VisPublic)
	granted := f.site()
	f.password(granted)
	for _, tc := range []struct {
		name string
		site domain.SiteID
		auth string
		want int
	}{
		{"granted with Basic", granted, basic("ada", f.token), http.StatusOK},
		{"granted with bearer", granted, "Bearer " + f.token, http.StatusOK},
		{"public with Basic", public, basic("ada", f.token), http.StatusOK},
		{"public with a bad Basic token", public, basic("ada", "nope-token"), http.StatusUnauthorized},
		{"public anonymous", public, "", http.StatusFound},
		{"granted anonymous", granted, "", http.StatusFound},
	} {
		q := contentReq{host: "artifacts.test", path: "/s/" + string(tc.site) + "/", headers: tlsOnly()}
		if tc.auth != "" {
			q.headers = https(tc.auth)
		}
		if w := f.do(q); w.Code != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, w.Code, tc.want)
		}
	}
}

// Basic reads the API, and never writes it: the CSRF exemption for bearer
// tokens stays safe.
func TestBasicReadsAPIButNotWrites(t *testing.T) {
	f := newContentFixture(t)
	site := f.site()

	w := f.do(contentReq{host: "artifacts.test", path: "/v1/sites", headers: https(basic("ada", f.token))})
	if w.Code != http.StatusOK {
		t.Errorf("GET /v1/sites with Basic: %d, want 200", w.Code)
	}
	if !strings.Contains(w.Body.String(), string(site)) {
		t.Errorf("body %q has no site %s", w.Body, site)
	}
	w = f.do(contentReq{host: "artifacts.test", path: "/v1/quota", headers: https(basic("admin", "admintok"))})
	if w.Code != http.StatusOK {
		t.Errorf("GET /v1/quota with Basic admin: %d, want 200", w.Code)
	}

	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/v1/users"},
		{http.MethodPost, "/v1/sites"},
		{http.MethodPost, "/v1/admin/backfill-sizes"},
		{http.MethodPatch, "/v1/sites/" + string(site)},
		{http.MethodPut, "/v1/sites/" + string(site) + "/password"},
		{http.MethodDelete, "/v1/sites/" + string(site)},
	} {
		bearer := f.do(contentReq{method: tc.method, host: "artifacts.test", path: tc.path, headers: map[string]string{"Authorization": "Bearer admintok"}})
		if bearer.Code == http.StatusUnauthorized {
			t.Errorf("%s %s as bearer: 401, want a non-auth failure", tc.method, tc.path)
		}
		w := f.do(contentReq{method: tc.method, host: "artifacts.test", path: tc.path, headers: https(basic("admin", "admintok"))})
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s %s with Basic: %d, want 401", tc.method, tc.path, w.Code)
		}
	}
}

// Admin writes keep needing a CSRF token: Basic does not take the bearer
// shortcut in csrfProtect.
func TestBasicDoesNotBypassAdminCSRF(t *testing.T) {
	f := newContentFixture(t)
	w := f.do(contentReq{method: http.MethodPost, host: "artifacts.test", path: "/admin/users", headers: https(basic("admin", "admintok"))})
	if w.Code != http.StatusForbidden {
		t.Errorf("POST /admin/users with Basic: %d, want 403 CSRF", w.Code)
	}
	if !strings.Contains(w.Body.String(), "CSRF") {
		t.Errorf("body %q, want a CSRF refusal", w.Body)
	}
}

// A malformed header is no credential, not a 400.
func TestMalformedBasic(t *testing.T) {
	f := newContentFixture(t)
	site := f.site()
	b64 := func(s string) string { return "Basic " + base64.StdEncoding.EncodeToString([]byte(s)) }
	for _, v := range []string{"Basic !!!not-base64", b64("nocolon"), "BasicZm9v", "bearer " + f.token, "Bearer ", b64("ada:")} {
		w := f.do(contentReq{host: "artifacts.test", path: "/s/" + string(site) + "/", headers: https(v)})
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%q: %d, want 401", v, w.Code)
		}
	}
}

// /admin takes the session cookie or a bearer admin token, never Basic. It
// sends no challenge, so Basic there would be a credential nobody is asked for.
func TestAdminRejectsBasic(t *testing.T) {
	f := newContentFixture(t)
	site := f.site()

	w := f.do(contentReq{host: "artifacts.test", path: "/admin", headers: https(basic("admin", "admintok"))})
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/admin/login" {
		t.Errorf("GET /admin with Basic admin: %d to %q, want 303 to /admin/login", w.Code, w.Header().Get("Location"))
	}
	w = f.do(contentReq{host: "artifacts.test", path: "/admin", headers: map[string]string{"Authorization": "Bearer admintok"}})
	if w.Code != http.StatusOK {
		t.Errorf("GET /admin with bearer admin: %d, want 200", w.Code)
	}

	thumb := "/admin/thumbs/" + string(site)
	w = f.do(contentReq{host: "artifacts.test", path: thumb, headers: https(basic("admin", "admintok"))})
	if w.Code != http.StatusUnauthorized {
		t.Errorf("GET %s with Basic admin: %d, want 401", thumb, w.Code)
	}
	if got := w.Header().Get("WWW-Authenticate"); got != "" {
		t.Errorf("GET %s with Basic admin: WWW-Authenticate %q, want none", thumb, got)
	}
	w = f.do(contentReq{host: "artifacts.test", path: thumb, headers: map[string]string{"Authorization": "Bearer admintok"}})
	if w.Code == http.StatusUnauthorized {
		t.Errorf("GET %s with bearer admin: 401, want a non-auth answer", thumb)
	}
}

// Cookies follow the same scheme rule as the challenge: the trusted proxy's
// X-Forwarded-Proto, else the connection. A stranger's header is dropped, so it
// can neither set nor clear the Secure flag and the __Host- prefix.
func TestCookieSchemeFromTrustedProxy(t *testing.T) {
	f := newContentFixture(t)
	rows := []struct {
		name       string
		addr, xfp  string
		tlsLink    bool
		wantSecure bool
	}{
		{"stranger claims https", "198.51.100.7:5555", "https", false, false},
		{"stranger claims http on TLS", "198.51.100.7:5555", "http", true, true},
		{"trusted proxy says https", "192.0.2.1:5555", "https", false, true},
		{"trusted proxy says the browser's link is http", "192.0.2.1:5555", "http", true, false},
		{"trusted proxy says nothing, link is TLS", "192.0.2.1:5555", "", true, true},
	}
	for _, tc := range rows {
		r := httptest.NewRequest(http.MethodGet, "http://artifacts.test/admin/login", nil)
		if tc.xfp != "" {
			r.Header.Set("X-Forwarded-Proto", tc.xfp)
		}
		if tc.tlsLink {
			r.TLS = &tls.ConnectionState{}
		}
		r.RemoteAddr = tc.addr
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, r)
		cookies := w.Result().Cookies()
		if len(cookies) == 0 {
			t.Fatalf("%s: GET /admin/login set no cookie", tc.name)
		}
		for _, c := range cookies {
			prefixed := strings.HasPrefix(c.Name, "__Host-")
			if c.Secure != tc.wantSecure || prefixed != tc.wantSecure {
				t.Errorf("%s: cookie %s Secure=%v, want Secure and __Host- %v", tc.name, c.Name, c.Secure, tc.wantSecure)
			}
		}
	}
}

// A body served to an identified reader, by bearer or Basic, is not cacheable;
// an anonymous public read keeps its cacheability.
func TestCredentialedReadIsNoStore(t *testing.T) {
	f := newContentFixture(t)
	f.srv.ContentDomain = ""
	public := f.publish("", domain.VisPublic)
	private := f.site()
	for _, tc := range []struct {
		name, site, auth, want string
	}{
		{"Basic", string(private), basic("x", f.token), "no-store"},
		{"bearer", string(private), "Bearer " + f.token, "no-store"},
		{"anonymous public", string(public), "", ""},
	} {
		q := contentReq{host: "artifacts.test", path: "/s/" + tc.site + "/"}
		if tc.auth != "" {
			q.headers = map[string]string{"Authorization": tc.auth}
		}
		w := f.do(q)
		if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != tc.want {
			t.Errorf("%s: %d Cache-Control %q, want 200 %q", tc.name, w.Code, w.Header().Get("Cache-Control"), tc.want)
		}
	}
}
