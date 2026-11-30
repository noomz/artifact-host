package sites

import (
	"context"

	"github.com/noomz/artifact-host/internal/domain"
	"github.com/noomz/artifact-host/internal/meta"
)

// Site data (site-data V4-V7). These methods check no ACL and not the site's
// data switch: the caller must have decided, through domain.Access and
// domain.EffectivePublic, that the request may use the site's data. Writes
// need the site to exist in the main DB, since its owner's quota applies.

// PutDoc creates (expect absent) or replaces (expect a rev) a doc. A failed
// precondition against a live doc is a *domain.ConflictError holding it, a
// replace of no live doc ErrNotFound, a write past the quota a
// *domain.QuotaError, and past the site's doc or collection limit
// domain.ErrDataLimit.
func (h *Host) PutDoc(ctx context.Context, site domain.SiteID, c domain.Collection, id domain.DocID, expect domain.Expect, body domain.DocBody) (domain.Written, error) {
	owner, unlock, err := h.lockSiteOwner(ctx, site)
	if err != nil {
		return domain.Written{}, err
	}
	defer unlock()
	quota, err := h.dataQuota(ctx, owner)
	if err != nil {
		return domain.Written{}, err
	}
	return h.Data.PutDoc(ctx, site, c, id, expect, body, domain.NewRev(), h.now(), quota)
}

// CreateDoc creates a doc with a random id.
func (h *Host) CreateDoc(ctx context.Context, site domain.SiteID, c domain.Collection, body domain.DocBody) (domain.Written, error) {
	return h.PutDoc(ctx, site, c, domain.NewDocID(), domain.ExpectAbsent(), body)
}

// DeleteDoc leaves a tombstone in place of the live doc at rev, freeing its
// bytes at once.
func (h *Host) DeleteDoc(ctx context.Context, site domain.SiteID, c domain.Collection, id domain.DocID, rev domain.Rev) (domain.Written, error) {
	_, unlock, err := h.lockSiteOwner(ctx, site)
	if err != nil {
		return domain.Written{}, err
	}
	defer unlock()
	return h.Data.DeleteDoc(ctx, site, c, id, rev, domain.NewRev(), h.now())
}

// Doc reads a live doc, or ErrNotFound.
func (h *Host) Doc(ctx context.Context, site domain.SiteID, c domain.Collection, id domain.DocID) (domain.Doc, error) {
	return h.Data.Doc(ctx, site, c, id)
}

// ListDocs reads a page of live docs by id after the cursor after.
func (h *Host) ListDocs(ctx context.Context, site domain.SiteID, c domain.Collection, after domain.DocID) (domain.ListPage, error) {
	return h.Data.ListDocs(ctx, site, c, after)
}

// DocFeed reads a page of changes after since, or domain.ErrResync when
// since is older than the oldest kept tombstone.
func (h *Host) DocFeed(ctx context.Context, site domain.SiteID, c domain.Collection, since domain.Seq) (domain.FeedPage, error) {
	return h.Data.Feed(ctx, site, c, since)
}

// lockSiteOwner takes the lock of the site's owner and returns the owner as
// it stands under that lock. Whoever changes a site's owner holds both
// owners' locks, so the owner cannot change before unlock.
func (h *Host) lockSiteOwner(ctx context.Context, site domain.SiteID) (domain.ProjectOwner, func(), error) {
	for {
		owner, err := h.Meta.SiteOwner(ctx, site)
		if err != nil {
			return domain.ProjectOwner{}, nil, err
		}
		unlock := h.owners.lock(owner)
		now, err := h.Meta.SiteOwner(ctx, site)
		if err == nil && now == owner {
			return owner, unlock, nil
		}
		unlock()
		if err != nil {
			return domain.ProjectOwner{}, nil, err
		}
	}
}

// ownerDataBytes is the live data bytes of every site of the owner. The
// caller holds the owner's lock.
func (h *Host) ownerDataBytes(ctx context.Context, owner domain.ProjectOwner) (int64, error) {
	sites, err := h.Meta.OwnerSites(ctx, owner)
	if err != nil {
		return 0, err
	}
	return h.Data.DataBytes(ctx, sites)
}

// dataQuota is the owner's quota for a data write, or nil when it is not
// enforced (hierarchy V15: no limit, or inventory pending). The caller holds
// the owner's lock.
func (h *Host) dataQuota(ctx context.Context, owner domain.ProjectOwner) (*meta.DataQuota, error) {
	q, err := h.Meta.OwnerQuota(ctx, owner, h.DefaultQuota)
	if err != nil || !q.Enforced || q.Usage == nil {
		return nil, err
	}
	sites, err := h.Meta.OwnerSites(ctx, owner)
	if err != nil {
		return nil, err
	}
	return &meta.DataQuota{Main: *q.Usage, Limit: *q.Limit, Sites: sites}, nil
}
