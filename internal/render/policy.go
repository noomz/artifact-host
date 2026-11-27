// Package render draws a thumbnail of one version of a site in a headless
// Chromium sidecar (V19, V20). The page is untrusted: every request it makes
// pauses in ah, which answers it from S3, fetches it from a listed CDN, or
// fails it. Nothing else reaches the network.
package render

import (
	"net/url"
	"strings"

	"github.com/noomz/artifact-host/internal/domain"
)

// CDNOrigins are the only origins besides the job's own that a page may load
// from while it renders (V19): the CDN list of private-sharing V12, which the
// content host's CSP names too.
var CDNOrigins = []string{
	"https://cdn.jsdelivr.net",
	"https://unpkg.com",
	"https://cdnjs.cloudflare.com",
	"https://esm.sh",
	"https://fonts.googleapis.com",
	"https://fonts.gstatic.com",
}

var cdnHosts = func() map[string]bool {
	m := map[string]bool{}
	for _, o := range CDNOrigins {
		m[strings.TrimPrefix(o, "https://")] = true
	}
	return m
}()

// renderDomain is the parent of each job's synthetic origin. A .invalid name
// never resolves (RFC 6761), so only ah's interception can answer it.
const renderDomain = "render.invalid"

// Origin is the synthetic origin a job's page loads from.
func Origin(site domain.SiteID) string {
	return "https://" + string(site) + "." + renderDomain
}

// route is what ah does with one paused request.
type route int

const (
	deny route = iota
	// own: fulfilled by ah from the job's pinned version in S3.
	own
	// cdn: fetched by ah from a listed CDN origin.
	cdn
)

// classify decides a paused request by its method and URL as Chrome reports
// them. Only https on port 443 passes, to the job's own origin (GET or HEAD)
// or to a listed CDN origin (GET). Hosts compare exactly: Chrome sends them
// canonical, and anything else fails closed.
func classify(method, raw string, site domain.SiteID) (route, *url.URL) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Opaque != "" {
		return deny, nil
	}
	if p := u.Port(); p != "" && p != "443" {
		return deny, nil
	}
	host := u.Hostname()
	switch {
	case host == string(site)+"."+renderDomain && (method == "GET" || method == "HEAD"):
		return own, u
	case cdnHosts[host] && method == "GET":
		return cdn, u
	}
	return deny, nil
}

// isCDN reports whether u is on a listed CDN origin, for redirect targets.
func isCDN(u *url.URL) bool {
	r, _ := classify("GET", u.String(), "")
	return r == cdn
}
