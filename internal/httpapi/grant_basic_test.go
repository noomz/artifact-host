package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/noomz/artifact-host/internal/domain"
)

const sitePW = "correct horse battery staple"

// basicGet reads path on site's content host, with pass as the Basic password
// when it is not empty.
func (f *contentFixture) basicGet(site domain.SiteID, path, pass string) *httptest.ResponseRecorder {
	f.t.Helper()
	q := contentReq{host: hostOf(site), path: path}
	if pass != "" {
		q.headers = map[string]string{"Authorization": basic("agent", pass)}
	}
	return f.do(q)
}

// countVerifies counts the argon2 password checks the server runs.
func (f *contentFixture) countVerifies() *int {
	n := new(int)
	f.srv.verifySitePassword = func(ctx context.Context, site domain.SiteID, pw string) (domain.PasswordID, error) {
		*n++
		return f.srv.Host.VerifyPassword(ctx, site, pw)
	}
	return n
}

func noChallenge(t *testing.T, label string, w *httptest.ResponseRecorder) {
	t.Helper()
	if got := w.Header().Get("WWW-Authenticate"); got != "" {
		t.Errorf("%s: WWW-Authenticate %q, want none", label, got)
	}
}

// The site password as the Basic password reads the site on its content host,
// pages and assets alike, the same access a password session gives.
func TestBasicSitePasswordReadsPage(t *testing.T) {
	f := newContentFixture(t)
	site := f.site()
	f.setPassword(site, sitePW)
	for _, tc := range []struct{ name, path, pass, body string }{
		{"page", "/", sitePW, "site home"},
		{"asset", "/v1/a.html", sitePW, "site v1 file"},
	} {
		w := f.basicGet(site, tc.path, tc.pass)
		if w.Code != http.StatusOK || w.Body.String() != tc.body {
			t.Errorf("%s: %d %q, want 200 %q", tc.name, w.Code, w.Body, tc.body)
		}
		if got := w.Header().Get("Cache-Control"); got != "private, no-store" {
			t.Errorf("%s: Cache-Control %q", tc.name, got)
		}
		noChallenge(t, tc.name, w)
	}
	w := f.do(contentReq{host: hostOf(site), path: "/", headers: map[string]string{"Authorization": basic("", sitePW)}})
	if w.Code != http.StatusOK {
		t.Errorf("empty username: %d, want 200", w.Code)
	}
}

// A wrong Basic password is a 401 a script can see, never a prompt. No Basic at
// all still leads a browser to the form.
func TestBasicSitePasswordWrong(t *testing.T) {
	f := newContentFixture(t)
	site := f.site()
	f.setPassword(site, sitePW)
	w := f.basicGet(site, "/", "not the password")
	if w.Code != http.StatusUnauthorized {
		t.Errorf("wrong password: %d, want 401", w.Code)
	}
	noChallenge(t, "wrong password", w)
	w = f.basicGet(site, "/", "")
	if w.Code != http.StatusSeeOther || !strings.HasPrefix(w.Header().Get("Location"), "/__ah/login?next=") {
		t.Errorf("no Basic: %d %q, want 303 to the form", w.Code, w.Header().Get("Location"))
	}
}

// One site's password opens only that site.
func TestBasicSitePasswordOtherSite(t *testing.T) {
	f := newContentFixture(t)
	a, b := f.site(), f.site()
	f.setPassword(a, sitePW)
	f.setPassword(b, "another site's password")
	if w := f.basicGet(a, "/", "another site's password"); w.Code != http.StatusUnauthorized {
		t.Errorf("site B's password on site A: %d, want 401", w.Code)
	}
}

// Changing the password ends Basic access on the next request, cache or not;
// clearing the only grant makes the site look absent.
func TestBasicSitePasswordChangeEndsAccess(t *testing.T) {
	f := newContentFixture(t)
	site := f.site()
	f.setPassword(site, sitePW)
	if w := f.basicGet(site, "/", sitePW); w.Code != http.StatusOK {
		t.Fatalf("before change: %d, want 200", w.Code)
	}
	f.setPassword(site, "the new password")
	if w := f.basicGet(site, "/", sitePW); w.Code != http.StatusUnauthorized {
		t.Errorf("old password after change: %d, want 401", w.Code)
	}
	if w := f.basicGet(site, "/", "the new password"); w.Code != http.StatusOK {
		t.Errorf("new password: %d, want 200", w.Code)
	}
	wantStatus(t, f.api(http.MethodDelete, "/v1/sites/"+string(site)+"/password", f.token, ""), http.StatusNoContent)
	if w := f.basicGet(site, "/", "the new password"); w.Code != http.StatusNotFound {
		t.Errorf("after clear: %d, want 404", w.Code)
	}
}

// A right password is checked with argon2 once, then served from the cache; a
// wrong one is never cached; a changed password is checked afresh.
func TestBasicSitePasswordCachesVerification(t *testing.T) {
	f := newContentFixture(t)
	site := f.site()
	f.setPassword(site, sitePW)
	n := f.countVerifies()
	for range 3 {
		if w := f.basicGet(site, "/", sitePW); w.Code != http.StatusOK {
			t.Fatalf("right password: %d", w.Code)
		}
	}
	if *n != 1 {
		t.Errorf("3 right reads ran %d argon2 checks, want 1", *n)
	}
	for range 2 {
		f.basicGet(site, "/", "wrong")
	}
	if *n != 3 {
		t.Errorf("after 2 wrong reads: %d checks, want 3", *n)
	}
	f.setPassword(site, "the new password")
	if w := f.basicGet(site, "/", sitePW); w.Code != http.StatusUnauthorized || *n != 4 {
		t.Errorf("old password after change: %d with %d checks, want 401 with 4", w.Code, *n)
	}
}

// Every argon2 check counts against the form's limit; the right password then
// waits like the form does, and a success clears this IP's failures.
func TestBasicSitePasswordRateLimit(t *testing.T) {
	f := newContentFixture(t)
	site := f.site()
	f.setPassword(site, sitePW)
	for range loginMaxFail - 1 {
		f.basicGet(site, "/", "wrong")
	}
	if w := f.basicGet(site, "/", sitePW); w.Code != http.StatusOK {
		t.Fatalf("right password under the limit: %d, want 200", w.Code)
	}
	for i := range loginMaxFail {
		if w := f.basicGet(site, "/", "wrong"); w.Code != http.StatusUnauthorized {
			t.Fatalf("wrong try %d after a success: %d, want 401", i+1, w.Code)
		}
	}
	w := f.basicGet(site, "/", "wrong")
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" {
		t.Errorf("over the limit: %d Retry-After %q, want 429 with Retry-After", w.Code, w.Header().Get("Retry-After"))
	}
	if w := f.basicGet(site, "/", "a password never tried"); w.Code != http.StatusTooManyRequests {
		t.Errorf("an uncached password over the limit: %d, want 429", w.Code)
	}
}

// A share link's token as the Basic password reads the site while the link
// lives, without argon2; another site's link does not.
func TestBasicLinkTokenReadsPage(t *testing.T) {
	f := newContentFixture(t)
	site, other := f.site(), f.site()
	f.setPassword(site, sitePW) // keeps a grant after the link is revoked
	l := f.createLink(site, "{}")
	ol := f.createLink(other, "{}")
	n := f.countVerifies()
	if w := f.basicGet(site, "/", l.token); w.Code != http.StatusOK || w.Body.String() != "site home" {
		t.Errorf("link token: %d %q, want 200", w.Code, w.Body)
	}
	if *n != 0 {
		t.Errorf("link token ran %d argon2 checks, want 0", *n)
	}
	if w := f.basicGet(site, "/", ol.token); w.Code != http.StatusUnauthorized {
		t.Errorf("another site's link token: %d, want 401", w.Code)
	}
	wantStatus(t, f.api(http.MethodDelete, "/v1/sites/"+string(site)+"/links/"+string(l.ID), f.token, ""), http.StatusNoContent)
	if w := f.basicGet(site, "/", l.token); w.Code != http.StatusUnauthorized {
		t.Errorf("revoked link token: %d, want 401", w.Code)
	}
}

// An account token is tried first, with no argon2 check, and answers exactly as
// the same token sent as bearer.
func TestBasicAccountTokenStillFirst(t *testing.T) {
	f := newContentFixture(t)
	site := f.site()
	f.setPassword(site, sitePW)
	n := f.countVerifies()
	if w := f.basicGet(site, "/", f.token); w.Code != http.StatusOK {
		t.Errorf("owner token: %d, want 200", w.Code)
	}
	if *n != 0 {
		t.Errorf("owner token ran %d argon2 checks, want 0", *n)
	}
	// A recognized account without access answers as bearer does: the form.
	if w := f.basicGet(site, "/", "other-token"); w.Code != http.StatusSeeOther {
		t.Errorf("token of an account without access: %d, want 303 like bearer", w.Code)
	}
	// A bearer token keeps today's answer: the form.
	w := f.do(contentReq{host: hostOf(site), path: "/", headers: map[string]string{"Authorization": "Bearer other-token"}})
	if w.Code != http.StatusSeeOther {
		t.Errorf("bearer without access: %d, want 303 (unchanged)", w.Code)
	}
}

// Site data stays a grant-session route: the Basic site password opens no data.
func TestBasicSitePasswordNotForData(t *testing.T) {
	f := newContentFixture(t)
	site := f.site()
	f.setPassword(site, sitePW)
	if err := f.db.SetSiteData(context.Background(), site, true); err != nil {
		t.Fatal(err)
	}
	// Control: a password session does reach data, so a 404 below is the rule.
	sess := f.session(domain.GrantSession{Site: site, Password: f.passwordID(site)})
	ok := f.do(contentReq{host: hostOf(site), path: "/__ah/data/notes", cookie: sess, headers: map[string]string{"X-AH-Data": "1"}})
	if ok.Code != http.StatusOK {
		t.Fatalf("control: data with a password session: %d, want 200", ok.Code)
	}
	w := f.do(contentReq{host: hostOf(site), path: "/__ah/data/notes", headers: map[string]string{"X-AH-Data": "1", "Authorization": basic("agent", sitePW)}})
	if w.Code != http.StatusNotFound {
		t.Errorf("data with Basic site password: %d, want 404", w.Code)
	}
}

// The admin host never takes a site password: /s/ is for account tokens.
func TestBasicSitePasswordNotOnAdminHost(t *testing.T) {
	f := newContentFixture(t)
	site := f.site()
	f.setPassword(site, sitePW)
	w := f.do(contentReq{host: "artifacts.test", path: "/s/" + string(site) + "/", headers: map[string]string{"Authorization": basic("agent", sitePW)}})
	if w.Code == http.StatusOK {
		t.Errorf("/s/ with Basic site password: 200, want no access")
	}
}

func (f *contentFixture) passwordID(site domain.SiteID) domain.PasswordID {
	f.t.Helper()
	p, err := f.db.SitePassword(context.Background(), site)
	if err != nil {
		f.t.Fatal(err)
	}
	return p.ID
}

// A site password is its exact bytes, as in the form: spaces around it are part
// of it, while a token is trimmed.
func TestBasicSitePasswordKeepsSpaces(t *testing.T) {
	f := newContentFixture(t)
	site := f.site()
	spaced := "  spaced password  "
	f.setPassword(site, spaced)
	if w := f.basicGet(site, "/", spaced); w.Code != http.StatusOK {
		t.Errorf("exact spaced password: %d, want 200", w.Code)
	}
	if w := f.basicGet(site, "/", strings.TrimSpace(spaced)); w.Code != http.StatusUnauthorized {
		t.Errorf("password without its spaces: %d, want 401", w.Code)
	}
	l := f.createLink(site, "{}")
	if w := f.basicGet(site, "/", " "+l.token+" "); w.Code != http.StatusOK {
		t.Errorf("padded link token: %d, want 200 (trimmed)", w.Code)
	}
}

// Parallel reads with the same right password share one argon2 check, so a
// script that fetches many assets at once after a restart is not limited.
func TestBasicSitePasswordParallelReadsShareOneCheck(t *testing.T) {
	f := newContentFixture(t)
	site := f.site()
	f.setPassword(site, sitePW)
	var checks atomic.Int32
	const readers = loginMaxFail + 3
	f.srv.verifySitePassword = func(ctx context.Context, s domain.SiteID, pw string) (domain.PasswordID, error) {
		checks.Add(1)
		waitForWaiters(t, f.srv.sitePasses, readers-1)
		return f.srv.Host.VerifyPassword(ctx, s, pw)
	}
	codes := make([]int, readers)
	var wg sync.WaitGroup
	for i := range readers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i] = f.basicGet(site, "/", sitePW).Code
		}()
	}
	wg.Wait()
	for i, c := range codes {
		if c != http.StatusOK {
			t.Errorf("reader %d: %d, want 200", i, c)
		}
	}
	if n := checks.Load(); n != 1 {
		t.Errorf("%d parallel readers ran %d argon2 checks, want 1", readers, n)
	}
}

// A password of only spaces is a valid password, so Basic sends it as is.
func TestBasicSitePasswordAllSpaces(t *testing.T) {
	f := newContentFixture(t)
	site := f.site()
	spaces := strings.Repeat(" ", 10)
	f.setPassword(site, spaces)
	if w := f.basicGet(site, "/", spaces); w.Code != http.StatusOK {
		t.Errorf("all-spaces password: %d, want 200", w.Code)
	}
}

// A waiter shares the running check's verdict, right or wrong, but not a
// failure that belonged to that request, such as its own IP's limit or its
// canceled context: then the waiter runs its own check.
func TestPasswordCheckSharesOnlyVerdicts(t *testing.T) {
	for _, tc := range []struct {
		name       string
		leaderErr  error
		leaderOK   bool
		wantOK     bool
		wantErr    error
		wantChecks int32
	}{
		{"leader verified", nil, true, true, nil, 1},
		{"leader wrong", nil, false, false, nil, 1},
		{"leader limited", errTooManyAttempts, false, true, nil, 2},
		{"leader canceled", context.Canceled, false, true, nil, 2},
	} {
		c := newPasswordCache()
		var checks atomic.Int32
		started, release := make(chan struct{}), make(chan struct{})
		go func() {
			_, _ = c.once(context.Background(), "k", nil, func() (bool, error) {
				checks.Add(1)
				close(started)
				<-release
				return tc.leaderOK, tc.leaderErr
			})
		}()
		<-started
		done := make(chan struct{})
		var ok bool
		var err error
		go func() {
			ok, err = c.once(context.Background(), "k", nil, func() (bool, error) { checks.Add(1); return true, nil })
			close(done)
		}()
		waitForWaiter(t, c, "k")
		close(release)
		<-done
		if ok != tc.wantOK || err != tc.wantErr || checks.Load() != tc.wantChecks {
			t.Errorf("%s: waiter got %v %v with %d checks, want %v %v with %d", tc.name, ok, err, checks.Load(), tc.wantOK, tc.wantErr, tc.wantChecks)
		}
	}
}

// waitForWaiter blocks until a request is parked on the running check for k.
func waitForWaiter(t *testing.T, c *passwordCache, k string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		run := c.inflight[k]
		joined := run != nil && run.waiters > 0
		c.mu.Unlock()
		if joined {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("no waiter joined the running check")
}

// A request canceled while it waits on another's check leaves without running
// one, and a canceled request never reserves a login attempt.
func TestCanceledBasicSpendsNoAttempt(t *testing.T) {
	c := newPasswordCache()
	started, release := make(chan struct{}), make(chan struct{})
	go func() {
		_, _ = c.once(context.Background(), "k", nil, func() (bool, error) { close(started); <-release; return false, context.Canceled })
	}()
	<-started
	ctx, cancel := context.WithCancel(context.Background())
	var ran atomic.Bool
	done := make(chan error)
	go func() {
		_, err := c.once(ctx, "k", nil, func() (bool, error) { ran.Store(true); return true, nil })
		done <- err
	}()
	waitForWaiter(t, c, "k")
	cancel()
	if err := <-done; err != context.Canceled || ran.Load() {
		t.Errorf("canceled waiter: err %v, ran its own check %v; want context.Canceled, false", err, ran.Load())
	}
	close(release)

	f := newContentFixture(t)
	site := f.site()
	f.setPassword(site, sitePW)
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Host = hostOf(site)
	cctx, ccancel := context.WithCancel(r.Context())
	ccancel()
	if _, err := f.srv.checkSitePassword(r.WithContext(cctx), site, "wrong"); err == nil {
		t.Error("check on a canceled request: no error")
	}
	if n := len(f.srv.grantLogins.fail[string(site)]); n != 0 {
		t.Errorf("canceled request reserved %d attempts, want 0", n)
	}
}

// A site with only a share link shares parallel password checks the same way,
// so the limit does not reveal whether a password exists.
func TestBasicLinkOnlySiteSharesChecks(t *testing.T) {
	f := newContentFixture(t)
	site := f.site()
	f.createLink(site, "{}") // a grant, but no password
	var checks atomic.Int32
	const readers = loginMaxFail + 3
	f.srv.verifySitePassword = func(ctx context.Context, s domain.SiteID, pw string) (domain.PasswordID, error) {
		checks.Add(1)
		waitForWaiters(t, f.srv.sitePasses, readers-1)
		return f.srv.Host.VerifyPassword(ctx, s, pw)
	}
	var wg sync.WaitGroup
	for range readers {
		wg.Add(1)
		go func() { defer wg.Done(); f.basicGet(site, "/", "a guess") }()
	}
	wg.Wait()
	if n := checks.Load(); n != 1 {
		t.Errorf("parallel guesses on a link-only site ran %d checks, want 1", n)
	}
}

// waitForWaiters blocks until n requests are parked on running checks.
func waitForWaiters(t *testing.T, c *passwordCache, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		got := 0
		for _, run := range c.inflight {
			got += run.waiters
		}
		c.mu.Unlock()
		if got >= n {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Errorf("only some of %d waiters joined", n)
}

// A check that failed before argon2 ran (a timeout waiting for a slot) gives
// its reserved attempt back: no password was tested.
func TestBasicCheckErrorRefundsAttempt(t *testing.T) {
	f := newContentFixture(t)
	site := f.site()
	f.setPassword(site, sitePW)
	f.srv.verifySitePassword = func(context.Context, domain.SiteID, string) (domain.PasswordID, error) {
		return "", context.DeadlineExceeded
	}
	for range loginMaxFail + 1 {
		f.basicGet(site, "/", sitePW)
	}
	f.srv.grantLogins.mu.Lock()
	n := 0
	for k, v := range f.srv.grantLogins.fail {
		if strings.HasPrefix(k, string(site)) {
			n += len(v)
		}
	}
	f.srv.grantLogins.mu.Unlock()
	if n != 0 {
		t.Errorf("%d attempts kept after checks that never ran, want 0", n)
	}
}

// basicGetFrom is basicGet from a client the proxy names in X-Forwarded-For.
func (f *contentFixture) basicGetFrom(site domain.SiteID, pass, ip string) *httptest.ResponseRecorder {
	f.t.Helper()
	return f.do(contentReq{host: hostOf(site), path: "/", headers: map[string]string{
		"Authorization": basic("agent", pass), "X-Forwarded-For": ip,
	}})
}

// A client at the limit is refused before the cache is consulted, so a cache
// another client keeps warm cannot answer its guesses: a hit would say "right".
func TestBasicCacheHitStillLimited(t *testing.T) {
	f := newContentFixture(t)
	site := f.site()
	f.setPassword(site, sitePW)
	const owner, attacker = "198.51.100.1", "198.51.100.66"
	if w := f.basicGetFrom(site, sitePW, owner); w.Code != http.StatusOK {
		t.Fatalf("owner warms the cache: %d", w.Code)
	}
	for range loginMaxFail {
		f.basicGetFrom(site, "guess", attacker)
	}
	if w := f.basicGetFrom(site, sitePW, attacker); w.Code != http.StatusTooManyRequests {
		t.Errorf("limited client with the cached right password: %d, want 429", w.Code)
	}
	if w := f.basicGetFrom(site, sitePW, owner); w.Code != http.StatusOK {
		t.Errorf("owner still reads from the cache: %d, want 200", w.Code)
	}
}

// A password changed while its old value is being checked does not open the
// site: the check must still match the current password when it ends.
func TestBasicPasswordChangedDuringCheck(t *testing.T) {
	f := newContentFixture(t)
	site := f.site()
	f.setPassword(site, sitePW)
	changed := false
	f.srv.verifySitePassword = func(ctx context.Context, s domain.SiteID, pw string) (domain.PasswordID, error) {
		id, err := f.srv.Host.VerifyPassword(ctx, s, pw)
		if !changed {
			changed = true
			f.setPassword(site, "the new password")
		}
		return id, err
	}
	if w := f.basicGet(site, "/", sitePW); w.Code != http.StatusUnauthorized {
		t.Errorf("old password verified while it was replaced: %d, want 401", w.Code)
	}
	if w := f.basicGet(site, "/", sitePW); w.Code != http.StatusUnauthorized {
		t.Errorf("old password afterwards: %d, want 401 (not cached)", w.Code)
	}
	if w := f.basicGet(site, "/", "the new password"); w.Code != http.StatusOK {
		t.Errorf("new password: %d, want 200", w.Code)
	}
}

// release takes back exactly the attempt it reserved, not the newest one.
func TestLoginLimitReleaseExact(t *testing.T) {
	l := newLoginLimit()
	first, ok := l.reserveOne(limitKey{"k", 5})
	if !ok {
		t.Fatal("first reserve refused")
	}
	time.Sleep(time.Millisecond)
	if _, ok := l.reserveOne(limitKey{"k", 5}); !ok {
		t.Fatal("second reserve refused")
	}
	second := l.fail["k"][1]
	l.release(first)
	if got := l.fail["k"]; len(got) != 1 || !got[0].Equal(second) {
		t.Errorf("after releasing the first: %v, want only the second %v", got, second)
	}
}

// At its last allowed attempt, a client's parallel reads with the right
// password may be refused while the check that took that attempt runs (a client
// at the limit joins no check), but that check opens the site and clears the
// client's failures, so the next read succeeds.
func TestBasicParallelReadsAtLastAttempt(t *testing.T) {
	f := newContentFixture(t)
	site := f.site()
	f.setPassword(site, sitePW)
	const ip = "198.51.100.7"
	for range loginMaxFail - 1 {
		f.basicGetFrom(site, "guess", ip)
	}
	const readers = 4
	codes := make([]int, readers)
	var wg sync.WaitGroup
	for i := range readers {
		wg.Add(1)
		go func() { defer wg.Done(); codes[i] = f.basicGetFrom(site, sitePW, ip).Code }()
	}
	wg.Wait()
	ok := 0
	for i, c := range codes {
		switch c {
		case http.StatusOK:
			ok++
		case http.StatusTooManyRequests:
		default:
			t.Errorf("reader %d: %d, want 200 or 429", i, c)
		}
	}
	if ok == 0 {
		t.Error("no reader got through, want the leading check to open the site")
	}
	if w := f.basicGetFrom(site, sitePW, ip); w.Code != http.StatusOK {
		t.Errorf("read after the check succeeded: %d, want 200", w.Code)
	}
}

// A cache entry belongs to the client that verified it: another client's
// guesses never hit it, at the limit or not.
func TestBasicCacheIsPerClient(t *testing.T) {
	f := newContentFixture(t)
	site := f.site()
	f.setPassword(site, sitePW)
	n := f.countVerifies()
	f.basicGetFrom(site, sitePW, "198.51.100.1")
	f.basicGetFrom(site, sitePW, "198.51.100.1")
	if *n != 1 {
		t.Fatalf("one client, two reads: %d checks, want 1", *n)
	}
	f.basicGetFrom(site, sitePW, "198.51.100.2")
	if *n != 2 {
		t.Errorf("a second client's read: %d checks, want 2 (its own check)", *n)
	}
}

// Reservations made in the same instant stay distinct, so release can never
// take back another request's attempt.
func TestLoginLimitReservationsAreDistinct(t *testing.T) {
	l := newLoginLimit()
	var all []reservation
	for range 50 {
		r, ok := l.reserveOne(limitKey{"k", 1000})
		if !ok {
			t.Fatal("reserve refused")
		}
		all = append(all, r)
	}
	seen := map[time.Time]bool{}
	for _, r := range all {
		if seen[r.at] {
			t.Fatalf("two reservations share the instant %v", r.at)
		}
		seen[r.at] = true
	}
}

// Clients behind one IP share its limit: once it is reached, even a password
// another client on that IP has warmed in the cache is refused, as the form
// refuses it.
func TestBasicSharedIPCacheStillLimited(t *testing.T) {
	f := newContentFixture(t)
	site := f.site()
	f.setPassword(site, sitePW)
	const nat = "198.51.100.50"
	if w := f.basicGetFrom(site, sitePW, nat); w.Code != http.StatusOK {
		t.Fatalf("viewer warms the cache: %d", w.Code)
	}
	for range loginMaxFail {
		f.basicGetFrom(site, "guess", nat)
	}
	if w := f.basicGetFrom(site, sitePW, nat); w.Code != http.StatusTooManyRequests {
		t.Errorf("right password from an IP at the limit, cache warm: %d, want 429", w.Code)
	}
}

// A check canceled after argon2 but before its result is used keeps no attempt.
func TestBasicCancelAfterCheckKeepsNoAttempt(t *testing.T) {
	f := newContentFixture(t)
	site := f.site()
	f.setPassword(site, sitePW)
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Host = hostOf(site)
	ctx, cancel := context.WithCancel(r.Context())
	f.srv.verifySitePassword = func(c context.Context, s domain.SiteID, pw string) (domain.PasswordID, error) {
		id, err := f.srv.Host.VerifyPassword(c, s, pw)
		cancel() // gone after argon2, before the password ID is read again
		return id, err
	}
	if ok, err := f.srv.checkSitePassword(r.WithContext(ctx), site, sitePW); ok || err == nil {
		t.Errorf("canceled after argon2: ok %v err %v, want false with an error", ok, err)
	}
	if n := len(f.srv.grantLogins.fail[string(site)]); n != 0 {
		t.Errorf("%d attempts kept, want 0", n)
	}
}
