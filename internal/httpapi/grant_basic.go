package httpapi

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/noomz/artifact-host/internal/domain"
)

// basicGrant reports whether pass, the trimmed Basic password of a page read
// on site's content host, is a live share link token of that site, or whether
// the Basic password as sent is the site's password. It gives the request what
// a link or password session gives, for this request only: no session is
// stored and no cookie is set.
//
// A link token costs one hash lookup and is trimmed like any token. A password
// is its exact bytes, as in the form, and costs argon2: a verified one is
// cached, parallel checks of the same one share a single argon2 run, and every
// run is an attempt in the same limit as the login form.
func (s *Server) basicGrant(r *http.Request, site domain.SiteID, pass string) (bool, error) {
	ctx := r.Context()
	if pass != "" {
		if _, err := s.Host.LinkByToken(ctx, site, pass); err == nil {
			return true, nil
		} else if !errors.Is(err, domain.ErrNotFound) {
			return false, err
		}
	}
	_, raw, _ := r.BasicAuth()
	// With no password, current.ID is empty and VerifyPassword still costs
	// argon2 and says no: the same limited, shared attempt as a wrong password,
	// so the answers do not tell whether the site has one.
	current, err := s.Host.Meta.SitePassword(ctx, site)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return false, err
	}
	// The key names this client too: a cache entry or a running check only
	// ever answers the client that earned it through a limited argon2 check,
	// so no client can test its guesses against another's warm cache.
	//
	// A client at the limit gets no cache hit and joins no running check, as
	// the form refuses it even the right password: clients behind one IP share
	// it, and a hit would otherwise tell such a client its guess is right.
	keys := s.grantLimitKeys(r, site)
	open := func(decide func()) bool { return s.grantLogins.whileOpen(keys, decide) }
	return s.sitePasses.once(ctx, s.sitePasses.id(site, current.ID, s.clientIP(r), raw), open, func() (bool, error) {
		return s.checkSitePassword(r, site, raw)
	})
}

// checkSitePassword runs argon2 for raw as one limited attempt and caches a
// success under the password it matched.
func (s *Server) checkSitePassword(r *http.Request, site domain.SiteID, raw string) (bool, error) {
	// A request that is already gone must not spend an attempt.
	if err := r.Context().Err(); err != nil {
		return false, err
	}
	keys := s.grantLimitKeys(r, site)
	ipKey, siteKey := keys[0].key, keys[1].key
	res, ok := s.grantLogins.reserveOne(keys...)
	if !ok {
		return false, errTooManyAttempts
	}
	verify := s.verifySitePassword
	if verify == nil {
		verify = s.Host.VerifyPassword
	}
	id, err := verify(r.Context(), site, raw)
	if errors.Is(err, domain.ErrUnauthorized) {
		return false, nil
	}
	if err != nil {
		// No verdict (a timeout waiting for an argon2 slot, a canceled
		// request): no password was tested, so this attempt is given back.
		s.grantLogins.release(res)
		return false, err
	}
	// The password may have changed or been cleared while its old hash was
	// being checked; like the form, only the current one opens the site.
	if current, err := s.Host.Meta.SitePassword(r.Context(), site); err != nil || current.ID != id {
		if err != nil && !errors.Is(err, domain.ErrNotFound) {
			// No verdict reaches the client (its request is gone, or the
			// read failed), so this attempt is given back.
			s.grantLogins.release(res)
			return false, err
		}
		return false, nil
	}
	s.grantLogins.clear(ipKey)
	s.grantLogins.release(reservation{at: res.at, keys: []string{siteKey}})
	s.sitePasses.add(s.sitePasses.id(site, id, s.clientIP(r), raw))
	return true, nil
}

// grantLimitKeys are the login form's limit keys for site: this client on
// this site, then the site as a whole.
func (s *Server) grantLimitKeys(r *http.Request, site domain.SiteID) []limitKey {
	siteKey := string(site)
	return []limitKey{{siteKey + "|" + s.clientIP(r), loginMaxFail}, {siteKey, grantFailsPerSite}}
}

var errTooManyAttempts = errors.New("too many attempts")

// writeAccessErr answers a content host access check: the login form's 429 for
// a limited Basic password, else writeErr.
func writeAccessErr(w http.ResponseWriter, err error) {
	if errors.Is(err, errTooManyAttempts) {
		w.Header().Set("Retry-After", strconv.Itoa(int(loginWindow.Seconds())))
		http.Error(w, "Too many attempts. Try again later.", http.StatusTooManyRequests)
		return
	}
	writeErr(w, err)
}

const (
	passwordCacheMax = 1024
	passwordCacheTTL = 10 * time.Minute
)

// passwordCache remembers site passwords that passed argon2, so a script that
// sends one on every page and asset runs argon2 once. An entry is keyed by
// HMAC(site, PasswordID, client IP, password) under a key made at startup: a
// new or cleared password has a new or no PasswordID, so it misses on the next
// request; an entry answers only the client that verified it; and the map
// holds nothing an offline guess could test.
type passwordCache struct {
	mu       sync.Mutex
	key      []byte
	m        map[string]time.Time
	inflight map[string]*passwordCheck
}

// passwordCheck is one argon2 run that parallel requests with the same key
// wait on instead of starting their own. waiters counts them, for tests.
type passwordCheck struct {
	done    chan struct{}
	waiters int
	ok      bool
	err     error
}

func newPasswordCache() *passwordCache {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		panic(err) // crypto/rand does not fail on supported platforms
	}
	return &passwordCache{key: key, m: map[string]time.Time{}, inflight: map[string]*passwordCheck{}}
}

func (c *passwordCache) id(site domain.SiteID, pw domain.PasswordID, client, pass string) string {
	mac := hmac.New(sha256.New, c.key)
	for _, part := range []string{string(site), string(pw), client} {
		mac.Write([]byte(part))
		mac.Write([]byte{0})
	}
	mac.Write([]byte(pass))
	return string(mac.Sum(nil))
}

// once answers true for a cached key. Otherwise it runs check, unless a check
// for the same key is already running, in which case it waits for that one
// and shares its verdict, so one guess costs one attempt however many requests
// carry it. open, when set, runs that decision only while the client is under
// its limit (errTooManyAttempts otherwise), atomically with the limit.
func (c *passwordCache) once(ctx context.Context, k string, open func(decide func()) bool, check func() (bool, error)) (bool, error) {
	for {
		var hit, lead bool
		var run *passwordCheck
		decide := func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			if exp, ok := c.m[k]; ok && time.Now().Before(exp) {
				hit = true
				return
			}
			if r, ok := c.inflight[k]; ok {
				r.waiters++
				run = r
				return
			}
			run = &passwordCheck{done: make(chan struct{})}
			c.inflight[k] = run
			lead = true
		}
		if open == nil {
			decide()
		} else if !open(decide) {
			return false, errTooManyAttempts
		}
		if hit {
			return true, nil
		}
		if lead {
			run.ok, run.err = check()
			c.mu.Lock()
			delete(c.inflight, k)
			c.mu.Unlock()
			close(run.done)
			return run.ok, run.err
		}
		select {
		case <-run.done:
		case <-ctx.Done():
			return false, ctx.Err()
		}
		if run.err == nil {
			return run.ok, nil
		}
		// The verdict is shared; a failure of that request (its IP's limit,
		// its canceled context) is not, so look again on this one's own.
	}
}

func (c *passwordCache) add(k string) {
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.m) >= passwordCacheMax {
		for key, exp := range c.m {
			if !now.Before(exp) {
				delete(c.m, key)
			}
		}
		if len(c.m) >= passwordCacheMax {
			clear(c.m)
		}
	}
	c.m[k] = now.Add(passwordCacheTTL)
}
