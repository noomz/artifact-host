package httpapi

import (
	"context"
	"crypto/subtle"
	"embed"
	"errors"
	"html/template"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/noomz/artifact-host/internal/domain"
	"github.com/noomz/artifact-host/internal/meta"
)

//go:embed templates/*.html
var adminFS embed.FS

var (
	tplLogin     = template.Must(template.ParseFS(adminFS, "templates/login.html"))
	tplDashboard = template.Must(template.New("dashboard.html").Funcs(template.FuncMap{"short": shortID[domain.SiteID], "bytes": formatBytes, "initial": initial}).ParseFS(adminFS, "templates/dashboard.html"))
	tplIssued    = template.Must(template.ParseFS(adminFS, "templates/issued.html"))
)

var adminErrText = map[string]string{
	"bad_form":      "That form was not valid.",
	"bad_token":     "That token was not accepted.",
	"rate":          "Too many sign-in attempts. Wait and try again.",
	"name":          "A name is required.",
	"user_required": "Pick a user.",
	"owns_sites":    "That user still owns sites or projects, or a default project with content. The empty default project goes with the user. Delete the other projects first: DELETE /v1/projects/{id}?recursive=true with the admin token.",
	"team_sites":    "That team still owns projects or is used by sites.",
	"quota_size":    "Enter a limit such as 500MiB, 1GiB, or a number of bytes. Leave it empty to use the default.",
}

type teamView struct {
	Team    domain.Team
	Members []domain.User
}

type linkView struct {
	domain.SiteLink
	Expired bool
}

type siteView struct {
	meta.AdminSite
	TeamName    string
	HasPassword bool
	Links       []linkView
	Thumb       bool
	// Path is the site's project and folders, top first, joined by " / ".
	Path string
	Tags []domain.Tag
	// DataBytes is the site's live data bytes (site-data I.admin).
	DataBytes int64
	// SameAs are the other sites whose current version has the same digest.
	SameAs []domain.SiteID
}

// DataSize is DataBytes for the dashboard.
func (v siteView) DataSize() string { return formatBytes(v.DataBytes) }

// Size is the current version's bytes for the dashboard.
func (v siteView) Size() string { return formatBytes(v.Bytes) }

// Short is the site id's 8-character prefix.
func (v siteView) Short() string { return shortID(v.ID) }

// displayName is what the dashboard calls a site. Fallback is set when the
// text is not the site's own name.
type displayName struct {
	Text     string
	Fallback bool
}

// Display is the site's name, else its page title, else "Untitled".
func (v siteView) Display() displayName {
	switch {
	case v.Name != "":
		return displayName{Text: v.Name}
	case v.Title != "":
		return displayName{Text: v.Title, Fallback: true}
	default:
		return displayName{Text: "Untitled", Fallback: true}
	}
}

// OwnerLabel is the owner's name, or the owner id's prefix if the user is gone.
func (v siteView) OwnerLabel() string {
	if v.OwnerName != "" {
		return v.OwnerName
	}
	return shortID(v.Owner)
}

// OwnerShort is the owner id's 8-character prefix.
func (v siteView) OwnerShort() string { return shortID(v.Owner) }

// UpdatedText is when the current version was published.
func (v siteView) UpdatedText() string {
	if v.Updated.IsZero() {
		return "—"
	}
	return v.Updated.UTC().Format("Jan 2, 2006")
}

// ActiveLinks are the site's links that have not expired.
func (v siteView) ActiveLinks() []linkView {
	var out []linkView
	for _, l := range v.Links {
		if !l.Expired {
			out = append(out, l)
		}
	}
	return out
}

// SearchText is what the dashboard search matches, lower-cased.
func (v siteView) SearchText() string {
	parts := []string{v.Name, v.Title, string(v.ID), v.Path, v.OwnerName}
	for _, t := range v.Tags {
		parts = append(parts, string(t))
	}
	return strings.ToLower(strings.Join(parts, " "))
}

// CurrentVersion is the current version among Versions, or nil.
func (v siteView) CurrentVersion() *meta.VersionInfo {
	for i := range v.Versions {
		if v.Versions[i].ID == v.Current {
			return &v.Versions[i]
		}
	}
	return nil
}

// initial is a name's first letter, upper-cased, for an avatar.
func initial(name string) string {
	for _, r := range name {
		return strings.ToUpper(string(r))
	}
	return "?"
}

func shortID[T ~string](id T) string {
	if len(id) > 8 {
		return string(id[:8])
	}
	return string(id)
}

type userView struct {
	domain.User
	Sites int
}

// dashStats is the summary strip over the Sites page.
type dashStats struct {
	Sites, Public, Team, Owner int
	ActiveLinks                int
	StoredBytes, DataBytes     int64
	// Duplicates counts copies: each group of sites with the same content
	// adds its size less one.
	Duplicates int
}

func (s dashStats) Stored() string { return formatBytes(s.StoredBytes) }
func (s dashStats) Data() string   { return formatBytes(s.DataBytes) }

type dashData struct {
	Users  []userView
	Teams  []teamView
	Sites  []siteView
	Quotas []quotaView
	Stats  dashStats
	Base   string
	Err    string
	CSRF   string
}

func adminErrMsg(code string) string {
	return adminErrText[code]
}

func (s *Server) mountAdmin(mux *http.ServeMux) {
	post := func(path string, h http.HandlerFunc) {
		mux.HandleFunc("POST "+path, s.csrfProtect(h))
	}
	mux.HandleFunc("GET /admin/login", s.adminLoginGET)
	mux.HandleFunc("GET /admin", s.adminHome)
	mux.HandleFunc("GET /admin/thumbs/{id}", s.adminThumbnail)
	post("/admin/login", s.adminLoginPOST)
	post("/admin/logout", s.adminLogout)
	post("/admin/users", s.adminCreateUser)
	post("/admin/users/{id}/rotate", s.adminRotateUser)
	post("/admin/users/{id}/delete", s.adminDeleteUser)
	post("/admin/teams", s.adminCreateTeam)
	post("/admin/teams/{id}/delete", s.adminDeleteTeam)
	post("/admin/teams/{id}/members", s.adminAddMember)
	post("/admin/teams/{id}/members/{uid}/delete", s.adminRemoveMember)
	post("/admin/sites/{id}/delete", s.adminDeleteSite)
	post("/admin/sites/{id}/data/clear", s.adminClearData)
	post("/admin/sites/{id}/password/delete", s.adminClearPassword)
	post("/admin/sites/{id}/links/{link_id}/delete", s.adminRevokeLink)
	post("/admin/quotas/{kind}/{id}", s.adminSetQuota)
}

func adminHeaders(w http.ResponseWriter) {
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
}

func (s *Server) adminLoginGET(w http.ResponseWriter, r *http.Request) {
	if s.sessionOK(r) {
		http.Redirect(w, r, "/admin", http.StatusSeeOther)
		return
	}
	csrf, err := ensureCSRF(w, r)
	if err != nil {
		http.Error(w, "session", http.StatusInternalServerError)
		return
	}
	adminHeaders(w)
	_ = tplLogin.Execute(w, map[string]string{"Err": adminErrMsg(r.URL.Query().Get("err")), "CSRF": csrf})
}

func (s *Server) adminLoginPOST(w http.ResponseWriter, r *http.Request) {
	ip := s.clientIP(r)
	if !s.logins.begin(ip) {
		http.Redirect(w, r, "/admin/login?err=rate", http.StatusSeeOther)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Redirect(w, r, "/admin/login?err=bad_form", http.StatusSeeOther)
		return
	}
	tok := strings.TrimSpace(r.FormValue("token"))
	if !s.adminEq(tok) {
		http.Redirect(w, r, "/admin/login?err=bad_token", http.StatusSeeOther)
		return
	}
	s.logins.clear(ip)
	sid, err := s.sessions.issue()
	if err != nil {
		http.Error(w, "session", http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, s.sessionCookie(r, sid, int(sessionTTL.Seconds())))
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

func (s *Server) adminLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(hostCookieName(r, cookieSession)); err == nil {
		s.sessions.revoke(c.Value)
	}
	http.SetCookie(w, s.sessionCookie(r, "", -1))
	http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
}

func (s *Server) adminHome(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	data, err := s.loadDash(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	data.Err = adminErrMsg(r.URL.Query().Get("err"))
	data.CSRF, err = ensureCSRF(w, r)
	if err != nil {
		http.Error(w, "session", http.StatusInternalServerError)
		return
	}
	adminHeaders(w)
	_ = tplDashboard.Execute(w, data)
}

func (s *Server) adminCreateUser(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	if err := r.ParseForm(); err != nil {
		s.adminErr(w, r, "bad_form")
		return
	}
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" {
		s.adminErr(w, r, "name")
		return
	}
	raw, hash := s.newToken()
	id := s.newUserID()
	if err := s.Host.Meta.CreateUser(r.Context(), id, name, hash); err != nil {
		s.adminErr(w, r, "bad_form")
		return
	}
	s.renderIssued(w, name, raw)
}

func (s *Server) adminRotateUser(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	id := domain.UserID(r.PathValue("id"))
	u, err := s.Host.Meta.User(r.Context(), id)
	if err != nil {
		s.adminErr(w, r, "bad_form")
		return
	}
	raw, hash := s.newToken()
	if err := s.Host.Meta.SetUserTokenHash(r.Context(), id, hash); err != nil {
		s.adminErr(w, r, "bad_form")
		return
	}
	s.renderIssued(w, u.Name, raw)
}

func (s *Server) renderIssued(w http.ResponseWriter, name, token string) {
	adminHeaders(w)
	_ = tplIssued.Execute(w, map[string]string{"Name": name, "Token": token})
}

func (s *Server) adminDeleteUser(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	if err := s.Host.Meta.DeleteUser(r.Context(), domain.UserID(r.PathValue("id"))); err != nil {
		if errors.Is(err, domain.ErrConflict) {
			s.adminErr(w, r, "owns_sites")
			return
		}
		s.adminErr(w, r, "bad_form")
		return
	}
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

func (s *Server) adminCreateTeam(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	if err := r.ParseForm(); err != nil {
		s.adminErr(w, r, "bad_form")
		return
	}
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" {
		s.adminErr(w, r, "name")
		return
	}
	if err := s.Host.Meta.CreateTeam(r.Context(), s.newTeamID(), name); err != nil {
		s.adminErr(w, r, "bad_form")
		return
	}
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

func (s *Server) adminDeleteTeam(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	if err := s.Host.Meta.DeleteTeam(r.Context(), domain.TeamID(r.PathValue("id"))); err != nil {
		if errors.Is(err, domain.ErrConflict) {
			s.adminErr(w, r, "team_sites")
			return
		}
		s.adminErr(w, r, "bad_form")
		return
	}
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

func (s *Server) adminAddMember(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	if err := r.ParseForm(); err != nil {
		s.adminErr(w, r, "bad_form")
		return
	}
	uid := domain.UserID(r.FormValue("user_id"))
	if uid == "" {
		s.adminErr(w, r, "user_required")
		return
	}
	if _, err := s.Host.Meta.User(r.Context(), uid); err != nil {
		s.adminErr(w, r, "bad_form")
		return
	}
	if err := s.Host.Meta.AddMember(r.Context(), domain.TeamID(r.PathValue("id")), uid); err != nil {
		s.adminErr(w, r, "bad_form")
		return
	}
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

func (s *Server) adminRemoveMember(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	if err := s.Host.Meta.RemoveMember(r.Context(), domain.TeamID(r.PathValue("id")), domain.UserID(r.PathValue("uid"))); err != nil {
		s.adminErr(w, r, "bad_form")
		return
	}
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

func (s *Server) adminDeleteSite(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	if err := s.Host.DeleteSite(r.Context(), domain.SiteID(r.PathValue("id"))); err != nil {
		s.adminErr(w, r, "bad_form")
		return
	}
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

// adminClearData deletes all of a site's data, as its owner can.
func (s *Server) adminClearData(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	if err := s.Host.ClearData(r.Context(), domain.Principal{Admin: true}, domain.SiteID(r.PathValue("id")), nil); err != nil {
		s.adminErr(w, r, "bad_form")
		return
	}
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

func (s *Server) adminClearPassword(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	if err := s.Host.Meta.ClearSitePassword(r.Context(), domain.SiteID(r.PathValue("id"))); err != nil {
		s.adminErr(w, r, "bad_form")
		return
	}
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

func (s *Server) adminRevokeLink(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	if err := s.Host.Meta.RevokeSiteLink(r.Context(), domain.SiteID(r.PathValue("id")), domain.LinkID(r.PathValue("link_id"))); err != nil {
		s.adminErr(w, r, "bad_form")
		return
	}
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

func (s *Server) loadDash(r *http.Request) (dashData, error) {
	ctx := r.Context()
	users, err := s.Host.Meta.ListUsers(ctx)
	if err != nil {
		return dashData{}, err
	}
	teams, err := s.Host.Meta.ListTeams(ctx)
	if err != nil {
		return dashData{}, err
	}
	var tv []teamView
	for _, t := range teams {
		ms, err := s.Host.Meta.Members(ctx, t.ID)
		if err != nil {
			return dashData{}, err
		}
		tv = append(tv, teamView{Team: t, Members: ms})
	}
	sites, err := s.Host.Meta.AdminSites(ctx)
	if err != nil {
		return dashData{}, err
	}
	teamNames := map[domain.TeamID]string{}
	for _, t := range teams {
		teamNames[t.ID] = t.Name
	}
	thumbs, err := s.Host.ThumbnailSites(ctx)
	if err != nil {
		return dashData{}, err
	}
	ids := make([]domain.NodeID, len(sites))
	for i, site := range sites {
		ids[i] = domain.NodeID(site.ID)
	}
	tags, _, err := s.Host.Meta.Tags(ctx, ids)
	if err != nil {
		return dashData{}, err
	}
	dataBytes, err := s.Host.Data.SiteBytes(ctx)
	if err != nil {
		return dashData{}, err
	}
	now := time.Now()
	views := make([]siteView, 0, len(sites))
	for _, site := range sites {
		access, err := s.Host.Grants(ctx, site.ID)
		if err != nil {
			return dashData{}, err
		}
		links := make([]linkView, 0, len(access.Links))
		for _, l := range access.Links {
			links = append(links, linkView{SiteLink: l, Expired: !l.ExpiresAt.After(now)})
		}
		path, err := s.adminSitePath(ctx, site.ID)
		if err != nil {
			return dashData{}, err
		}
		views = append(views, siteView{AdminSite: site, TeamName: teamNames[site.Team], HasPassword: access.HasPassword, Links: links, Thumb: thumbs[site.ID], Path: path, Tags: tags[domain.NodeID(site.ID)], DataBytes: dataBytes[site.ID]})
	}
	stats := markSameContent(views)
	sort.SliceStable(views, func(i, j int) bool { return views[i].Updated.After(views[j].Updated) })
	quotas, err := s.quotaViews(r)
	if err != nil {
		return dashData{}, err
	}
	owned := map[domain.UserID]int{}
	for _, v := range views {
		owned[v.Owner]++
	}
	uv := make([]userView, len(users))
	for i, u := range users {
		uv[i] = userView{User: u, Sites: owned[u.ID]}
	}
	return dashData{Users: uv, Teams: tv, Sites: views, Quotas: quotas, Stats: stats, Base: s.BaseURL}, nil
}

// markSameContent sets each site's SameAs to the other sites whose current
// version has its digest, and sums the dashboard's stats. A site with no
// digest yet matches nothing.
func markSameContent(views []siteView) dashStats {
	groups := map[string][]domain.SiteID{}
	var st dashStats
	for _, v := range views {
		if v.Digest != "" {
			groups[v.Digest] = append(groups[v.Digest], v.ID)
		}
		st.Sites++
		switch v.Visibility {
		case domain.VisPublic:
			st.Public++
		case domain.VisTeam:
			st.Team++
		case domain.VisOwner:
			st.Owner++
		}
		st.ActiveLinks += len(v.ActiveLinks())
		st.StoredBytes += v.Stored
		st.DataBytes += v.DataBytes
	}
	for _, g := range groups {
		if len(g) > 1 {
			st.Duplicates += len(g) - 1
		}
	}
	for i := range views {
		for _, id := range groups[views[i].Digest] {
			if id != views[i].ID && views[i].Digest != "" {
				views[i].SameAs = append(views[i].SameAs, id)
			}
		}
	}
	return st
}

func (s *Server) requireAdmin(w http.ResponseWriter, r *http.Request) bool {
	if s.adminPageOK(r) {
		return true
	}
	http.Redirect(w, r, "/admin/login", http.StatusSeeOther)
	return false
}

// adminPageOK admits /admin: the session cookie, or the admin token as a bearer.
// Basic is refused here: /admin is a browser page, and Basic is for scripts.
func (s *Server) adminPageOK(r *http.Request) bool {
	return s.sessionOK(r) || (hasBearer(r) && s.adminOK(r))
}

func (s *Server) adminErr(w http.ResponseWriter, r *http.Request, code string) {
	http.Redirect(w, r, "/admin?err="+code, http.StatusSeeOther)
}

func (s *Server) sessionOK(r *http.Request) bool {
	c, err := r.Cookie(hostCookieName(r, cookieSession))
	if err != nil {
		return false
	}
	return s.sessions.valid(c.Value)
}

func (s *Server) adminEq(got string) bool {
	if s.Admin == "" || got == "" || len(got) != len(s.Admin) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(s.Admin)) == 1
}

func (s *Server) sessionCookie(r *http.Request, val string, maxAge int) *http.Cookie {
	return &http.Cookie{
		Name:     hostCookieName(r, cookieSession),
		Value:    val,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   forwardedHTTPS(r),
	}
}

// forwardedHTTPS reports whether the browser's link is TLS. X-Forwarded-Proto
// wins when present, because dropUntrustedScheme lets it through only from the
// trusted proxy, and that proxy knows the browser's side even when its own link
// to this process is TLS. Without the header the connection decides.
func forwardedHTTPS(r *http.Request) bool {
	if xfp := r.Header.Get("X-Forwarded-Proto"); xfp != "" {
		return strings.EqualFold(xfp, "https")
	}
	return r.TLS != nil
}

// adminSitePath names the project and folders above site, top first. A site
// with no node yet shows no path.
func (s *Server) adminSitePath(ctx context.Context, site domain.SiteID) (string, error) {
	chain, err := s.Host.Meta.Chain(ctx, domain.NodeID(site))
	if errors.Is(err, domain.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	names := make([]string, 0, len(chain))
	for i := len(chain) - 1; i > 0; i-- {
		names = append(names, chain[i].Name)
	}
	return strings.Join(names, " / "), nil
}
