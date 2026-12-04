package httpapi

import (
	"archive/tar"
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/noomz/artifact-host/internal/domain"
	"github.com/noomz/artifact-host/internal/sites"
)

const maxBody = 32 << 20

var errBodyTooLarge = errors.New("upload exceeds 32 MiB limit")

type Server struct {
	Host    *sites.Host
	Admin   string
	BaseURL string
	// ContentDomain is the parent of per-site content hosts. Empty disables them.
	ContentDomain string
	// TrustedProxies are the peers whose X-Forwarded-For is read. Empty
	// means the header is ignored and every limit counts the peer address.
	TrustedProxies []netip.Prefix
	newUserID      func() domain.UserID
	newTeamID      func() domain.TeamID
	newToken       func() (raw string, hash []byte)
	sessions       *sessionStore
	logins         *loginLimit
	grantLogins    *loginLimit
	searches       *searchGate
	dataGate       *dataGate
}

func New(h *sites.Host, admin, baseURL string) *Server {
	return &Server{
		Host:        h,
		Admin:       admin,
		BaseURL:     strings.TrimRight(baseURL, "/"),
		newUserID:   func() domain.UserID { return domain.UserID(sites.NewID()) },
		newTeamID:   func() domain.TeamID { return domain.TeamID(sites.NewID()) },
		newToken:    newToken,
		sessions:    newSessionStore(),
		logins:      newLoginLimit(),
		grantLogins: newLoginLimit(),
		searches:    newSearchGate(),
		dataGate:    newDataGate(),
	}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("POST /v1/users", s.createUser)
	mux.HandleFunc("POST /v1/teams", s.createTeam)
	mux.HandleFunc("POST /v1/teams/{id}/members", s.addMember)
	mux.HandleFunc("POST /v1/admin/backfill-sizes", s.backfillSizes)
	mux.HandleFunc("POST /v1/sites", s.publish)
	mux.HandleFunc("GET /v1/sites", s.listSites)
	mux.HandleFunc("PATCH /v1/sites/{id}", s.patchSite)
	mux.HandleFunc("DELETE /v1/sites/{id}", s.deleteSite)
	mux.HandleFunc("POST /v1/projects", s.createProject)
	mux.HandleFunc("GET /v1/projects", s.listProjects)
	mux.HandleFunc("PATCH /v1/projects/{id}", s.patchProject)
	mux.HandleFunc("DELETE /v1/projects/{id}", s.deleteProject)
	mux.HandleFunc("POST /v1/projects/{id}/folders", s.createFolder)
	mux.HandleFunc("GET /v1/folders/{id}", s.getFolder)
	mux.HandleFunc("PATCH /v1/folders/{id}", s.patchFolder)
	mux.HandleFunc("DELETE /v1/folders/{id}", s.deleteFolder)
	mux.HandleFunc("PUT /v1/sites/{id}/password", s.setSitePassword)
	mux.HandleFunc("DELETE /v1/sites/{id}/password", s.clearSitePassword)
	mux.HandleFunc("POST /v1/sites/{id}/links", s.createSiteLink)
	mux.HandleFunc("DELETE /v1/sites/{id}/links/{link_id}", s.revokeSiteLink)
	mux.HandleFunc("GET /v1/sites/{id}/access", s.siteAccess)
	mux.HandleFunc("GET /v1/sites/{id}/thumbnail", s.siteThumbnail)
	mux.HandleFunc("GET /v1/sites/{id}/data", s.ownerDataStatus)
	mux.HandleFunc("DELETE /v1/sites/{id}/data", s.ownerDataClear)
	mux.HandleFunc("GET /v1/sites/{id}/data/export", s.ownerDataExport)
	mux.HandleFunc("/v1/sites/{id}/data/{path...}", s.ownerDocs)
	mux.HandleFunc("PUT /v1/sites/{id}/file-tags/{tag}", s.putFileTag)
	mux.HandleFunc("DELETE /v1/sites/{id}/file-tags/{tag}", s.deleteFileTag)
	mux.HandleFunc("PUT /v1/nodes/{id}/tags/{tag}", s.putNodeTag)
	mux.HandleFunc("DELETE /v1/nodes/{id}/tags/{tag}", s.deleteNodeTag)
	mux.HandleFunc("GET /v1/search", s.search)
	mux.HandleFunc("GET /v1/quota", s.getQuota)
	mux.HandleFunc("PUT /v1/quotas/{kind}/{id}", s.putQuota)
	mux.HandleFunc("GET /s/{id}", s.serve)
	mux.HandleFunc("GET /s/{id}/{path...}", s.serve)
	s.mountAdmin(mux)
	admin := s.challengeBasic(mux)
	if s.ContentDomain == "" {
		return s.dropUntrustedScheme(admin)
	}
	content := s.contentHandler()
	return s.dropUntrustedScheme(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := contentLabel(r.Host, s.ContentDomain); ok {
			content.ServeHTTP(w, r)
			return
		}
		admin.ServeHTTP(w, r)
	}))
}

// dropUntrustedScheme removes X-Forwarded-Proto unless the peer is in
// TrustedProxies. Only that proxy knows the browser's link, so after this every
// scheme check (cookie Secure and __Host-, CSRF origin, Basic challenge) reads
// one rule in forwardedHTTPS.
func (s *Server) dropUntrustedScheme(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if peer, err := peerAddr(r); err != nil || !s.trustedPeer(peer) {
			r.Header.Del("X-Forwarded-Proto")
		}
		next.ServeHTTP(w, r)
	})
}

// basicRealm is the realm in the Basic challenge. It names the site so a browser
// prompt says what it is asking for.
const basicRealm = `Basic realm="artifact-host"`

// challengeBasic answers a 401 on a read under /v1 or /s/ with a Basic challenge,
// so a browser prompts for the token and curl -u works. It stays off writes, where
// Basic is not a credential, off the content host, where a viewer who is not signed
// in gets the site's own password or share-link form instead of a prompt, and off a
// request that is not on TLS, where the prompt would ask a person to put on the
// wire, in base64, the same secret a bearer write signs with. Accepting Basic on a
// plaintext link is left alone: that is a script's own choice about its own link.
func (s *Server) challengeBasic(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !forwardedHTTPS(r) ||
			(r.Method != http.MethodGet && r.Method != http.MethodHead) ||
			(!strings.HasPrefix(r.URL.Path, "/v1/") && !strings.HasPrefix(r.URL.Path, "/s/")) {
			next.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(&basicChallengeWriter{ResponseWriter: w}, r)
	})
}

type basicChallengeWriter struct{ http.ResponseWriter }

func (w *basicChallengeWriter) WriteHeader(code int) {
	if code == http.StatusUnauthorized && w.Header().Get("WWW-Authenticate") == "" {
		w.Header().Set("WWW-Authenticate", basicRealm)
	}
	w.ResponseWriter.WriteHeader(code)
}

// Unwrap keeps http.ResponseController working through the wrapper, so a handler
// that sets a write deadline or flushes still reaches the real writer.
func (w *basicChallengeWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Flush, Hijack, and ReadFrom keep the interfaces the real writer had. Content
// bodies are streamed, and io.Copy only takes a sendfile fast path when the
// destination implements io.ReaderFrom, which a plain embedded interface loses.
func (w *basicChallengeWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *basicChallengeWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, &net.OpError{Op: "hijack", Err: errors.New("wrapped writer is not an http.Hijacker")}
	}
	return h.Hijack()
}

func (w *basicChallengeWriter) ReadFrom(src io.Reader) (int64, error) {
	if rf, ok := w.ResponseWriter.(io.ReaderFrom); ok {
		return rf.ReadFrom(src)
	}
	return io.Copy(w.ResponseWriter, src)
}

func (s *Server) createUser(w http.ResponseWriter, r *http.Request) {
	if !s.adminOK(r) {
		writeErr(w, domain.ErrUnauthorized)
		return
	}
	var body struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil || strings.TrimSpace(body.Name) == "" {
		writeErr(w, domain.ErrInvalid)
		return
	}
	raw, hash := s.newToken()
	id := s.newUserID()
	if err := s.Host.Meta.CreateUser(r.Context(), id, body.Name, hash); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"id": string(id), "token": raw, "name": body.Name})
}

func (s *Server) createTeam(w http.ResponseWriter, r *http.Request) {
	if !s.adminOK(r) {
		writeErr(w, domain.ErrUnauthorized)
		return
	}
	var body struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil || strings.TrimSpace(body.Name) == "" {
		writeErr(w, domain.ErrInvalid)
		return
	}
	id := s.newTeamID()
	if err := s.Host.Meta.CreateTeam(r.Context(), id, body.Name); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"id": string(id), "name": body.Name})
}

func (s *Server) addMember(w http.ResponseWriter, r *http.Request) {
	if !s.adminOK(r) {
		writeErr(w, domain.ErrUnauthorized)
		return
	}
	var body struct {
		UserID string `json:"user_id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil || body.UserID == "" {
		writeErr(w, domain.ErrInvalid)
		return
	}
	team := domain.TeamID(r.PathValue("id"))
	if _, err := s.Host.Meta.User(r.Context(), domain.UserID(body.UserID)); err != nil {
		writeErr(w, err)
		return
	}
	if err := s.Host.Meta.AddMember(r.Context(), team, domain.UserID(body.UserID)); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) publish(w http.ResponseWriter, r *http.Request) {
	actor, err := s.principal(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	var vis domain.Visibility
	if v := headerOr(r, "Visibility", "X-Visibility", ""); v != "" {
		vis, err = domain.ParseVisibility(v)
		if err != nil {
			writeErr(w, err)
			return
		}
	}
	var data *bool
	if v := headerOr(r, "Site-Data", "X-Site-Data", ""); v != "" {
		on, err := parseDataSwitch(v)
		if err != nil {
			writeErr(w, err)
			return
		}
		data = &on
	}
	files, err := readTarFiles(w, r)
	if err != nil {
		writeErr(w, err)
		return
	}
	var name *string
	if values, ok := r.Header[http.CanonicalHeaderKey("Site-Name")]; ok {
		if len(values) != 1 {
			writeErr(w, domain.ErrInvalid)
			return
		}
		decoded, err := url.QueryUnescape(values[0])
		if err != nil {
			writeErr(w, domain.ErrInvalid)
			return
		}
		name = &decoded
	}
	var thumbs domain.Thumbnails
	if v := headerOr(r, "Thumbnails", "X-Thumbnails", ""); v != "" {
		if thumbs, err = domain.ParseThumbnailsHeader(v); err != nil {
			writeErr(w, err)
			return
		}
	}
	out, err := s.Host.Publish(r.Context(), actor, sites.PublishIn{
		Name:       name,
		Site:       domain.SiteID(headerOr(r, "Site-Id", "X-Site-Id", "")),
		Visibility: vis,
		Team:       domain.TeamID(headerOr(r, "Team-Id", "X-Team-Id", "")),
		Files:      files,
		Project:    domain.NodeID(headerOr(r, "Project-Id", "X-Project-Id", "")),
		Folder:     domain.NodeID(headerOr(r, "Folder-Id", "X-Folder-Id", "")),
		Thumbnails: thumbs,
		Data:       data,
	})
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{
		"id":      string(out.Site),
		"version": string(out.Version),
		"url":     s.BaseURL + "/s/" + string(out.Site) + "/",
	})
}

type siteResult struct {
	ID         domain.SiteID     `json:"id"`
	Name       string            `json:"name"`
	Owner      domain.UserID     `json:"owner_id"`
	Team       domain.TeamID     `json:"team_id,omitempty"`
	Visibility domain.Visibility `json:"visibility"`
	Version    domain.VersionID  `json:"version"`
	URL        string            `json:"url"`
	// ThumbnailURL is set when the thumbnail endpoint would serve one now.
	ThumbnailURL string `json:"thumbnail_url,omitempty"`
}

func (s *Server) listSites(w http.ResponseWriter, r *http.Request) {
	actor, err := s.principal(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	if actor.User == "" {
		writeErr(w, domain.ErrUnauthorized)
		return
	}
	q := r.URL.Query()
	scope := q.Get("scope")
	if scope != "" && scope != "owned" && scope != "team" && scope != "all" {
		writeErr(w, domain.ErrInvalid)
		return
	}
	visibility := domain.Visibility(q.Get("visibility"))
	if visibility != "" {
		if _, err := domain.ParseVisibility(string(visibility)); err != nil {
			writeErr(w, err)
			return
		}
	}
	all, err := s.Host.Sites(r.Context(), actor)
	if err != nil {
		writeErr(w, err)
		return
	}
	out := []siteResult{}
	needle := q.Get("name")
	for _, l := range all {
		site := l.Site
		// The visibility filter matches the site's own visibility, the value
		// each row shows; access was decided by Sites.
		if (scope == "owned" && !l.Owned) || (scope == "team" && !l.InTeam) || (visibility != "" && site.Visibility != visibility) || !containsFold(site.Name, needle) {
			continue
		}
		res := siteResult{site.ID, site.Name, site.Owner, site.Team, site.Visibility, site.Current, s.BaseURL + "/s/" + string(site.ID) + "/", ""}
		if l.Thumbnail {
			res.ThumbnailURL = s.thumbnailURL(site.ID)
		}
		out = append(out, res)
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}

func containsFold(name, query string) bool {
	n, q := []rune(name), []rune(query)
	if len(q) == 0 {
		return true
	}
	for i := 0; i+len(q) <= len(n); i++ {
		if strings.EqualFold(string(n[i:i+len(q)]), query) {
			return true
		}
	}
	return false
}

// patchSite turns data on or off, then moves, sets visibility, and renames
// the site, in that order, for each field set. A name-only body behaves as it
// did before folders existed. Unknown fields are ignored, as they always were
// here.
func (s *Server) patchSite(w http.ResponseWriter, r *http.Request) {
	actor, err := s.principal(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	var body struct {
		nodePatch
		Data *string `json:"data"`
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	if err := dec.Decode(&body); err != nil || (body.Data == nil && body.Name == nil && body.Parent == nil && !body.setsVisibility() && body.Thumbnails == nil) || body.OwnerTeam != nil {
		writeErr(w, domain.ErrInvalid)
		return
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		writeErr(w, domain.ErrInvalid)
		return
	}
	id := domain.NodeID(r.PathValue("id"))
	if body.Data != nil {
		on, err := parseDataSwitch(*body.Data)
		if err == nil {
			err = s.Host.SetData(r.Context(), actor, domain.SiteID(id), on)
		}
		if err != nil {
			writeErr(w, err)
			return
		}
	}
	s.patchNode(w, r, actor, id, domain.KindArtifact, body.nodePatch)
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	p := r.PathValue("path")
	// An explicit bearer stays on /s/, as the README states. Every other request
	// is routed as an anonymous viewer would be, so a browser that cached Basic
	// credentials under /s/, live or revoked, still reaches its content host, and
	// no page of a public or granted site runs on the admin hostname. The route is
	// decided before the credential is checked, so a stale token cannot turn a
	// public page or a grant form into a prompt for an account token.
	if s.ContentDomain != "" && !hasBearer(r) {
		id := domain.SiteID(r.PathValue("id"))
		moved, err := s.onContentHost(r, id)
		if err != nil {
			writeErr(w, err)
			return
		}
		if moved {
			// A grant can end and a site can turn private, and /s/ must then
			// respond as before, so the redirect must not be cached. The path
			// follows a fixed host, so no path can send the viewer to another
			// host.
			target := s.contentURL(id) + (&url.URL{Path: p}).EscapedPath()
			if r.URL.RawQuery != "" {
				target += "?" + r.URL.RawQuery
			}
			w.Header().Set("Cache-Control", "no-store")
			http.Redirect(w, r, target, http.StatusFound)
			return
		}
	}
	actor, err := s.optionalPrincipal(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	body, ctype, err := s.Host.Open(r.Context(), actor, domain.SiteID(r.PathValue("id")), p)
	if err != nil {
		writeErr(w, err)
		return
	}
	defer body.Close()
	if ctype != "" {
		w.Header().Set("Content-Type", ctype)
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox allow-scripts allow-forms allow-popups allow-modals")
	if _, kind := credential(r); kind != credNone {
		// A cached Basic credential outlives the token it was made from, and a
		// token can be rotated or a team membership removed while the tab stays
		// open, so a body served to an identified reader must not sit in that
		// browser's cache and be shown again without a fresh access check.
		w.Header().Set("Cache-Control", "no-store")
		// Nor may another site pull such a body into its own origin as a
		// subresource, which is what an identified reader's files are not for. An
		// anonymous public read keeps its embeddability.
		w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
	}
	_, _ = io.Copy(w, body)
}

// onContentHost reports whether anonymous browsers read the site on its content
// host: an effectively public site, or a restricted one with an active grant.
// Pages then never run on the /admin hostname.
func (s *Server) onContentHost(r *http.Request, id domain.SiteID) (bool, error) {
	chain, err := s.Host.Meta.Chain(r.Context(), domain.NodeID(id))
	if err != nil {
		return false, err
	}
	if chain[0].Kind != domain.KindArtifact {
		return false, domain.ErrNotFound
	}
	if domain.EffectivePublic(chain) {
		return true, nil
	}
	return s.Host.Meta.HasActiveGrant(r.Context(), id, time.Now())
}

// adminOK reports the admin token. It takes a bearer token, or the password
// field of Basic on a read, so a 401 that carries a Basic challenge is always
// answerable. csrfProtect reaches it only on POST routes, where credential
// refuses Basic, so Basic never takes the CSRF shortcut.
func (s *Server) adminOK(r *http.Request) bool {
	if s.Admin == "" {
		return false
	}
	got, kind := credential(r)
	if kind == credNone {
		return false
	}
	if len(got) != len(s.Admin) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(s.Admin)) == 1
}

func (s *Server) principal(r *http.Request) (domain.Principal, error) {
	p, err := s.optionalPrincipal(r)
	if err != nil {
		return domain.Principal{}, err
	}
	if p == nil {
		return domain.Principal{}, domain.ErrUnauthorized
	}
	return *p, nil
}

func (s *Server) optionalPrincipal(r *http.Request) (*domain.Principal, error) {
	raw, kind := credential(r)
	if kind == credNone {
		return nil, nil
	}
	p, err := s.principalByToken(r.Context(), raw)
	if err != nil {
		// A browser resends a cached Basic credential on its own, long after the
		// token behind it was rotated. On a read that must not cost it access an
		// anonymous viewer would have, so a Basic token that resolves to nobody is
		// read as anonymous. A bearer token is a deliberate act, so its failure
		// stands as a failure.
		if kind == credBasic && errors.Is(err, domain.ErrUnauthorized) {
			return nil, nil
		}
		return nil, err
	}
	return p, nil
}

// principalByToken resolves an account token: the admin token first, then a user
// by token hash.
func (s *Server) principalByToken(ctx context.Context, raw string) (*domain.Principal, error) {
	if s.Admin != "" && len(raw) == len(s.Admin) && subtle.ConstantTimeCompare([]byte(raw), []byte(s.Admin)) == 1 {
		return &domain.Principal{Admin: true}, nil
	}
	sum := sha256.Sum256([]byte(raw))
	u, err := s.Host.Meta.UserByTokenHash(ctx, sum[:])
	if err != nil {
		return nil, err
	}
	teams, err := s.Host.Meta.TeamsForUser(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	return &domain.Principal{User: u.ID, Teams: teams}, nil
}

// credential is the request's account token and where it came from: the bearer
// token, or the password field of HTTP Basic when the method is a read. Basic is
// never a credential for a write, so the premise of csrfProtect stays true: no
// credential the harness resends automatically can change state. The username is
// not checked, since the token alone is the secret.
func credential(r *http.Request) (string, credKind) {
	if t, ok := bearer(r); ok {
		return t, credBearer
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return "", credNone
	}
	_, pass, ok := r.BasicAuth()
	if !ok || pass == "" {
		return "", credNone
	}
	return pass, credBasic
}

// credKind tells a bearer token, which a client sends on purpose, apart from
// Basic credentials a browser keeps resending by itself.
type credKind int

const (
	credNone credKind = iota
	credBearer
	credBasic
)

// hasBearer marks a request carrying a bearer token, the one credential that
// keeps a read on the admin host instead of the site's content host.
func hasBearer(r *http.Request) bool {
	_, ok := bearer(r)
	return ok
}

func bearer(r *http.Request) (string, bool) {
	h := r.Header.Get("Authorization")
	if !strings.HasPrefix(h, "Bearer ") {
		return "", false
	}
	t := strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
	if t == "" {
		return "", false
	}
	return t, true
}

func headerOr(r *http.Request, a, b, def string) string {
	if v := strings.TrimSpace(r.Header.Get(a)); v != "" {
		return v
	}
	if v := strings.TrimSpace(r.Header.Get(b)); v != "" {
		return v
	}
	return def
}

func readTarFiles(w http.ResponseWriter, r *http.Request) ([]domain.File, error) {
	tr := tar.NewReader(http.MaxBytesReader(w, r.Body, maxBody))
	var files []domain.File
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, tarReadErr(err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		if hdr.Size > maxBody {
			return nil, errBodyTooLarge
		}
		if macOSMetadata(hdr.Name) {
			continue
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			return nil, tarReadErr(err)
		}
		files = append(files, domain.File{Path: hdr.Name, Body: body})
	}
	return files, nil
}

// macOSMetadata reports whether a tar entry is one macOS adds beside the
// user's files: an AppleDouble "._name" copy of a file's extended attributes,
// or a Finder .DS_Store.
func macOSMetadata(name string) bool {
	base := path.Base(strings.ReplaceAll(name, "\\", "/"))
	return strings.HasPrefix(base, "._") || base == ".DS_Store"
}

func tarReadErr(err error) error {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return errBodyTooLarge
	}
	return domain.ErrInvalid
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, err error) {
	if writeQuotaErr(w, err) {
		return
	}
	code := http.StatusInternalServerError
	switch {
	case errors.Is(err, domain.ErrUnauthorized):
		code = http.StatusUnauthorized
	case errors.Is(err, domain.ErrForbidden):
		code = http.StatusForbidden
	case errors.Is(err, domain.ErrNotFound):
		code = http.StatusNotFound
	case errors.Is(err, domain.ErrInvalid):
		code = http.StatusBadRequest
	case errors.Is(err, domain.ErrConflict):
		code = http.StatusConflict
	case errors.Is(err, errBodyTooLarge):
		code = http.StatusRequestEntityTooLarge
	}
	http.Error(w, err.Error(), code)
}

func newToken() (string, []byte) {
	raw := sites.NewID() + sites.NewID()
	sum := sha256.Sum256([]byte(raw))
	return raw, sum[:]
}

func TokenHash(raw string) []byte {
	sum := sha256.Sum256([]byte(raw))
	return sum[:]
}

// thumbnailURL is where a bearer reads site's thumbnail (I.thumb).
func (s *Server) thumbnailURL(site domain.SiteID) string {
	return s.BaseURL + "/v1/sites/" + string(site) + "/thumbnail"
}
