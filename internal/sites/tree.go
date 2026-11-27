package sites

import (
	"context"

	"github.com/noomz/artifact-host/internal/domain"
)

// Projects and folders are owner-only: the owning user and admin see and
// change them, and anyone else gets ErrNotFound, so no ID is revealed.

// usableNode loads a node the actor may use. A kind other than "" must match.
func (h *Host) usableNode(ctx context.Context, actor domain.Principal, id domain.NodeID, kind domain.NodeKind) (domain.Node, error) {
	n, err := h.Meta.Node(ctx, id)
	if err != nil {
		return domain.Node{}, err
	}
	if (kind != "" && n.Kind != kind) || !domain.CanUseNode(actor, n) {
		return domain.Node{}, domain.ErrNotFound
	}
	return n, nil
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

// Projects returns every node of the projects the actor may see: their own,
// or all of them for admin.
func (h *Host) Projects(ctx context.Context, actor domain.Principal) ([]domain.Node, error) {
	if actor.Admin {
		return h.Meta.ProjectTrees(ctx, "")
	}
	if actor.User == "" {
		return nil, domain.ErrUnauthorized
	}
	return h.Meta.ProjectTrees(ctx, actor.User)
}

// CreateFolder creates a folder in project, under parent when it is set.
func (h *Host) CreateFolder(ctx context.Context, actor domain.Principal, project, parent domain.NodeID, name string) (domain.Node, error) {
	p, err := h.usableNode(ctx, actor, project, domain.KindProject)
	if err != nil {
		return domain.Node{}, err
	}
	name, err = domain.NormalizeNodeName(name)
	if err != nil {
		return domain.Node{}, err
	}
	if parent == "" {
		return h.Meta.CreateFolder(ctx, p.ID, name)
	}
	f, err := h.usableNode(ctx, actor, parent, "")
	if err != nil {
		return domain.Node{}, err
	}
	if f.Project != p.ID {
		return domain.Node{}, domain.ErrInvalid
	}
	return h.Meta.CreateFolder(ctx, f.ID, name)
}

// Folder returns a folder and everything under it.
func (h *Host) Folder(ctx context.Context, actor domain.Principal, id domain.NodeID) ([]domain.Node, error) {
	if _, err := h.usableNode(ctx, actor, id, domain.KindFolder); err != nil {
		return nil, err
	}
	return h.Meta.Subtree(ctx, id)
}

// RenameNode renames a project or folder.
func (h *Host) RenameNode(ctx context.Context, actor domain.Principal, id domain.NodeID, kind domain.NodeKind, name string) error {
	if _, err := h.usableNode(ctx, actor, id, kind); err != nil {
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
	if _, err := h.usableNode(ctx, actor, id, kind); err != nil {
		return err
	}
	if _, err := h.usableNode(ctx, actor, parent, ""); err != nil {
		return err
	}
	return h.Meta.MoveNode(ctx, id, parent)
}

// DeleteNode deletes a project or folder and, with recursive, everything in
// it. Without recursive a non-empty one is ErrConflict.
func (h *Host) DeleteNode(ctx context.Context, actor domain.Principal, id domain.NodeID, kind domain.NodeKind, recursive bool) error {
	if _, err := h.usableNode(ctx, actor, id, kind); err != nil {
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
// existing artifact where it is and puts a new one in its owner's Default
// project. Empty thumbs keeps the setting.
type placement struct {
	parent domain.NodeID
	thumbs domain.Thumbnails
}

// placeArtifact checks a publish's Project-Id and Folder-Id before any file
// is written: a project or folder the actor cannot use is ErrNotFound, a
// folder outside the named project or another owner's project ErrInvalid, and
// a node being deleted ErrConflict.
func (h *Host) placeArtifact(ctx context.Context, actor domain.Principal, existing *domain.Site, in PublishIn) (placement, error) {
	if existing != nil {
		n, err := h.Meta.Node(ctx, domain.NodeID(existing.ID))
		if err != nil {
			return placement{}, err
		}
		if n.State != domain.StateLive {
			return placement{}, domain.ErrConflict
		}
	}
	p := placement{thumbs: in.Thumbnails}
	if in.Project == "" && in.Folder == "" {
		return p, nil
	}
	kind, id := domain.KindProject, in.Project
	if in.Folder != "" {
		kind, id = domain.KindFolder, in.Folder
	}
	t, err := h.usableNode(ctx, actor, id, kind)
	if err != nil {
		return placement{}, err
	}
	owner := actor.User
	if existing != nil {
		owner = existing.Owner
	}
	switch {
	case in.Project != "" && t.Project != in.Project, t.Owner != domain.UserOwner(owner):
		return placement{}, domain.ErrInvalid
	case t.State != domain.StateLive:
		return placement{}, domain.ErrConflict
	}
	p.parent = t.ID
	return p, nil
}
