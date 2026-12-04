package httpapi

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/noomz/artifact-host/internal/domain"
)

// basic is the Authorization value a browser or curl -u sends. The username is
// free text: the token in the password field is the secret.
func basic(user, token string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+token))
}

const challenge = `Basic realm="artifact-host"`

// https marks the deployment the challenge is meant for. Over plaintext the
// server answers Basic when a client sends it, but never asks for it.
func https(v string) map[string]string {
	return map[string]string{"Authorization": v, "X-Forwarded-Proto": "https"}
}

func tlsOnly() map[string]string { return map[string]string{"X-Forwarded-Proto": "https"} }

// Basic opens a protected page read: the same access a bearer token gives.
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
		{"anonymous", "", http.StatusUnauthorized},
	} {
		q := contentReq{host: "artifacts.test", path: path}
		if tc.auth != "" {
			q.headers = https(tc.auth)
		} else {
			q.headers = tlsOnly()
		}
		w := f.do(q)
		if w.Code != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, w.Code, tc.want)
		}
		if tc.want == http.StatusOK && w.Body.String() != "site home" {
			t.Errorf("%s: body %q", tc.name, w.Body)
		}
		asked := w.Header().Get("WWW-Authenticate") == challenge
		if (tc.want == http.StatusUnauthorized) != asked {
			t.Errorf("%s: WWW-Authenticate %q, want challenge %v", tc.name, w.Header().Get("WWW-Authenticate"), tc.want == http.StatusUnauthorized)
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

// A 401 on a GET or HEAD under /v1 carries the challenge over HTTPS, so a
// browser prompts. Over plaintext it does not, so no prompt asks a person to
// send the token across an open link.
func TestChallengeOnAPIRead(t *testing.T) {
	f := newContentFixture(t)
	w := f.do(contentReq{host: "artifacts.test", path: "/v1/sites", headers: tlsOnly()})
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous GET /v1/sites over https: %d, want 401", w.Code)
	}
	if got := w.Header().Get("WWW-Authenticate"); got != challenge {
		t.Errorf("WWW-Authenticate %q, want %q", got, challenge)
	}
	w = f.do(contentReq{host: "artifacts.test", path: "/v1/sites"})
	if w.Code != http.StatusUnauthorized {
		t.Errorf("anonymous GET /v1/sites over http: %d, want 401", w.Code)
	}
	if got := w.Header().Get("WWW-Authenticate"); got != "" {
		t.Errorf("plaintext WWW-Authenticate %q, want no challenge", got)
	}
}

// Basic reads the API, and never writes it: a browser that keeps Basic
// credentials cannot change state with them, which is what keeps the CSRF
// exemption for bearer tokens safe.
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
	w = f.do(contentReq{host: "artifacts.test", path: "/v1/search?q=x", headers: https(basic("ada", f.token))})
	if w.Code != http.StatusOK {
		t.Errorf("GET /v1/search with Basic: %d, want 200", w.Code)
	}

	// An admin read that answers its own challenge.
	w = f.do(contentReq{host: "artifacts.test", path: "/v1/quota", headers: https(basic("admin", "admintok"))})
	if w.Code != http.StatusOK {
		t.Errorf("GET /v1/quota with Basic admin: %d, want 200", w.Code)
	}
	w = f.do(contentReq{host: "artifacts.test", path: "/admin/thumbs/" + string(site), headers: tlsOnly()})
	if w.Code != http.StatusUnauthorized {
		t.Errorf("GET /admin/thumbs anonymous: %d, want 401", w.Code)
	}
	if got := w.Header().Get("WWW-Authenticate"); got != "" {
		t.Errorf("GET /admin/thumbs: WWW-Authenticate %q, want no challenge off /v1 and /s/", got)
	}

	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/v1/users"},
		{http.MethodPost, "/v1/sites"},
		{http.MethodPost, "/v1/admin/backfill-sizes"},
		{http.MethodPatch, "/v1/sites/" + string(site)},
		{http.MethodPut, "/v1/sites/" + string(site) + "/password"},
		{http.MethodDelete, "/v1/sites/" + string(site)},
	} {
		// The admin token authenticates every one of these as a bearer.
		bearer := f.do(contentReq{method: tc.method, host: "artifacts.test", path: tc.path, headers: map[string]string{"Authorization": "Bearer admintok"}})
		if bearer.Code == http.StatusUnauthorized {
			t.Errorf("%s %s as bearer: 401, want a non-auth failure", tc.method, tc.path)
		}
		w := f.do(contentReq{method: tc.method, host: "artifacts.test", path: tc.path, headers: https(basic("admin", "admintok"))})
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s %s with Basic: %d, want 401", tc.method, tc.path, w.Code)
		}
		if got := w.Header().Get("WWW-Authenticate"); got != "" {
			t.Errorf("%s %s with Basic: WWW-Authenticate %q, want no challenge on a write", tc.method, tc.path, got)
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

// A browser that cached Basic credentials under /s/ still reaches its content
// host. Only an explicit bearer keeps a read on the admin host, so no page of a
// public or granted site runs there, and a grant still leads to its own form.
func TestBasicKeepsContentHostRedirect(t *testing.T) {
	f := newContentFixture(t)
	public := f.publish("", domain.VisPublic)
	granted := f.site() // owner-only, so a grant is allowed on it
	f.password(granted)
	private := f.site() // owner-only, no grant

	for _, tc := range []struct {
		name string
		site domain.SiteID
		auth string
		want int
	}{
		{"public with Basic", public, basic("ada", f.token), http.StatusFound},
		{"public anonymous", public, "", http.StatusFound},
		{"granted with Basic", granted, basic("ada", f.token), http.StatusFound},
		{"granted with bearer", granted, "Bearer " + f.token, http.StatusOK},
		{"no grant with Basic", private, basic("ada", f.token), http.StatusOK},
		{"no grant anonymous", private, "", http.StatusUnauthorized},
	} {
		q := contentReq{host: "artifacts.test", path: "/s/" + string(tc.site) + "/"}
		q.headers = tlsOnly()
		if tc.auth != "" {
			q.headers = https(tc.auth)
		}
		w := f.do(q)
		if w.Code != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, w.Code, tc.want)
			continue
		}
		if tc.want == http.StatusFound && !strings.HasPrefix(w.Header().Get("Location"), "https://"+hostOf(tc.site)+"/") {
			t.Errorf("%s: Location %q, want the content host", tc.name, w.Header().Get("Location"))
		}
	}
}

// The content host keeps its own login forms: a protected page there redirects
// to the password form instead of prompting for a token.
func TestNoChallengeOnContentHost(t *testing.T) {
	f := newContentFixture(t)
	site := f.site()
	f.password(site)
	w := f.do(contentReq{host: hostOf(site), path: "/", headers: tlsOnly()})
	if w.Code != http.StatusSeeOther {
		t.Fatalf("anonymous content host read: %d, want 303", w.Code)
	}
	if !strings.HasPrefix(w.Header().Get("Location"), "/__ah/login?next=") {
		t.Errorf("Location %q, want the password form", w.Header().Get("Location"))
	}
	if got := w.Header().Get("WWW-Authenticate"); got != "" {
		t.Errorf("WWW-Authenticate %q, want no challenge on the content host", got)
	}
	// A client that sends Basic anyway is still read as its account.
	w = f.do(contentReq{host: hostOf(site), path: "/", headers: https(basic("ada", f.token))})
	if w.Code != http.StatusOK {
		t.Errorf("content host read with Basic: %d, want 200", w.Code)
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

// The challenge wrapper must not cost a streamed body its writer interfaces:
// io.Copy only takes a sendfile fast path through io.ReaderFrom.
func TestChallengeWriterKeepsInterfaces(t *testing.T) {
	inner := &fullWriter{ResponseRecorder: httptest.NewRecorder()}
	w := &basicChallengeWriter{ResponseWriter: inner}
	if _, ok := interface{}(w).(http.Flusher); !ok {
		t.Error("wrapper lost http.Flusher")
	}
	if _, ok := interface{}(w).(http.Hijacker); !ok {
		t.Error("wrapper lost http.Hijacker")
	}
	if _, ok := interface{}(w).(io.ReaderFrom); !ok {
		t.Error("wrapper lost io.ReaderFrom")
	}
	if _, err := w.ReadFrom(strings.NewReader("body")); err != nil {
		t.Errorf("ReadFrom: %v", err)
	}
	if got := inner.Body.String(); got != "body" {
		t.Errorf("ReadFrom wrote %q, want %q", got, "body")
	}
	w.WriteHeader(http.StatusUnauthorized)
	if got := inner.Header().Get("WWW-Authenticate"); got != challenge {
		t.Errorf("WWW-Authenticate %q, want %q", got, challenge)
	}
}

// A browser that cached a Basic credential keeps sending it after the token is
// rotated. It must still reach a public page or a grant form, and must not be met
// with a prompt for an account token, so the route is decided before the
// credential is read.
func TestStaleBasicStillReachesContentHost(t *testing.T) {
	f := newContentFixture(t)
	public := f.publish("", domain.VisPublic)
	granted := f.site()
	f.password(granted)
	private := f.site() // owner-only, no grant
	stale := basic("owner", f.token)
	ctx := context.Background()
	if err := f.db.SetUserTokenHash(ctx, f.owner.User, TokenHash("a-rotated-token")); err != nil {
		t.Fatal(err)
	}
	if w := f.do(contentReq{host: "artifacts.test", path: "/v1/quota", headers: https(stale)}); w.Code != http.StatusUnauthorized {
		t.Fatalf("stale Basic on /v1/quota: %d, want 401", w.Code)
	}
	for _, tc := range []struct {
		name string
		site domain.SiteID
		want int
	}{
		{"public", public, http.StatusFound},
		{"granted", granted, http.StatusFound},
		{"no grant", private, http.StatusUnauthorized},
	} {
		w := f.do(contentReq{host: "artifacts.test", path: "/s/" + string(tc.site) + "/", headers: https(stale)})
		if w.Code != tc.want {
			t.Errorf("%s with stale Basic: %d, want %d", tc.name, w.Code, tc.want)
		}
	}
}

// X-Forwarded-Proto only counts from the proxy in TrustedProxies, so a stranger
// cannot make the server prompt for a token over a plaintext link.
func TestChallengeNeedsTLSOrTrustedProxy(t *testing.T) {
	f := newContentFixture(t)
	ask := func(addr, xfp string, tlsLink bool) (int, string) {
		// An http:// target keeps r.TLS nil unless the test sets it, so the
		// forwarded header and the peer decide on their own.
		r := httptest.NewRequest(http.MethodGet, "http://artifacts.test/v1/sites", nil)
		if xfp != "" {
			r.Header.Set("X-Forwarded-Proto", xfp)
		}
		if tlsLink {
			r.TLS = &tls.ConnectionState{}
		}
		r.RemoteAddr = addr
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, r)
		return w.Code, w.Header().Get("WWW-Authenticate")
	}
	rows := []struct {
		name      string
		addr, xfp string
		tlsLink   bool
		want      string
	}{
		{"stranger claims https", "198.51.100.7:5555", "https", false, ""},
		{"trusted proxy says https", "192.0.2.1:5555", "https", false, challenge},
		{"trusted proxy says the browser's link is http", "192.0.2.1:5555", "http", true, ""},
		{"trusted proxy says nothing, link is TLS", "192.0.2.1:5555", "", true, challenge},
	}
	for _, tc := range rows {
		code, got := ask(tc.addr, tc.xfp, tc.tlsLink)
		if code != http.StatusUnauthorized || got != tc.want {
			t.Errorf("%s: %d %q, want 401 with %q", tc.name, code, got, tc.want)
		}
	}
}

// With no content domain there is no redirect to fall back on, so a stale Basic
// credential is read as plain anonymous: a public artifact stays readable and a
// private one still asks. A bad bearer token is a deliberate act, so it stays a
// failure.
func TestStaleBasicReadsAsAnonymous(t *testing.T) {
	f := newContentFixture(t)
	f.srv.ContentDomain = "" // single-host deployment: /s/ serves directly
	public := f.publish("", domain.VisPublic)
	private := f.site()
	ctx := context.Background()
	if err := f.db.SetUserTokenHash(ctx, f.owner.User, TokenHash("a-rotated-token")); err != nil {
		t.Fatal(err)
	}
	stale := https(basic("owner", f.token))
	if w := f.do(contentReq{host: "artifacts.test", path: "/s/" + string(public) + "/", headers: stale}); w.Code != http.StatusOK {
		t.Errorf("public with stale Basic: %d, want 200", w.Code)
	}
	w := f.do(contentReq{host: "artifacts.test", path: "/s/" + string(private) + "/", headers: stale})
	if w.Code != http.StatusUnauthorized {
		t.Errorf("private with stale Basic: %d, want 401", w.Code)
	}
	if got := w.Header().Get("WWW-Authenticate"); got != challenge {
		t.Errorf("WWW-Authenticate %q, want %q", got, challenge)
	}
	if w := f.do(contentReq{host: "artifacts.test", path: "/s/" + string(public) + "/", headers: https("Bearer wrong-token")}); w.Code != http.StatusUnauthorized {
		t.Errorf("public with a bad bearer: %d, want 401", w.Code)
	}
}

// A body served to an identified reader is not cacheable, so a rotated token or a
// removed team member cannot keep seeing it out of the browser's own cache. An
// anonymous public read keeps its cacheability.
func TestCredentialedReadIsNoStore(t *testing.T) {
	f := newContentFixture(t)
	f.srv.ContentDomain = ""
	public := f.publish("", domain.VisPublic)
	private := f.site()

	w := f.do(contentReq{host: "artifacts.test", path: "/s/" + string(private) + "/", headers: https(basic("owner", f.token))})
	if w.Code != http.StatusOK {
		t.Fatalf("private with Basic: %d, want 200", w.Code)
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Basic read: Cache-Control %q, want no-store", got)
	}
	if got := w.Header().Get("Cross-Origin-Resource-Policy"); got != "same-origin" {
		t.Errorf("Basic read: Cross-Origin-Resource-Policy %q, want same-origin", got)
	}
	w = f.do(contentReq{host: "artifacts.test", path: "/s/" + string(private) + "/", headers: https("Bearer " + f.token)})
	if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" ||
		w.Header().Get("Cross-Origin-Resource-Policy") != "same-origin" {
		t.Errorf("bearer read: %d Cache-Control %q CORP %q, want 200 no-store same-origin",
			w.Code, w.Header().Get("Cache-Control"), w.Header().Get("Cross-Origin-Resource-Policy"))
	}
	w = f.do(contentReq{host: "artifacts.test", path: "/s/" + string(public) + "/"})
	if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "" ||
		w.Header().Get("Cross-Origin-Resource-Policy") != "" {
		t.Errorf("anonymous public read: %d Cache-Control %q CORP %q, want 200 with neither override",
			w.Code, w.Header().Get("Cache-Control"), w.Header().Get("Cross-Origin-Resource-Policy"))
	}
}

// fullWriter is what a real net/http writer offers: all three interfaces.
type fullWriter struct {
	*httptest.ResponseRecorder
}

func (w *fullWriter) Flush() {}

func (w *fullWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return nil, nil, errors.New("hijacked")
}

func (w *fullWriter) ReadFrom(src io.Reader) (int64, error) {
	return io.Copy(&bufferWriter{w: w.ResponseRecorder}, src)
}

type bufferWriter struct{ w io.Writer }

func (b *bufferWriter) Write(p []byte) (int, error) { return b.w.Write(p) }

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
