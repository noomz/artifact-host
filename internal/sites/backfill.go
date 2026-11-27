package sites

import (
	"context"
	"errors"
	"strings"

	"github.com/noomz/artifact-host/internal/domain"
	"github.com/noomz/artifact-host/internal/meta"
)

// BackfillStatus counts versions with and without a recorded inventory.
type BackfillStatus struct {
	Done    int `json:"versions_done"`
	Pending int `json:"versions_pending"`
}

// Backfill lists S3 for each version published before inventories were kept
// and records its files and bytes (V15). Each version is marked done in the
// transaction that writes its files, so a rerun resumes where the last one
// stopped. A non-current legacy version with no files is a failed upload from
// before leases, so it is deleted instead (V12). Content types come from the
// path, which is what every publish before this one stored.
func (h *Host) Backfill(ctx context.Context) (BackfillStatus, error) {
	pending, err := h.Meta.PendingInventory(ctx)
	if err != nil {
		return BackfillStatus{}, err
	}
	var errs []error
	for _, v := range pending {
		errs = append(errs, h.underLock(v.Site, func() error { return h.inventory(ctx, v) }))
	}
	done, left, err := h.Meta.InventoryStatus(ctx)
	errs = append(errs, err)
	return BackfillStatus{Done: done, Pending: left}, errors.Join(errs...)
}

func (h *Host) inventory(ctx context.Context, v meta.Version) error {
	prefix := objectKey(v.Site, v.ID, "")
	objs, err := h.Blob.List(ctx, prefix)
	if err != nil {
		return err
	}
	if len(objs) == 0 {
		dropped, err := h.Meta.MarkVersionPruning(ctx, v.ID, h.now())
		if err != nil {
			return err
		}
		if dropped {
			return h.drop(ctx, v.Site, v.ID, domain.VersionPruning)
		}
	}
	files := make([]domain.VersionFile, len(objs))
	for i, o := range objs {
		p := strings.TrimPrefix(o.Key, prefix)
		files[i] = domain.VersionFile{Path: p, Size: o.Size, ContentType: typeFor(p)}
	}
	return h.Meta.RecordInventory(ctx, v.ID, files)
}
