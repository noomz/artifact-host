package sites

import (
	"context"

	"github.com/noomz/artifact-host/internal/domain"
)

// TagNode adds a tag to a project, folder, or artifact and returns the
// node's tags. Tagging is a write (V7); a node outside the actor's discovery
// scope is ErrNotFound.
func (h *Host) TagNode(ctx context.Context, actor domain.Principal, id domain.NodeID, raw string) ([]domain.Tag, error) {
	tag, err := h.tagTarget(ctx, actor, id, "", raw)
	if err != nil {
		return nil, err
	}
	return h.Meta.AddNodeTag(ctx, id, tag)
}

// UntagNode removes a tag from a node and returns the node's tags.
func (h *Host) UntagNode(ctx context.Context, actor domain.Principal, id domain.NodeID, raw string) ([]domain.Tag, error) {
	tag, err := h.tagTarget(ctx, actor, id, "", raw)
	if err != nil {
		return nil, err
	}
	return h.Meta.RemoveNodeTag(ctx, id, tag)
}

// TagFile adds a tag to the file at filePath in a site's current version and
// returns the file's tags. See meta.AddFileTag for what it refuses.
func (h *Host) TagFile(ctx context.Context, actor domain.Principal, site domain.SiteID, filePath, raw string) ([]domain.Tag, error) {
	p, err := filePathArg(filePath)
	if err != nil {
		return nil, err
	}
	tag, err := h.tagTarget(ctx, actor, domain.NodeID(site), domain.KindArtifact, raw)
	if err != nil {
		return nil, err
	}
	return h.Meta.AddFileTag(ctx, site, p, tag)
}

// UntagFile removes a tag from the file at filePath in a site, present in
// the current version or not, and returns the file's visible tags.
func (h *Host) UntagFile(ctx context.Context, actor domain.Principal, site domain.SiteID, filePath, raw string) ([]domain.Tag, error) {
	p, err := filePathArg(filePath)
	if err != nil {
		return nil, err
	}
	tag, err := h.tagTarget(ctx, actor, domain.NodeID(site), domain.KindArtifact, raw)
	if err != nil {
		return nil, err
	}
	return h.Meta.RemoveFileTag(ctx, site, p, tag)
}

// tagTarget parses raw and checks that actor may write node id of kind.
func (h *Host) tagTarget(ctx context.Context, actor domain.Principal, id domain.NodeID, kind domain.NodeKind, raw string) (domain.Tag, error) {
	tag, err := domain.NormalizeTag(raw)
	if err != nil {
		return "", err
	}
	if _, err := h.node(ctx, actor, id, kind, toWrite); err != nil {
		return "", err
	}
	return tag, nil
}

// filePathArg cleans a file tag's path, which must name a file.
func filePathArg(p string) (string, error) {
	p, err := CleanPath(p)
	if err == nil && p == "" {
		err = domain.ErrInvalid
	}
	return p, err
}
