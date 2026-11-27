package sites

import (
	"context"

	"github.com/noomz/artifact-host/internal/domain"
)

// need is what an actor wants to do with a node.
type need int

const (
	toRead need = iota
	toWrite
)

// node loads a node and its chain for actor. A kind other than "" must
// match. A node outside the actor's discovery scope (V10) is ErrNotFound, so
// its id does not leak; one the actor can find but not change is
// ErrForbidden when need is toWrite.
func (h *Host) node(ctx context.Context, actor domain.Principal, id domain.NodeID, kind domain.NodeKind, need need) ([]domain.Node, error) {
	chain, err := h.Meta.Chain(ctx, id)
	if err != nil {
		return nil, err
	}
	if (kind != "" && chain[0].Kind != kind) || !domain.Discoverable(actor, chain) {
		return nil, domain.ErrNotFound
	}
	if need == toWrite && !domain.CanWrite(actor, chain) {
		return nil, domain.ErrForbidden
	}
	return chain, nil
}

// discoverable keeps the nodes the actor may find. nodes and above together
// must hold every ancestor of each node up to its project, or that node is
// dropped. above only completes chains; none of it is returned.
func discoverable(actor domain.Principal, nodes, above []domain.Node) []domain.Node {
	byID := make(map[domain.NodeID]domain.Node, len(nodes)+len(above))
	for _, n := range append(append([]domain.Node{}, nodes...), above...) {
		byID[n.ID] = n
	}
	out := []domain.Node{}
	for _, n := range nodes {
		if chain := chainIn(byID, n); chain != nil && domain.Discoverable(actor, chain) {
			out = append(out, n)
		}
	}
	return out
}

// chainIn walks from n up to its project through byID, or returns nil when
// an ancestor is missing or the walk loops.
func chainIn(byID map[domain.NodeID]domain.Node, n domain.Node) []domain.Node {
	chain := []domain.Node{n}
	for n.Kind != domain.KindProject {
		parent, ok := byID[n.Parent]
		if !ok || len(chain) > len(byID) {
			return nil
		}
		chain = append(chain, parent)
		n = parent
	}
	return chain
}

// CreateProject creates a project owned by the actor. Admin owns nothing, so
// it cannot create one.
func (h *Host) CreateProject(ctx context.Context, actor domain.Principal, name string) (domain.Node, error) {
	if actor.User == "" {
		return domain.Node{}, domain.ErrForbidden
	}
	name, err := domain.NormalizeNodeName(name)
	if err != nil {
		return domain.Node{}, err
	}
	return h.Meta.CreateProject(ctx, domain.UserOwner(actor.User), name)
}

// Projects returns every node the actor may find, in every project.
func (h *Host) Projects(ctx context.Context, actor domain.Principal) ([]domain.Node, error) {
	if actor.User == "" && !actor.Admin {
		return nil, domain.ErrUnauthorized
	}
	nodes, err := h.Meta.ProjectTrees(ctx, actor)
	if err != nil {
		return nil, err
	}
	return discoverable(actor, nodes, nil), nil
}

// CreateFolder creates a folder in project, under parent when it is set.
func (h *Host) CreateFolder(ctx context.Context, actor domain.Principal, project, parent domain.NodeID, name string) (domain.Node, error) {
	p, err := h.node(ctx, actor, project, domain.KindProject, toWrite)
	if err != nil {
		return domain.Node{}, err
	}
	name, err = domain.NormalizeNodeName(name)
	if err != nil {
		return domain.Node{}, err
	}
	if parent == "" {
		return h.Meta.CreateFolder(ctx, p[0].ID, name)
	}
	f, err := h.node(ctx, actor, parent, "", toWrite)
	if err != nil {
		return domain.Node{}, err
	}
	if f[0].Project != p[0].ID {
		return domain.Node{}, domain.ErrInvalid
	}
	return h.Meta.CreateFolder(ctx, f[0].ID, name)
}

// Folder returns a folder and everything under it that the actor may find.
func (h *Host) Folder(ctx context.Context, actor domain.Principal, id domain.NodeID) ([]domain.Node, error) {
	chain, err := h.node(ctx, actor, id, domain.KindFolder, toRead)
	if err != nil {
		return nil, err
	}
	nodes, err := h.Meta.Subtree(ctx, id)
	if err != nil {
		return nil, err
	}
	return discoverable(actor, nodes, chain[1:]), nil
}

// RenameNode renames a project or folder.
func (h *Host) RenameNode(ctx context.Context, actor domain.Principal, id domain.NodeID, kind domain.NodeKind, name string) error {
	if _, err := h.node(ctx, actor, id, kind, toWrite); err != nil {
		return err
	}
	name, err := domain.NormalizeNodeName(name)
	if err != nil {
		return err
	}
	return h.Meta.RenameNode(ctx, id, name)
}

// Move puts a folder or artifact under parent. See meta.MoveNode for the
// rules.
func (h *Host) Move(ctx context.Context, actor domain.Principal, id domain.NodeID, kind domain.NodeKind, parent domain.NodeID) error {
	if _, err := h.node(ctx, actor, id, kind, toWrite); err != nil {
		return err
	}
	if _, err := h.node(ctx, actor, parent, "", toWrite); err != nil {
		return err
	}
	return h.Meta.MoveNode(ctx, id, parent, h.now())
}

// DeleteNode deletes a project or folder and, with recursive, everything in
// it. Without recursive a non-empty one is ErrConflict.
func (h *Host) DeleteNode(ctx context.Context, actor domain.Principal, id domain.NodeID, kind domain.NodeKind, recursive bool) error {
	if _, err := h.node(ctx, actor, id, kind, toWrite); err != nil {
		return err
	}
	nodes, err := h.Meta.BeginDelete(ctx, id, recursive)
	if err != nil {
		return err
	}
	for _, n := range nodes {
		if n.Kind == domain.KindArtifact {
			if err := h.DeleteSite(ctx, domain.SiteID(n.ID)); err != nil {
				return err
			}
		}
	}
	return h.Meta.DeleteContainers(ctx, id)
}

// placement is where a publish puts its artifact. An empty parent keeps an
// existing artifact where it is and puts a new one in its creator's Default
// project. Empty thumbs keeps the setting.
type placement struct {
	parent domain.NodeID
	thumbs domain.Thumbnails
}

// placeArtifact checks a publish's Project-Id and Folder-Id before any file
// is written: a project or folder the actor cannot find is ErrNotFound, one
// it cannot write ErrForbidden, a folder outside the named project or a
// project with another owner than the artifact's ErrInvalid, and a node
// being deleted ErrConflict. existing is the artifact's chain, nil for a new
// artifact.
func (h *Host) placeArtifact(ctx context.Context, actor domain.Principal, existing []domain.Node, in PublishIn) (placement, error) {
	if existing != nil && existing[0].State != domain.StateLive {
		return placement{}, domain.ErrConflict
	}
	p := placement{thumbs: in.Thumbnails}
	if in.Project == "" && in.Folder == "" {
		return p, nil
	}
	kind, id := domain.KindProject, in.Project
	if in.Folder != "" {
		kind, id = domain.KindFolder, in.Folder
	}
	chain, err := h.node(ctx, actor, id, kind, toWrite)
	if err != nil {
		return placement{}, err
	}
	t := chain[0]
	switch {
	case in.Project != "" && t.Project != in.Project, existing != nil && t.Owner != existing[0].Owner:
		return placement{}, domain.ErrInvalid
	case t.State != domain.StateLive:
		return placement{}, domain.ErrConflict
	}
	p.parent = t.ID
	return p, nil
}
