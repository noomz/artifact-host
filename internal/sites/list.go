package sites

import (
	"context"

	"github.com/noomz/artifact-host/internal/domain"
)

// Listed is a site in the actor's discovery scope, with the scopes it falls
// in (V11). Owned: the actor owns its project. InTeam: a team of the
// actor's owns its project, or a level of its chain shares it with one.
// Thumbnail: the thumbnail endpoint serves one for it now (V18, V21).
type Listed struct {
	Site      domain.Site
	Owned     bool
	InTeam    bool
	Thumbnail bool
}

// Sites lists the live sites the actor may find (V10, V11), by name. Being
// a site's creator adds nothing: only the project's owner owns it.
func (h *Host) Sites(ctx context.Context, actor domain.Principal) ([]Listed, error) {
	if actor.User == "" {
		return nil, domain.ErrUnauthorized
	}
	nodes, err := h.Meta.ProjectTrees(ctx, actor)
	if err != nil {
		return nil, err
	}
	byID := make(map[domain.NodeID]domain.Node, len(nodes))
	for _, n := range nodes {
		byID[n.ID] = n
	}
	scope := map[domain.SiteID]Listed{}
	var ids []domain.SiteID
	for _, n := range nodes {
		chain := chainIn(byID, n)
		if n.Kind != domain.KindArtifact || chain == nil || !domain.Discoverable(actor, chain) {
			continue
		}
		owner := n.Owner
		id := domain.SiteID(n.ID)
		scope[id] = Listed{
			Owned:  owner.User() != "" && owner.User() == actor.User,
			InTeam: domain.InTeam(actor.Teams, owner.Team()) || domain.SharedWith(actor, chain),
			// Set only with a done thumbnail, below.
			Thumbnail: h.Renderer != nil && domain.ThumbnailsOn(chain),
		}
		ids = append(ids, id)
	}
	sites, err := h.Meta.LiveSites(ctx, ids)
	if err != nil {
		return nil, err
	}
	done := map[domain.SiteID]bool{}
	if h.Renderer != nil {
		if done, err = h.Meta.ThumbsDone(ctx, ids); err != nil {
			return nil, err
		}
	}
	out := make([]Listed, 0, len(sites))
	for _, s := range sites {
		l := scope[s.ID]
		l.Site = s
		l.Thumbnail = l.Thumbnail && done[s.ID]
		out = append(out, l)
	}
	return out, nil
}
