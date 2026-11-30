package sites

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/noomz/artifact-host/internal/domain"
	"github.com/noomz/artifact-host/internal/meta"
)

// leaseTTL is how long an upload's lease lasts without renewal. The uploader
// renews it every leaseTTL/3.
const leaseTTL = time.Minute

// publishVersion stores files as a new version of site and makes it current
// (V12): under the site lock, old versions are pruned and the row goes in
// uploading if the owner's quota admits it (V14); files go to S3 outside the
// lock while the lease is renewed, then the site lock is taken again to
// commit, apply c, and prune. A failure abandons the version and deletes its
// files.
func (h *Host) publishVersion(ctx context.Context, site domain.SiteID, files []domain.File, c meta.Commit) (domain.VersionID, error) {
	ver := domain.VersionID(NewID())
	inventory := make([]domain.VersionFile, len(files))
	for i, f := range files {
		inventory[i] = domain.VersionFile{Path: f.Path, Size: int64(len(f.Body)), ContentType: f.ContentType}
	}

	unlock := h.locks.lock(site)
	if h.Retention.Prune {
		// A prune that fails leaves its versions counted, which only makes
		// admission stricter.
		if err := h.prune(context.WithoutCancel(ctx), site); err != nil {
			log.Printf("prune %s before publish: %v", site, err)
		}
	}
	if err := h.admit(ctx, site, ver, inventory); err != nil {
		unlock()
		return "", err
	}
	uploadCtx, cancel := context.WithCancel(ctx)
	finish := h.locks.track(site, cancel)
	unlock()

	err := h.upload(uploadCtx, site, ver, files)
	cancel()
	finish()

	unlock = h.locks.lock(site)
	defer unlock()
	if err == nil {
		err = h.Meta.CommitVersion(ctx, site, ver, c, h.now())
	}
	if err != nil {
		h.abandon(context.WithoutCancel(ctx), site, ver)
		return "", err
	}
	h.wakeThumbs()
	if h.Retention.Prune {
		if err := h.prune(context.WithoutCancel(ctx), site); err != nil {
			log.Printf("prune %s after publish: %v", site, err)
		}
	}
	return ver, nil
}

// admit begins the version if its owner's quota admits it. It holds the
// owner's lock, so the owner's live data bytes cannot change between the read
// here and the admission (site-data V7). The caller holds the site lock.
func (h *Host) admit(ctx context.Context, site domain.SiteID, ver domain.VersionID, inventory []domain.VersionFile) error {
	owner, unlock, err := h.lockSiteOwner(ctx, site)
	if err != nil {
		return err
	}
	defer unlock()
	data, err := h.ownerDataBytes(ctx, owner)
	if err != nil {
		return err
	}
	now := h.now()
	return h.Meta.AdmitVersion(ctx, site, ver, inventory, now.Add(h.lease), now,
		meta.Admission{Owner: owner, DataBytes: data, DefaultLimit: h.DefaultQuota})
}

// upload puts the version's files while a goroutine renews its lease. A lost
// lease cancels the puts.
func (h *Host) upload(ctx context.Context, site domain.SiteID, ver domain.VersionID, files []domain.File) error {
	ctx, cancel := context.WithCancelCause(ctx)
	renewed := make(chan struct{})
	go func() {
		defer close(renewed)
		tick := time.NewTicker(h.lease / 3)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				ok, err := h.Meta.RenewLease(ctx, ver, h.now().Add(h.lease))
				if err == nil && !ok {
					err = meta.ErrLeaseLost
				}
				if err != nil {
					cancel(err)
					return
				}
			}
		}
	}()
	defer func() { cancel(nil); <-renewed }()
	for _, f := range files {
		if err := h.Blob.Put(ctx, objectKey(site, ver, f.Path), f.Body, f.ContentType); err != nil {
			if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) {
				return cause
			}
			return err
		}
	}
	return context.Cause(ctx)
}

// abandon marks a failed upload abandoned and deletes its files. It deletes
// them only if the row is abandoned or gone, never a committed version's. A
// delete that fails is retried by the reconciler. The caller holds the site
// lock.
func (h *Host) abandon(ctx context.Context, site domain.SiteID, ver domain.VersionID) {
	if _, err := h.Meta.AbandonVersion(ctx, ver, h.now()); err != nil {
		log.Printf("abandon %s/%s: %v", site, ver, err)
		return
	}
	v, err := h.Meta.Version(ctx, ver)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		log.Printf("abandon %s/%s: %v", site, ver, err)
		return
	}
	if err == nil && v.State != domain.VersionAbandoned {
		return
	}
	if err := h.Blob.DeletePrefix(ctx, objectKey(site, ver, "")); err != nil {
		log.Printf("abandon %s/%s: delete files: %v", site, ver, err)
	}
}

// prune deletes the site's committed versions beyond retention. The caller
// holds the site lock.
func (h *Host) prune(ctx context.Context, site domain.SiteID) error {
	ids, err := h.Meta.MarkPruning(ctx, site, h.Retention.Keep, h.now())
	if err != nil {
		return err
	}
	h.cancelRender(site, ids...)
	for _, id := range ids {
		if err := h.drop(ctx, site, id, domain.VersionPruning); err != nil {
			return err
		}
	}
	return nil
}

// drop deletes a final version's files and thumbnail, then its row. A row is
// never deleted while its files may remain, so its bytes stay counted until
// S3 confirms the delete. The caller holds the site lock.
func (h *Host) drop(ctx context.Context, site domain.SiteID, ver domain.VersionID, state domain.VersionState) error {
	if err := h.Blob.DeletePrefix(ctx, objectKey(site, ver, "")); err != nil {
		return err
	}
	if err := h.Blob.DeletePrefix(ctx, thumbKey(site, ver)); err != nil {
		return err
	}
	return h.Meta.DeleteVersion(ctx, ver, state)
}

func thumbKey(site domain.SiteID, ver domain.VersionID) string {
	return string(site) + "/_thumb/" + string(ver) + ".png"
}
