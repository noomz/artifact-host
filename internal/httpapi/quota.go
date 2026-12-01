package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/noomz/artifact-host/internal/domain"
)

// quotaResult is one owner's quota. Usage is null while unknown (V15) and
// limit is null when there is none.
type quotaResult struct {
	OwnerType string `json:"owner_type"`
	OwnerID   string `json:"owner_id"`
	Name      string `json:"name"`
	Usage     *int64 `json:"usage"`
	Limit     *int64 `json:"limit"`
	Enforced  bool   `json:"enforced"`
}

func toQuotaResult(q domain.Quota) quotaResult {
	kind, id := ownerParts(q.Owner)
	return quotaResult{kind, id, q.Name, q.Usage, q.Limit, q.Enforced}
}

func ownerParts(o domain.ProjectOwner) (kind, id string) {
	if o.User() != "" {
		return "user", string(o.User())
	}
	return "team", string(o.Team())
}

func parseOwner(kind, id string) (domain.ProjectOwner, error) {
	switch {
	case id == "":
		return domain.ProjectOwner{}, domain.ErrInvalid
	case kind == "user":
		return domain.UserOwner(domain.UserID(id)), nil
	case kind == "team":
		return domain.TeamOwner(domain.TeamID(id)), nil
	default:
		return domain.ProjectOwner{}, domain.ErrNotFound
	}
}

// writeQuotaErr answers a publish the quota refused with 413 and the
// owner's usage and limit, and reports whether err was one.
func writeQuotaErr(w http.ResponseWriter, err error) bool {
	var qe *domain.QuotaError
	if !errors.As(err, &qe) {
		return false
	}
	writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "quota_exceeded", "usage": qe.Usage, "limit": qe.Limit})
	return true
}

func (s *Server) getQuota(w http.ResponseWriter, r *http.Request) {
	actor, err := s.principal(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	qs, err := s.Host.Quotas(r.Context(), actor)
	if err != nil {
		writeErr(w, err)
		return
	}
	out := make([]quotaResult, 0, len(qs))
	for _, q := range qs {
		out = append(out, toQuotaResult(q))
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}

// putQuota sets an owner's limit from {"bytes": N}, where N is a number, a
// size such as "1GiB", or null to return the owner to the default.
func (s *Server) putQuota(w http.ResponseWriter, r *http.Request) {
	actor, err := s.principal(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	owner, err := parseOwner(r.PathValue("kind"), r.PathValue("id"))
	if err != nil {
		writeErr(w, err)
		return
	}
	var body struct {
		Bytes json.RawMessage `json:"bytes"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil || body.Bytes == nil {
		writeErr(w, domain.ErrInvalid)
		return
	}
	limit, err := parseLimitJSON(body.Bytes)
	if err != nil {
		writeErr(w, err)
		return
	}
	q, err := s.Host.SetQuota(r.Context(), actor, owner, limit)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toQuotaResult(q))
}

func parseLimitJSON(raw json.RawMessage) (*int64, error) {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, domain.ErrInvalid
	}
	text := string(raw)
	switch v := v.(type) {
	case nil:
		return nil, nil
	case string:
		text = v
	}
	n, err := domain.ParseByteSize(text)
	if err != nil {
		return nil, err
	}
	return &n, nil
}

type quotaView struct {
	Kind, ID, Name string
	Usage, Limit   string
	Over           bool
	Enforced       bool
	// Pct is usage as a percent of the limit, capped at 100; 0 without both.
	Pct int
}

func (s *Server) quotaViews(r *http.Request) ([]quotaView, error) {
	qs, err := s.Host.AllQuotas(r.Context())
	if err != nil {
		return nil, err
	}
	out := make([]quotaView, 0, len(qs))
	for _, q := range qs {
		kind, id := ownerParts(q.Owner)
		v := quotaView{Kind: kind, ID: id, Name: q.Name, Usage: "unknown", Limit: "none", Enforced: q.Enforced}
		if q.Usage != nil {
			v.Usage = formatBytes(*q.Usage)
		}
		if q.Limit != nil {
			v.Limit = formatBytes(*q.Limit)
		}
		v.Over = q.Usage != nil && q.Limit != nil && *q.Usage > *q.Limit
		if q.Usage != nil && q.Limit != nil && *q.Limit > 0 {
			v.Pct = int(min(100, *q.Usage*100 / *q.Limit))
		}
		out = append(out, v)
	}
	return out, nil
}

// adminSetQuota sets an owner's limit from the form's size, or with an empty
// size returns it to the default.
func (s *Server) adminSetQuota(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	if err := r.ParseForm(); err != nil {
		s.adminErr(w, r, "bad_form")
		return
	}
	owner, err := parseOwner(r.PathValue("kind"), r.PathValue("id"))
	if err != nil {
		s.adminErr(w, r, "bad_form")
		return
	}
	var limit *int64
	if size := strings.TrimSpace(r.FormValue("limit")); size != "" {
		n, err := domain.ParseByteSize(size)
		if err != nil {
			s.adminErr(w, r, "quota_size")
			return
		}
		limit = &n
	}
	if _, err := s.Host.SetQuota(r.Context(), domain.Principal{Admin: true}, owner, limit); err != nil {
		s.adminErr(w, r, "bad_form")
		return
	}
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

// formatBytes writes n in the largest binary unit that keeps it at least 1.
func formatBytes(n int64) string {
	units := []string{"B", "KiB", "MiB", "GiB", "TiB"}
	f, i := float64(n), 0
	for f >= 1024 && i < len(units)-1 {
		f /= 1024
		i++
	}
	if i == 0 {
		return fmt.Sprintf("%d B", n)
	}
	return fmt.Sprintf("%.1f %s", f, units[i])
}
