package httpapi

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/noomz/artifact-host/internal/domain"
	"github.com/noomz/artifact-host/internal/sites"
)

const (
	cookieGrant = "ah_grant"

	// contentCSP stops a published page sending data out through forms, fetch,
	// or remote images. Allowing any script host would leak data through the
	// request URL, so the CDN list is fixed.
	contentCSP = "default-src 'self' data: blob:; " +
		"script-src 'self' 'unsafe-inline' 'unsafe-eval' https://cdn.jsdelivr.net https://unpkg.com https://cdnjs.cloudflare.com https://esm.sh; " +
		"style-src 'self' 'unsafe-inline' https://cdn.jsdelivr.net https://unpkg.com https://cdnjs.cloudflare.com https://fonts.googleapis.com; " +
		"font-src 'self' data: https://fonts.gstatic.com https://cdn.jsdelivr.net; " +
		"img-src 'self' data: blob:; " +
		"connect-src 'self'; " +
		"form-action 'none'; " +
		"base-uri 'none'; " +
		"object-src 'none'; " +
		"frame-ancestors 'none'"

	// style-src 'unsafe-inline' lets the login and link pages carry their own
	// styling. The pages hold no user-supplied markup, so an inline stylesheet
	// cannot be injected.
	serverPageCSP = "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'"
)

var (
	contentIDPattern     = regexp.MustCompile(`^[0-9a-f]{32}$`)
	contentDomainPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)
)

// ParseContentDomain validates the configured domain. It refuses a domain that
// covers the base URL's host, because that host's admin and API would then be
// routed as content.
func ParseContentDomain(raw, baseURL string) (string, error) {
	d := strings.ToLower(strings.TrimSpace(raw))
	if d == "" {
		return "", nil
	}
	if !contentDomainPattern.MatchString(d) {
		return "", fmt.Errorf("content domain %q must be a bare hostname", raw)
	}
	base, err := url.Parse(baseURL)
	if err != nil {
		return "", fmt.Errorf("base URL: %w", err)
	}
	if h := strings.ToLower(base.Hostname()); h == d || strings.HasSuffix(h, "."+d) {
		return "", fmt.Errorf("content domain %q covers base URL host %q", d, h)
	}
	return d, nil
}

// contentLabel reports whether host is the content domain or under it, and
// returns what precedes the domain. Case and trailing dots do not change the
// answer, so no spelling of a content host falls through to the admin router. A
// trailing dot leaves label unusable, so such a host is routed here and gets 404.
func contentLabel(host, contentDomain string) (label string, ok bool) {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(host)
	bare := strings.TrimRight(host, ".")
	if bare != contentDomain && !strings.HasSuffix(bare, "."+contentDomain) {
		return "", false
	}
	return strings.TrimSuffix(host, "."+contentDomain), true
}

// contentHandler is a separate router, so admin and API handlers cannot be
// reached from a content host.
func (s *Server) contentHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /"+sites.ReservedDir+"/login", s.grantLoginGET)
	mux.HandleFunc("POST /"+sites.ReservedDir+"/login", s.grantLoginPOST)
	mux.HandleFunc("GET /"+sites.ReservedDir+"/link/{token}", s.linkGET)
	mux.HandleFunc("POST /"+sites.ReservedDir+"/link/{token}", s.linkPOST)
	mux.HandleFunc(dataPrefix, s.contentData)
	mux.HandleFunc(strings.TrimSuffix(dataPrefix, "/"), s.contentData)
	mux.HandleFunc("/"+sites.ReservedDir+"/", http.NotFound)
	mux.HandleFunc("/", s.serveContent)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "private, no-store")
		h.Set("X-Robots-Tag", "noindex")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Content-Security-Policy", serverPageCSP)
		// A worker could keep serving a page after its grants end, and could
		// intercept the server's own routes on this origin.
		if r.Header.Get("Service-Worker") != "" {
			http.NotFound(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// contentURL is the site's root on its content host. It takes scheme and port
// from the base URL, since both hosts sit behind the same listener.
func (s *Server) contentURL(id domain.SiteID) string {
	scheme, host := "https", string(id)+"."+s.ContentDomain
	if base, err := url.Parse(s.BaseURL); err == nil {
		if base.Scheme != "" {
			scheme = base.Scheme
		}
		if port := base.Port(); port != "" {
			host = net.JoinHostPort(host, port)
		}
	}
	return scheme + "://" + host + "/"
}

// hostSite is the site named by the request's content host, whatever its
// visibility or grants.
func (s *Server) hostSite(r *http.Request) (domain.Site, error) {
	label, ok := contentLabel(r.Host, s.ContentDomain)
	if !ok || !contentIDPattern.MatchString(label) {
		return domain.Site{}, domain.ErrNotFound
	}
	return s.Host.Meta.Site(r.Context(), domain.SiteID(label))
}

// contentSite is the host's site if it has an active grant and is not
// effectively public. The grant routes under /__ah/ use it, so a public site
// has none of them.
func (s *Server) contentSite(r *http.Request) (domain.Site, error) {
	site, err := s.hostSite(r)
	if err != nil {
		return domain.Site{}, err
	}
	chain, err := s.Host.Meta.Chain(r.Context(), domain.NodeID(site.ID))
	if err != nil {
		return domain.Site{}, err
	}
	if domain.EffectivePublic(chain) {
		return domain.Site{}, domain.ErrNotFound
	}
	return site, s.requireActiveGrant(r, site)
}

// requireActiveGrant answers ErrNotFound for a site without one, so a private
// site with no grant looks the same as no site.
func (s *Server) requireActiveGrant(r *http.Request, site domain.Site) error {
	active, err := s.Host.Meta.HasActiveGrant(r.Context(), site.ID, time.Now())
	if err != nil {
		return err
	}
	if !active {
		return domain.ErrNotFound
	}
	return nil
}

func (s *Server) serveContent(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.NotFound(w, r)
		return
	}
	site, err := s.hostSite(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	chain, err := s.Host.Meta.Chain(r.Context(), domain.NodeID(site.ID))
	if err != nil {
		writeErr(w, err)
		return
	}
	if domain.EffectivePublic(chain) {
		// Anyone may read it, so a search engine may index it. Visibility is
		// read every request, so no cache may keep it after it or a folder
		// above it turns private.
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Del("X-Robots-Tag")
	} else if err := s.requireActiveGrant(r, site); err != nil {
		writeErr(w, err)
		return
	} else if allowed, err := s.contentAllowed(r, site.ID, chain); err != nil {
		writeAccessErr(w, err)
		return
	} else if !allowed {
		// Same redirect for every grant type, so it does not reveal which exist.
		http.Redirect(w, r, "/"+sites.ReservedDir+"/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
		return
	}
	body, ctype, err := s.Host.OpenCurrent(r.Context(), site, r.URL.Path)
	if err != nil {
		writeErr(w, err)
		return
	}
	defer body.Close()
	if ctype != "" {
		w.Header().Set("Content-Type", ctype)
	}
	w.Header().Set("Content-Security-Policy", contentCSP)
	_, _ = io.Copy(w, body)
}

// contentAllowed reports whether the request may read the site at the head
// of chain, through an account token, a grant session, or a Basic password
// that is this site's link token or password (basicGrant). It checks the
// database on every request, so revocation, expiry, password change, and site
// delete apply to the next request. A Basic password that is no account token,
// link token, or password of the site is ErrUnauthorized, a 401 a script can
// see, never a challenge.
func (s *Server) contentAllowed(r *http.Request, site domain.SiteID, chain []domain.Node) (bool, error) {
	actor, err := s.optionalPrincipal(r)
	if errors.Is(err, domain.ErrUnauthorized) {
		actor = nil
	} else if err != nil {
		return false, err
	}
	grant, err := s.grantState(r, site)
	if err != nil {
		return false, err
	}
	if domain.Access(actor, chain, grant) {
		return true, nil
	}
	// The raw Basic password, since a site password is its exact bytes and may
	// be all spaces; tokens are trimmed inside basicGrant.
	_, raw, ok := r.BasicAuth()
	if !ok || raw == "" {
		return false, nil
	}
	// A token of a real account is never a link token or a password, and it
	// answers as the same token sent as bearer does: the form.
	if actor != nil {
		return false, nil
	}
	granted, err := s.basicGrant(r, site, strings.TrimSpace(raw))
	if err != nil {
		return false, err
	}
	if granted && domain.Access(nil, chain, domain.WithGrant) {
		return true, nil
	}
	return false, domain.ErrUnauthorized
}

// grantState reports whether the request carries a live grant session for
// site.
func (s *Server) grantState(r *http.Request, site domain.SiteID) (domain.GrantState, error) {
	session, err := s.grantSessionHash(r, site)
	if err != nil || session == nil {
		return domain.NoGrant, err
	}
	return domain.WithGrant, nil
}

// grantSessionHash is the hash of the request's grant session id when that
// session is live for site, else nil.
func (s *Server) grantSessionHash(r *http.Request, site domain.SiteID) ([]byte, error) {
	c, err := r.Cookie(hostCookieName(r, cookieGrant))
	if err != nil || c.Value == "" {
		return nil, nil
	}
	hash := TokenHash(c.Value)
	_, err = s.Host.Meta.GrantSession(r.Context(), site, hash, time.Now())
	if errors.Is(err, domain.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return hash, nil
}
