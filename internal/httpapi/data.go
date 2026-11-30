package httpapi

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/noomz/artifact-host/internal/domain"
	"github.com/noomz/artifact-host/internal/sites"
)

// Site data routes (docs/site-data/SPEC.md I.data). serveData is the doc
// API and checks nothing about the caller. contentData puts the content
// host's CSRF check, access check, and rate limit in front of it; the owner
// API mounts the same core behind a bearer check.

const dataPrefix = "/" + sites.ReservedDir + "/data/"

// errUnsupportedType is a write whose body is not declared JSON (415).
var errUnsupportedType = errors.New("unsupported content type")

// errNoPrecondition is a write with neither If-Match nor If-None-Match: *
// (428), so a client cannot overwrite a doc it never read.
var errNoPrecondition = errors.New("precondition required")

// contentData serves /__ah/data/ on a content host (V1-V3, V8, V10).
func (s *Server) contentData(w http.ResponseWriter, r *http.Request) {
	label, _ := contentLabel(r.Host, s.ContentDomain)
	if !s.dataCSRFOK(r, domain.SiteID(label)) {
		writeDataJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
		return
	}
	site, viewer, err := s.dataViewer(r)
	if err != nil {
		writeDataErr(w, err)
		return
	}
	if wait, ok := s.dataGate.allow(string(site), viewer, isDataWrite(r)); !ok {
		writeRateLimited(w, wait)
		return
	}
	s.serveData(w, r, site, strings.TrimPrefix(r.URL.Path, dataPrefix))
}

// dataCSRFOK is V3: the custom header forces a CORS preflight, which fails
// because ah sends no CORS headers, and a write must come from the site's
// own content origin, not a sibling site under the same registrable domain.
// It reads no database, so it answers alike for every site.
func (s *Server) dataCSRFOK(r *http.Request, site domain.SiteID) bool {
	if r.Header.Get("X-AH-Data") != "1" {
		return false
	}
	if !isDataWrite(r) {
		return true
	}
	return r.Header.Get("Origin") == strings.TrimSuffix(s.contentURL(site), "/")
}

func isDataWrite(r *http.Request) bool {
	return r.Method != http.MethodGet && r.Method != http.MethodHead
}

// dataViewer is the site named by the content host and the rate-limit key
// of a grant session that may use its data now (V1, V2). Every refusal is
// ErrNotFound. A bearer token opens nothing here: on the content host only a
// grant session reaches data.
func (s *Server) dataViewer(r *http.Request) (domain.SiteID, string, error) {
	site, err := s.hostSite(r)
	if err != nil {
		return "", "", err
	}
	chain, err := s.Host.Meta.Chain(r.Context(), domain.NodeID(site.ID))
	if err != nil {
		return "", "", err
	}
	if !dataOpen(site, chain) {
		return "", "", domain.ErrNotFound
	}
	// The same grant gate as the page (serveContent), so data access can
	// never be wider than page access.
	if err := s.requireActiveGrant(r, site); err != nil {
		return "", "", err
	}
	session, err := s.grantSessionHash(r, site.ID)
	if err != nil {
		return "", "", err
	}
	grant := domain.NoGrant
	if session != nil {
		grant = domain.WithGrant
	}
	if !domain.Access(nil, chain, grant) {
		return "", "", domain.ErrNotFound
	}
	return site.ID, hex.EncodeToString(session), nil
}

// dataOpen is V1: the site is live with a version, its data is on, and it
// is not effectively public.
func dataOpen(site domain.Site, chain []domain.Node) bool {
	n := chain[0]
	return n.Kind == domain.KindArtifact && n.State == domain.StateLive && site.Current != "" && site.Data && !domain.EffectivePublic(chain)
}

// serveData runs one doc API request on site's data. rest is the path after
// the data prefix: "{collection}" or "{collection}/{id}".
func (s *Server) serveData(w http.ResponseWriter, r *http.Request, site domain.SiteID, rest string) {
	name, id, isDoc := strings.Cut(rest, "/")
	if name == "" {
		writeDataErr(w, domain.ErrNotFound)
		return
	}
	c, err := domain.ParseCollection(name)
	if err != nil {
		writeDataErr(w, err)
		return
	}
	if !isDoc {
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			s.dataList(w, r, site, c)
		case http.MethodPost:
			s.dataCreate(w, r, site, c)
		default:
			writeMethodNotAllowed(w, "GET, HEAD, POST")
		}
		return
	}
	doc, err := domain.ParseDocID(id)
	if err != nil {
		writeDataErr(w, err)
		return
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		s.dataGet(w, r, site, c, doc)
	case http.MethodPut:
		s.dataPut(w, r, site, c, doc)
	case http.MethodDelete:
		s.dataDelete(w, r, site, c, doc)
	default:
		writeMethodNotAllowed(w, "GET, HEAD, PUT, DELETE")
	}
}

type docInfoJSON struct {
	ID        string    `json:"id"`
	Rev       string    `json:"rev"`
	Bytes     int64     `json:"bytes"`
	UpdatedAt time.Time `json:"updated_at"`
}

type changeJSON struct {
	ID      string     `json:"id"`
	Rev     string     `json:"rev"`
	Deleted bool       `json:"deleted"`
	Seq     domain.Seq `json:"seq"`
}

type writtenJSON struct {
	ID  string     `json:"id"`
	Rev string     `json:"rev"`
	Seq domain.Seq `json:"seq"`
}

// dataList answers a list page, or with ?since= a feed page.
func (s *Server) dataList(w http.ResponseWriter, r *http.Request, site domain.SiteID, c domain.Collection) {
	q := r.URL.Query()
	if q.Has("since") {
		since, err := domain.ParseSeq(q.Get("since"))
		if err != nil {
			writeDataErr(w, err)
			return
		}
		page, err := s.Host.DocFeed(r.Context(), site, c, since)
		if err != nil {
			writeDataErr(w, err)
			return
		}
		out := struct {
			Changes []changeJSON `json:"changes"`
			Seq     domain.Seq   `json:"seq"`
		}{Changes: make([]changeJSON, 0, len(page.Changes)), Seq: page.Seq}
		for _, ch := range page.Changes {
			out.Changes = append(out.Changes, changeJSON{ch.ID.String(), ch.Rev.String(), ch.Deleted, ch.Seq})
		}
		writeDataJSON(w, http.StatusOK, out)
		return
	}
	var after domain.DocID
	if cur := q.Get("cursor"); cur != "" {
		var err error
		if after, err = domain.ParseDocID(cur); err != nil {
			writeDataErr(w, err)
			return
		}
	}
	page, err := s.Host.ListDocs(r.Context(), site, c, after)
	if err != nil {
		writeDataErr(w, err)
		return
	}
	out := struct {
		Items      []docInfoJSON `json:"items"`
		NextCursor string        `json:"next_cursor,omitempty"`
	}{Items: make([]docInfoJSON, 0, len(page.Items)), NextCursor: page.Next.String()}
	for _, d := range page.Items {
		out.Items = append(out.Items, docInfoJSON{d.ID.String(), d.Rev.String(), d.Bytes, d.UpdatedAt.UTC()})
	}
	writeDataJSON(w, http.StatusOK, out)
}

func (s *Server) dataGet(w http.ResponseWriter, r *http.Request, site domain.SiteID, c domain.Collection, id domain.DocID) {
	doc, err := s.Host.Doc(r.Context(), site, c, id)
	if err != nil {
		writeDataErr(w, err)
		return
	}
	setDataHeaders(w)
	w.Header().Set("ETag", etag(doc.Rev))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(doc.Body.Bytes())
}

// dataPut creates with If-None-Match: * or replaces with If-Match: "rev".
func (s *Server) dataPut(w http.ResponseWriter, r *http.Request, site domain.SiteID, c domain.Collection, id domain.DocID) {
	match, none := r.Header.Get("If-Match"), r.Header.Get("If-None-Match")
	var expect domain.Expect
	switch {
	case match != "" && none != "":
		writeDataErr(w, domain.ErrInvalid)
		return
	case none == "*":
		expect = domain.ExpectAbsent()
	case none != "":
		writeDataErr(w, domain.ErrInvalid)
		return
	case match != "":
		rev, err := parseETag(match)
		if err != nil {
			writeDataErr(w, err)
			return
		}
		expect = domain.ExpectRev(rev)
	default:
		writeDataErr(w, errNoPrecondition)
		return
	}
	body, err := readDocBody(w, r)
	if err != nil {
		writeDataErr(w, err)
		return
	}
	out, err := s.Host.PutDoc(r.Context(), site, c, id, expect, body)
	if err != nil {
		writeDataErr(w, err)
		return
	}
	code := http.StatusOK
	if out.Created {
		code = http.StatusCreated
	}
	writeWritten(w, code, out)
}

func (s *Server) dataCreate(w http.ResponseWriter, r *http.Request, site domain.SiteID, c domain.Collection) {
	body, err := readDocBody(w, r)
	if err != nil {
		writeDataErr(w, err)
		return
	}
	out, err := s.Host.CreateDoc(r.Context(), site, c, body)
	if err != nil {
		writeDataErr(w, err)
		return
	}
	writeWritten(w, http.StatusCreated, out)
}

func (s *Server) dataDelete(w http.ResponseWriter, r *http.Request, site domain.SiteID, c domain.Collection, id domain.DocID) {
	match := r.Header.Get("If-Match")
	if match == "" {
		writeDataErr(w, errNoPrecondition)
		return
	}
	rev, err := parseETag(match)
	if err != nil {
		writeDataErr(w, err)
		return
	}
	out, err := s.Host.DeleteDoc(r.Context(), site, c, id, rev)
	if err != nil {
		writeDataErr(w, err)
		return
	}
	writeWritten(w, http.StatusOK, out)
}

// readDocBody reads a JSON body of at most MaxDocBytes. The cap stops the
// read, so a larger body is refused before it is parsed or held whole.
func readDocBody(w http.ResponseWriter, r *http.Request) (domain.DocBody, error) {
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		return domain.DocBody{}, errUnsupportedType
	}
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, domain.MaxDocBytes))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return domain.DocBody{}, domain.ErrTooLarge
	}
	if err != nil {
		return domain.DocBody{}, domain.ErrInvalid
	}
	return domain.ParseDocBody(b)
}

func etag(rev domain.Rev) string { return `"` + rev.String() + `"` }

// parseETag reads a strong entity tag, the only kind etag writes.
func parseETag(s string) (domain.Rev, error) {
	if len(s) < 2 || s[0] != '"' || s[len(s)-1] != '"' {
		return domain.Rev{}, domain.ErrInvalid
	}
	return domain.ParseRev(s[1 : len(s)-1])
}

func writeWritten(w http.ResponseWriter, code int, out domain.Written) {
	writeDataJSON(w, code, writtenJSON{out.ID.String(), out.Rev.String(), out.Seq})
}

// writeDataJSON sets V10's headers on every data response. The content
// router sets them too; the owner API relies on this.
func writeDataJSON(w http.ResponseWriter, code int, v any) {
	setDataHeaders(w)
	writeJSON(w, code, v)
}

func setDataHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Cache-Control", "private, no-store")
	h.Set("X-Content-Type-Options", "nosniff")
}

// writeDataErr answers a refused data request. Every 404 has one body, so
// no access, data off, a public site, and no doc look the same (V1).
func writeDataErr(w http.ResponseWriter, err error) {
	setDataHeaders(w)
	var conflict *domain.ConflictError
	switch {
	case errors.As(err, &conflict):
		cur := conflict.Current
		writeDataJSON(w, http.StatusConflict, map[string]any{"error": "conflict", "current": map[string]any{
			"id": cur.ID.String(), "rev": cur.Rev.String(), "body": json.RawMessage(cur.Body.Bytes()),
		}})
	case writeQuotaErr(w, err):
	case errors.Is(err, domain.ErrNotFound):
		writeDataJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
	case errors.Is(err, domain.ErrTooLarge):
		writeDataJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "too_large"})
	case errors.Is(err, domain.ErrDataLimit):
		writeDataJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "data_limit"})
	case errors.Is(err, domain.ErrResync):
		writeDataJSON(w, http.StatusGone, map[string]string{"error": "resync"})
	case errors.Is(err, errUnsupportedType):
		writeDataJSON(w, http.StatusUnsupportedMediaType, map[string]string{"error": "unsupported_media_type"})
	case errors.Is(err, errNoPrecondition):
		writeDataJSON(w, http.StatusPreconditionRequired, map[string]string{"error": "precondition_required"})
	case errors.Is(err, domain.ErrInvalid):
		writeDataJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid"})
	case errors.Is(err, domain.ErrUnauthorized):
		writeDataJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
	case errors.Is(err, domain.ErrForbidden):
		writeDataJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
	default:
		writeDataJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal"})
	}
}

func writeMethodNotAllowed(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	writeDataJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method_not_allowed"})
}

func writeRateLimited(w http.ResponseWriter, wait time.Duration) {
	secs := int((wait + time.Second - 1) / time.Second)
	w.Header().Set("Retry-After", strconv.Itoa(max(1, secs)))
	writeDataJSON(w, http.StatusTooManyRequests, map[string]string{"error": "rate_limited"})
}
