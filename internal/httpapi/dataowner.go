package httpapi

import (
	"encoding/json"
	"net/http"

	"github.com/noomz/artifact-host/internal/domain"
)

// The owner API for site data (docs/site-data/SPEC.md I.dataowner), by
// bearer token. Status, export, and clear need the right to change the site
// (its project's owner, or admin) and answer whatever the data switch and
// visibility say, so an owner can always get data out or remove it; like
// the other owner routes they are not rate limited. The doc routes are the
// content host's doc API under V1, opened by read access and limited per
// bearer by the data gate (V8).

// parseDataSwitch reads the data field of PATCH and the Site-Data header.
func parseDataSwitch(v string) (bool, error) {
	switch v {
	case "on":
		return true, nil
	case "off":
		return false, nil
	}
	return false, domain.ErrInvalid
}

// ownerDocs serves /v1/sites/{id}/data/{c}[/{id}].
func (s *Server) ownerDocs(w http.ResponseWriter, r *http.Request) {
	site, viewer, err := s.bearerDataViewer(r)
	if err != nil {
		writeDataErr(w, err)
		return
	}
	if wait, ok := s.dataGate.allow(string(site), viewer, isDataWrite(r)); !ok {
		writeRateLimited(w, wait)
		return
	}
	s.serveData(w, r, site, r.PathValue("path"))
}

// bearerDataViewer is the site of a doc route and the rate-limit key of the
// bearer, when V1 holds and the bearer may read the site now (V2). Every
// refusal up to there is the one 404; a reader who may not write the site
// gets 403 on a write, having already seen the data exists.
func (s *Server) bearerDataViewer(r *http.Request) (domain.SiteID, string, error) {
	actor, err := s.principal(r)
	if err != nil {
		return "", "", err
	}
	site, err := s.Host.Meta.Site(r.Context(), domain.SiteID(r.PathValue("id")))
	if err != nil {
		return "", "", err
	}
	chain, err := s.Host.Meta.Chain(r.Context(), domain.NodeID(site.ID))
	if err != nil {
		return "", "", err
	}
	if !dataOpen(site, chain) || !domain.Access(&actor, chain, domain.NoGrant) {
		return "", "", domain.ErrNotFound
	}
	if isDataWrite(r) && !domain.CanWrite(actor, chain) {
		return "", "", domain.ErrForbidden
	}
	return site.ID, bearerViewer(actor), nil
}

// bearerViewer keys a bearer's rate buckets by user. A grant session's key
// is hex, so neither prefix can match one.
func bearerViewer(p domain.Principal) string {
	if p.Admin {
		return "admin"
	}
	return "user:" + string(p.User)
}

type collectionJSON struct {
	Name  string `json:"name"`
	Docs  int64  `json:"docs"`
	Bytes int64  `json:"bytes"`
}

type dataStatusJSON struct {
	Data        string           `json:"data"`
	Bytes       int64            `json:"bytes"`
	Docs        int64            `json:"docs"`
	Collections []collectionJSON `json:"collections"`
}

// ownerDataStatus answers GET /v1/sites/{id}/data.
func (s *Server) ownerDataStatus(w http.ResponseWriter, r *http.Request) {
	actor, err := s.principal(r)
	if err != nil {
		writeDataErr(w, err)
		return
	}
	s.writeDataStatus(w, r, actor)
}

func (s *Server) writeDataStatus(w http.ResponseWriter, r *http.Request, actor domain.Principal) {
	st, err := s.Host.DataStatus(r.Context(), actor, domain.SiteID(r.PathValue("id")))
	if err != nil {
		writeDataErr(w, err)
		return
	}
	out := dataStatusJSON{Data: "off", Bytes: st.Bytes, Docs: st.Docs, Collections: make([]collectionJSON, 0, len(st.Collections))}
	if st.On {
		out.Data = "on"
	}
	for _, c := range st.Collections {
		out.Collections = append(out.Collections, collectionJSON{c.Name.String(), c.Docs, c.Bytes})
	}
	writeDataJSON(w, http.StatusOK, out)
}

// ownerDataClear answers DELETE /v1/sites/{id}/data[?collection=c] with the
// status after the clear.
func (s *Server) ownerDataClear(w http.ResponseWriter, r *http.Request) {
	actor, err := s.principal(r)
	if err != nil {
		writeDataErr(w, err)
		return
	}
	c, err := collectionParam(r)
	if err == nil {
		err = s.Host.ClearData(r.Context(), actor, domain.SiteID(r.PathValue("id")), c)
	}
	if err != nil {
		writeDataErr(w, err)
		return
	}
	s.writeDataStatus(w, r, actor)
}

type exportLineJSON struct {
	Collection string          `json:"collection"`
	ID         string          `json:"id"`
	Rev        string          `json:"rev"`
	Body       json.RawMessage `json:"body"`
}

// ownerDataExport streams GET /v1/sites/{id}/data/export[?collection=c] as
// NDJSON, one live doc a line. A failure after the first line aborts the
// response, so a client sees a cut-off stream, never a short one that looks
// whole.
func (s *Server) ownerDataExport(w http.ResponseWriter, r *http.Request) {
	actor, err := s.principal(r)
	if err != nil {
		writeDataErr(w, err)
		return
	}
	c, err := collectionParam(r)
	if err != nil {
		writeDataErr(w, err)
		return
	}
	enc := json.NewEncoder(w)
	started := false
	err = s.Host.ExportDocs(r.Context(), actor, domain.SiteID(r.PathValue("id")), c, func(c domain.Collection, d domain.Doc) error {
		if !started {
			started = true
			setDataHeaders(w)
			w.Header().Set("Content-Type", "application/x-ndjson")
			w.WriteHeader(http.StatusOK)
		}
		return enc.Encode(exportLineJSON{c.String(), d.ID.String(), d.Rev.String(), d.Body.Bytes()})
	})
	switch {
	case err != nil && started:
		panic(http.ErrAbortHandler)
	case err != nil:
		writeDataErr(w, err)
	case !started:
		setDataHeaders(w)
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.WriteHeader(http.StatusOK)
	}
}

// collectionParam is ?collection=, nil when absent.
func collectionParam(r *http.Request) (*domain.Collection, error) {
	q := r.URL.Query()
	if !q.Has("collection") {
		return nil, nil
	}
	c, err := domain.ParseCollection(q.Get("collection"))
	if err != nil {
		return nil, err
	}
	return &c, nil
}
