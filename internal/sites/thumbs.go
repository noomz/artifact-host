package sites

import (
	"context"
	"sync"

	"github.com/noomz/artifact-host/internal/domain"
)

// thumbWorker is the thumbnail state a Host keeps in memory. Its zero value
// is ready to use.
type thumbWorker struct {
	once sync.Once
	wake chan struct{}
}

func (t *thumbWorker) wakeCh() chan struct{} {
	t.once.Do(func() { t.wake = make(chan struct{}, 1) })
	return t.wake
}

// wakeThumbs tells the thumbnail worker there may be new work. It never
// blocks, so publish never waits on the renderer (V18).
func (h *Host) wakeThumbs() {
	select {
	case h.thumbs.wakeCh() <- struct{}{}:
	default:
	}
}

// SetThumbnails sets a node's thumbnail setting (I.thumb). Off hides the
// node's thumbnails and those of everything under it that inherits, and stops
// new renders; on or inherit requeues what was skipped.
func (h *Host) SetThumbnails(ctx context.Context, actor domain.Principal, id domain.NodeID, kind domain.NodeKind, t domain.Thumbnails) error {
	t, err := domain.ParseThumbnails(string(t))
	if err != nil {
		return err
	}
	if _, err := h.node(ctx, actor, id, kind, toWrite); err != nil {
		return err
	}
	if err := h.Meta.SetThumbnails(ctx, id, t, h.now()); err != nil {
		return err
	}
	h.wakeThumbs()
	return nil
}
