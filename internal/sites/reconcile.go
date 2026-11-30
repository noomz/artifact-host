package sites

import (
	"context"
	"errors"
	"log"
	"slices"
	"time"

	"github.com/noomz/artifact-host/internal/domain"
)

// abandonedGrace is how long an abandoned version's row stays after its first
// delete, so a put that lands late is caught by the second (V13).
const abandonedGrace = time.Hour

// Reconcile finishes or undoes version and delete work that a crash or a
// failed S3 call left behind (V13). Each step is idempotent, and one failure
// does not stop the others.
func (h *Host) Reconcile(ctx context.Context) error {
	now := h.now()
	var errs []error
	expired, err := h.Meta.ExpiredUploads(ctx, now)
	errs = append(errs, err)
	for _, v := range expired {
		errs = append(errs, h.underLock(v.Site, func() error {
			ok, err := h.Meta.AbandonExpired(ctx, v.ID, now)
			if err != nil || !ok {
				return err
			}
			return h.Blob.DeletePrefix(ctx, objectKey(v.Site, v.ID, ""))
		}))
	}
	for _, state := range []domain.VersionState{domain.VersionAbandoned, domain.VersionPruning} {
		cutoff := now
		if state == domain.VersionAbandoned {
			cutoff = now.Add(-abandonedGrace)
		}
		final, err := h.Meta.VersionsIn(ctx, state, cutoff)
		errs = append(errs, err)
		for _, v := range final {
			errs = append(errs, h.underLock(v.Site, func() error {
				return h.drop(ctx, v.Site, v.ID, v.State)
			}))
		}
	}
	// Backfill before prune: prune skips a site until its inventory is done.
	_, err = h.Backfill(ctx)
	errs = append(errs, err)
	if h.Retention.Prune {
		over, err := h.Meta.SitesOverKeep(ctx, h.Retention.Keep)
		errs = append(errs, err)
		for _, site := range over {
			errs = append(errs, h.underLock(site, func() error { return h.prune(ctx, site) }))
		}
	}
	errs = append(errs, h.purgeTombstones(ctx, now), h.sweepData(ctx))
	roots, err := h.Meta.DeletingRoots(ctx)
	errs = append(errs, err)
	for _, root := range roots {
		nodes, err := h.Meta.Subtree(ctx, root)
		if errors.Is(err, domain.ErrNotFound) {
			continue
		}
		if err == nil {
			err = h.finishDelete(ctx, root, nodes)
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// Bounds of one reconcile pass over the data DB.
const (
	purgeBatch   = 500
	purgeBatches = 20
	sweepPage    = 500
	sweepDrops   = 10
	dropChunk    = 1000
)

// purgeTombstones deletes tombstones older than domain.TombstoneTTL, up to
// purgeBatches transactions of purgeBatch each, so writers interleave and a
// backlog drains over several passes (site-data V5).
func (h *Host) purgeTombstones(ctx context.Context, now time.Time) error {
	cutoff := now.Add(-domain.TombstoneTTL)
	for range purgeBatches {
		n, err := h.Data.PurgeTombstones(ctx, cutoff, purgeBatch)
		if err != nil || n < purgeBatch {
			return err
		}
	}
	return nil
}

// sweepData removes the data of sites that no longer exist in the main DB,
// so a crash between a site's delete and its data's converges (site-data
// V11). Each pass reads one page of sweepPage data-DB sites from where the
// last pass stopped, asks the main DB about them, and drops at most
// sweepDrops of the missing ones; the rest wait for later passes. A write
// that lands after its site's delete leaves a row a later pass removes.
func (h *Host) sweepData(ctx context.Context) error {
	h.sweepMu.Lock()
	defer h.sweepMu.Unlock()
	ids, err := h.Data.DataSites(ctx, h.sweepAfter, sweepPage)
	if err != nil {
		return err
	}
	live, err := h.Meta.ExistingSites(ctx, ids)
	if err != nil {
		return err
	}
	next := domain.SiteID("")
	if len(ids) == sweepPage {
		next = ids[len(ids)-1]
	}
	dropped := 0
	for i, id := range ids {
		if slices.Contains(live, id) {
			continue
		}
		if dropped == sweepDrops {
			next = ids[i-1]
			break
		}
		if err := h.Data.DropSite(ctx, id, dropChunk); err != nil {
			return err
		}
		dropped++
	}
	h.sweepAfter = next
	return nil
}

// RunReconciler runs Reconcile now and then every interval until ctx ends.
func (h *Host) RunReconciler(ctx context.Context, every time.Duration) {
	for {
		if err := h.Reconcile(ctx); err != nil {
			log.Printf("reconcile: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}

func (h *Host) underLock(site domain.SiteID, fn func() error) error {
	unlock := h.locks.lock(site)
	defer unlock()
	return fn()
}
