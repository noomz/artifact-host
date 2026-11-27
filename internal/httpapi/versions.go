package httpapi

import (
	"net/http"

	"github.com/noomz/artifact-host/internal/domain"
)

// backfillSizes runs one inventory backfill pass (V15) and reports how many
// versions are done. The reconciler runs the same pass every 10 minutes.
func (s *Server) backfillSizes(w http.ResponseWriter, r *http.Request) {
	if !s.adminOK(r) {
		writeErr(w, domain.ErrUnauthorized)
		return
	}
	status, err := s.Host.Backfill(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, status)
}
