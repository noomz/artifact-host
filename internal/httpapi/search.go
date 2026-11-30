package httpapi

import (
	"net/http"
	"net/url"

	"github.com/noomz/artifact-host/internal/domain"
	"github.com/noomz/artifact-host/internal/sites"
)

type searchResult struct {
	Kind     domain.ItemKind `json:"kind"`
	ID       domain.NodeID   `json:"id"`
	Name     string          `json:"name"`
	Path     string          `json:"path"`
	FilePath string          `json:"file_path,omitempty"`
	URL      string          `json:"url,omitempty"`
	Tags     []domain.Tag    `json:"tags"`
}

type searchPage struct {
	Items      []searchResult `json:"items"`
	NextCursor string         `json:"next_cursor,omitempty"`
}

// search serves GET /v1/search (I.search). An artifact or file result
// carries its URL; a file's ID is its artifact's. Each caller passes the
// search gate first.
func (s *Server) search(w http.ResponseWriter, r *http.Request) {
	actor, err := s.principal(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	key := "user:" + string(actor.User)
	if actor.Admin {
		key = "admin"
	}
	release, ok := s.searches.acquire(key)
	if !ok {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "Too many searches. Try again shortly.", http.StatusTooManyRequests)
		return
	}
	defer release()
	q := r.URL.Query()
	items, next, err := s.Host.Search(r.Context(), actor, sites.SearchIn{
		Q: q.Get("q"), Tags: q["tag"], Kind: q.Get("kind"), In: domain.NodeID(q.Get("in")), Cursor: q.Get("cursor"),
	})
	if err != nil {
		writeErr(w, err)
		return
	}
	out := searchPage{Items: make([]searchResult, len(items)), NextCursor: next}
	for i, it := range items {
		res := searchResult{Kind: it.Kind, ID: it.ID, Name: it.Name, Path: it.Path, FilePath: it.FilePath, Tags: it.Tags}
		switch it.Kind {
		case domain.ItemArtifact:
			res.URL = s.BaseURL + "/s/" + string(it.ID) + "/"
		case domain.ItemFile:
			res.URL = s.BaseURL + "/s/" + string(it.ID) + "/" + (&url.URL{Path: it.FilePath}).EscapedPath()
		}
		out.Items[i] = res
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}
