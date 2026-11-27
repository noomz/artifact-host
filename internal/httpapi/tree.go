package httpapi

import (
	"encoding/json"
	"io"
	"net/http"

	"github.com/noomz/artifact-host/internal/domain"
	"github.com/noomz/artifact-host/internal/sites"
)

type nodeResult struct {
	ID         domain.NodeID     `json:"id"`
	Kind       domain.NodeKind   `json:"kind"`
	Name       string            `json:"name"`
	Parent     domain.NodeID     `json:"parent_id,omitempty"`
	Project    domain.NodeID     `json:"project_id"`
	OwnerUser  domain.UserID     `json:"owner_user_id,omitempty"`
	OwnerTeam  domain.TeamID     `json:"owner_team_id,omitempty"`
	Visibility domain.Visibility `json:"visibility"`
	Team       domain.TeamID     `json:"team_id,omitempty"`
	Thumbnails domain.Thumbnails `json:"thumbnails"`
	State      domain.NodeState  `json:"state"`
	URL        string            `json:"url,omitempty"`
	Tags       []domain.Tag      `json:"tags"`
	FileTags   pathTags          `json:"file_tags,omitempty"`
	Children   *[]*nodeResult    `json:"children,omitempty"`
}

// trees nests nodes under their parents. A node whose parent is not in nodes
// is a root.
func (s *Server) trees(nodes []domain.Node) []*nodeResult {
	byID := make(map[domain.NodeID]*nodeResult, len(nodes))
	for _, n := range nodes {
		r := &nodeResult{ID: n.ID, Kind: n.Kind, Name: n.Name, Parent: n.Parent, Project: n.Project, Visibility: n.Visibility, Team: n.Team, Thumbnails: n.Thumbnails, State: n.State, Tags: []domain.Tag{}}
		switch n.Kind {
		case domain.KindProject:
			r.OwnerUser, r.OwnerTeam = n.Owner.User(), n.Owner.Team()
		case domain.KindArtifact:
			r.URL = s.BaseURL + "/s/" + string(n.ID) + "/"
		}
		if n.Kind != domain.KindArtifact {
			r.Children = &[]*nodeResult{}
		}
		byID[n.ID] = r
	}
	roots := []*nodeResult{}
	for _, n := range nodes {
		if p, ok := byID[n.Parent]; ok {
			*p.Children = append(*p.Children, byID[n.ID])
			continue
		}
		roots = append(roots, byID[n.ID])
	}
	return roots
}

// nodePatch is the body of POST and PATCH on projects and folders, and of
// PATCH on sites. An omitted field leaves its value unchanged. OwnerTeam is
// for POST /v1/projects only: it makes a team project. TeamID is always the
// sharing team of team visibility, never an owner.
type nodePatch struct {
	Name       *string            `json:"name"`
	Parent     *domain.NodeID     `json:"parent_id"`
	OwnerTeam  *domain.TeamID     `json:"owner_team_id"`
	TeamID     *domain.TeamID     `json:"team_id"`
	Visibility *domain.Visibility `json:"visibility"`
	Thumbnails *domain.Thumbnails `json:"thumbnails"`
}

// sharing is the visibility and team a POST sets; omitted means inherit.
func (p nodePatch) sharing() sites.Sharing {
	var sh sites.Sharing
	if p.Visibility != nil {
		sh.Visibility = *p.Visibility
	}
	if p.TeamID != nil {
		sh.Team = *p.TeamID
	}
	return sh
}

// setsVisibility reports whether the body changes visibility or team.
func (p nodePatch) setsVisibility() bool {
	return p.Visibility != nil || p.TeamID != nil
}

func decodeNodePatch(r *http.Request) (nodePatch, error) {
	var p nodePatch
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return nodePatch{}, domain.ErrInvalid
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return nodePatch{}, domain.ErrInvalid
	}
	return p, nil
}

func (s *Server) createProject(w http.ResponseWriter, r *http.Request) {
	actor, err := s.principal(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	body, err := decodeNodePatch(r)
	if err == nil && (body.Name == nil || body.Parent != nil) {
		err = domain.ErrInvalid
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	var ownerTeam domain.TeamID
	if body.OwnerTeam != nil {
		ownerTeam = *body.OwnerTeam
	}
	n, err := s.Host.CreateProject(r.Context(), actor, *body.Name, ownerTeam, body.sharing())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, s.trees([]domain.Node{n})[0])
}

func (s *Server) listProjects(w http.ResponseWriter, r *http.Request) {
	actor, err := s.principal(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	nodes, err := s.Host.Projects(r.Context(), actor)
	if err != nil {
		writeErr(w, err)
		return
	}
	roots := s.trees(nodes)
	if err := s.tagTrees(r.Context(), nodes, roots); err != nil {
		writeErr(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, roots)
}

// patchProject sets visibility first, then renames, so a refused visibility
// change changes nothing.
func (s *Server) patchProject(w http.ResponseWriter, r *http.Request) {
	actor, err := s.principal(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	body, err := decodeNodePatch(r)
	if err == nil && ((body.Name == nil && !body.setsVisibility() && body.Thumbnails == nil) || body.Parent != nil || body.OwnerTeam != nil) {
		err = domain.ErrInvalid
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	id := domain.NodeID(r.PathValue("id"))
	if body.setsVisibility() {
		if err := s.Host.SetVisibility(r.Context(), actor, id, domain.KindProject, body.Visibility, body.TeamID); err != nil {
			writeErr(w, err)
			return
		}
	}
	if body.Thumbnails != nil {
		if err := s.Host.SetThumbnails(r.Context(), actor, id, domain.KindProject, *body.Thumbnails); err != nil {
			writeErr(w, err)
			return
		}
	}
	if body.Name != nil {
		if err := s.Host.RenameNode(r.Context(), actor, id, domain.KindProject, *body.Name); err != nil {
			writeErr(w, err)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) deleteProject(w http.ResponseWriter, r *http.Request) {
	s.deleteNode(w, r, domain.KindProject)
}

func (s *Server) deleteFolder(w http.ResponseWriter, r *http.Request) {
	s.deleteNode(w, r, domain.KindFolder)
}

func (s *Server) deleteSite(w http.ResponseWriter, r *http.Request) {
	actor, err := s.principal(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	if err := s.Host.DeleteArtifact(r.Context(), actor, domain.SiteID(r.PathValue("id"))); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) deleteNode(w http.ResponseWriter, r *http.Request, kind domain.NodeKind) {
	actor, err := s.principal(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	recursive := r.URL.Query().Get("recursive") == "true"
	if err := s.Host.DeleteNode(r.Context(), actor, domain.NodeID(r.PathValue("id")), kind, recursive); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) createFolder(w http.ResponseWriter, r *http.Request) {
	actor, err := s.principal(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	body, err := decodeNodePatch(r)
	if err == nil && (body.Name == nil || body.OwnerTeam != nil) {
		err = domain.ErrInvalid
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	var parent domain.NodeID
	if body.Parent != nil {
		parent = *body.Parent
	}
	n, err := s.Host.CreateFolder(r.Context(), actor, domain.NodeID(r.PathValue("id")), parent, *body.Name, body.sharing())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, s.trees([]domain.Node{n})[0])
}

func (s *Server) getFolder(w http.ResponseWriter, r *http.Request) {
	actor, err := s.principal(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	nodes, err := s.Host.Folder(r.Context(), actor, domain.NodeID(r.PathValue("id")))
	if err != nil {
		writeErr(w, err)
		return
	}
	roots := s.trees(nodes)
	if err := s.tagTrees(r.Context(), nodes, roots); err != nil {
		writeErr(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, roots[0])
}

// patchFolder moves the folder first, then sets visibility, then renames
// it, so a rejected move changes nothing.
func (s *Server) patchFolder(w http.ResponseWriter, r *http.Request) {
	actor, err := s.principal(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	body, err := decodeNodePatch(r)
	if err == nil && ((body.Name == nil && body.Parent == nil && !body.setsVisibility() && body.Thumbnails == nil) || body.OwnerTeam != nil) {
		err = domain.ErrInvalid
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	s.patchNode(w, r, actor, domain.NodeID(r.PathValue("id")), domain.KindFolder, body)
}

// patchNode applies a PATCH to a folder or artifact in a fixed order: move,
// then visibility, then name. A refused step stops the rest.
func (s *Server) patchNode(w http.ResponseWriter, r *http.Request, actor domain.Principal, id domain.NodeID, kind domain.NodeKind, body nodePatch) {
	ctx := r.Context()
	if body.Parent != nil {
		if err := s.Host.Move(ctx, actor, id, kind, *body.Parent); err != nil {
			writeErr(w, err)
			return
		}
	}
	if body.setsVisibility() {
		if err := s.Host.SetVisibility(ctx, actor, id, kind, body.Visibility, body.TeamID); err != nil {
			writeErr(w, err)
			return
		}
	}
	if body.Thumbnails != nil {
		if err := s.Host.SetThumbnails(ctx, actor, id, kind, *body.Thumbnails); err != nil {
			writeErr(w, err)
			return
		}
	}
	if body.Name != nil {
		var err error
		if kind == domain.KindArtifact {
			err = s.Host.RenameSite(ctx, actor, domain.SiteID(id), *body.Name)
		} else {
			err = s.Host.RenameNode(ctx, actor, id, kind, *body.Name)
		}
		if err != nil {
			writeErr(w, err)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}
