package sites

import (
	"context"
	"errors"
	"log"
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
