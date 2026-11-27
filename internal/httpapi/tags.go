package httpapi

import (
	"context"
	"net/http"

	"github.com/noomz/artifact-host/internal/domain"
)

// pathTags maps each file path in an artifact's current version to its tags.
type pathTags = map[string][]domain.Tag

func (s *Server) putNodeTag(w http.ResponseWriter, r *http.Request) {
	s.tagOp(w, r, func(ctx context.Context, actor domain.Principal) ([]domain.Tag, error) {
		return s.Host.TagNode(ctx, actor, domain.NodeID(r.PathValue("id")), r.PathValue("tag"))
	})
}

func (s *Server) deleteNodeTag(w http.ResponseWriter, r *http.Request) {
	s.tagOp(w, r, func(ctx context.Context, actor domain.Principal) ([]domain.Tag, error) {
		return s.Host.UntagNode(ctx, actor, domain.NodeID(r.PathValue("id")), r.PathValue("tag"))
	})
}

func (s *Server) putFileTag(w http.ResponseWriter, r *http.Request) {
	s.tagOp(w, r, func(ctx context.Context, actor domain.Principal) ([]domain.Tag, error) {
		return s.Host.TagFile(ctx, actor, domain.SiteID(r.PathValue("id")), r.URL.Query().Get("path"), r.PathValue("tag"))
	})
}

func (s *Server) deleteFileTag(w http.ResponseWriter, r *http.Request) {
	s.tagOp(w, r, func(ctx context.Context, actor domain.Principal) ([]domain.Tag, error) {
		return s.Host.UntagFile(ctx, actor, domain.SiteID(r.PathValue("id")), r.URL.Query().Get("path"), r.PathValue("tag"))
	})
}

// tagOp runs a tag change as the caller and answers with the target's tags.
func (s *Server) tagOp(w http.ResponseWriter, r *http.Request, op func(context.Context, domain.Principal) ([]domain.Tag, error)) {
	actor, err := s.principal(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	tags, err := op(r.Context(), actor)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string][]domain.Tag{"tags": tags})
}

// tagTrees fills in the tags of trees built from nodes: each node's own, and
// on artifacts the tags of files in the current version. nodes must already
// be narrowed to what the caller may find, which also means read (V10).
func (s *Server) tagTrees(ctx context.Context, nodes []domain.Node, roots []*nodeResult) error {
	ids := make([]domain.NodeID, len(nodes))
	for i, n := range nodes {
		ids[i] = n.ID
	}
	own, files, err := s.Host.Meta.Tags(ctx, ids)
	if err != nil {
		return err
	}
	var fill func([]*nodeResult)
	fill = func(rs []*nodeResult) {
		for _, r := range rs {
			if tags := own[r.ID]; tags != nil {
				r.Tags = tags
			}
			if r.Kind == domain.KindArtifact {
				r.FileTags = files[domain.SiteID(r.ID)]
			}
			if r.Children != nil {
				fill(*r.Children)
			}
		}
	}
	fill(roots)
	return nil
}
