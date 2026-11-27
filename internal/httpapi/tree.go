package httpapi

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/noomz/artifact-host/internal/domain"
)

var errNoTeamProjects = fmt.Errorf("%w: team projects and project or folder visibility are not supported yet", domain.ErrInvalid)

type nodeResult struct {
	ID         domain.NodeID     `json:"id"`
	Kind       domain.NodeKind   `json:"kind"`
	Name       string            `json:"name"`
	Parent     domain.NodeID     `json:"parent_id,omitempty"`
	Project    domain.NodeID     `json:"project_id"`
	OwnerUser  domain.UserID     `json:"owner_user_id,omitempty"`
	Thumbnails domain.Thumbnails `json:"thumbnails"`
	State      domain.NodeState  `json:"state"`
	URL        string            `json:"url,omitempty"`
	Children   *[]*nodeResult    `json:"children,omitempty"`
}

// trees nests nodes under their parents. A node whose parent is not in nodes
// is a root.
func (s *Server) trees(nodes []domain.Node) []*nodeResult {
	byID := make(map[domain.NodeID]*nodeResult, len(nodes))
	for _, n := range nodes {
		r := &nodeResult{ID: n.ID, Kind: n.Kind, Name: n.Name, Parent: n.Parent, Project: n.Project, Thumbnails: n.Thumbnails, State: n.State}
		switch n.Kind {
		case domain.KindProject:
			r.OwnerUser = n.Owner.User()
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

// nodePatch is the body of POST and PATCH on projects and folders. TeamID
// and Visibility are rejected until team projects exist.
type nodePatch struct {
	Name       *string        `json:"name"`
	Parent     *domain.NodeID `json:"parent_id"`
	TeamID     *string        `json:"team_id"`
	Visibility *string        `json:"visibility"`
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
	if p.TeamID != nil || p.Visibility != nil {
		return nodePatch{}, errNoTeamProjects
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
	n, err := s.Host.CreateProject(r.Context(), actor, *body.Name)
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
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, s.trees(nodes))
}

func (s *Server) patchProject(w http.ResponseWriter, r *http.Request) {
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
	if err := s.Host.RenameNode(r.Context(), actor, domain.NodeID(r.PathValue("id")), domain.KindProject, *body.Name); err != nil {
		writeErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) deleteProject(w http.ResponseWriter, r *http.Request) {
	s.deleteNode(w, r, domain.KindProject)
}

func (s *Server) deleteFolder(w http.ResponseWriter, r *http.Request) {
	s.deleteNode(w, r, domain.KindFolder)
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
	if err == nil && body.Name == nil {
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
	n, err := s.Host.CreateFolder(r.Context(), actor, domain.NodeID(r.PathValue("id")), parent, *body.Name)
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
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, s.trees(nodes)[0])
}

// patchFolder moves the folder first, then renames it, so a rejected move
// changes nothing.
func (s *Server) patchFolder(w http.ResponseWriter, r *http.Request) {
	actor, err := s.principal(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	body, err := decodeNodePatch(r)
	if err == nil && body.Name == nil && body.Parent == nil {
		err = domain.ErrInvalid
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	id := domain.NodeID(r.PathValue("id"))
	if body.Parent != nil {
		if err := s.Host.Move(r.Context(), actor, id, domain.KindFolder, *body.Parent); err != nil {
			writeErr(w, err)
			return
		}
	}
	if body.Name != nil {
		if err := s.Host.RenameNode(r.Context(), actor, id, domain.KindFolder, *body.Name); err != nil {
			writeErr(w, err)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}
