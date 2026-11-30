package httpapi

import (
	"io"
	"net/http"

	"github.com/noomz/artifact-host/internal/domain"
)

// siteThumbnail serves a site's thumbnail to a bearer that may read the
// site now (V21).
func (s *Server) siteThumbnail(w http.ResponseWriter, r *http.Request) {
	thumbHeaders(w)
	actor, err := s.principal(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	body, err := s.Host.Thumbnail(r.Context(), &actor, domain.SiteID(r.PathValue("id")))
	writeThumb(w, body, err)
}

// adminThumbnail serves a site's thumbnail to the admin session, for the
// site list in /admin.
func (s *Server) adminThumbnail(w http.ResponseWriter, r *http.Request) {
	thumbHeaders(w)
	if !s.sessionOK(r) && !s.adminOK(r) {
		writeErr(w, domain.ErrUnauthorized)
		return
	}
	body, err := s.Host.Thumbnail(r.Context(), &domain.Principal{Admin: true}, domain.SiteID(r.PathValue("id")))
	writeThumb(w, body, err)
}

// thumbHeaders go on every thumbnail answer, refusals included, so no cache
// keeps one after access or the setting changes. The URL holds no token.
func thumbHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Cache-Control", "private, no-store")
	h.Set("X-Content-Type-Options", "nosniff")
}

func writeThumb(w http.ResponseWriter, body io.ReadCloser, err error) {
	if err != nil {
		writeErr(w, err)
		return
	}
	defer body.Close()
	w.Header().Set("Content-Type", "image/png")
	_, _ = io.Copy(w, body)
}
