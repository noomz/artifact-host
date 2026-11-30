package sites

import (
	"context"
	"errors"
	"io"
	"log"
	"sync"
	"time"

	"github.com/noomz/artifact-host/internal/blob"
	"github.com/noomz/artifact-host/internal/domain"
	"github.com/noomz/artifact-host/internal/meta"
	"github.com/noomz/artifact-host/internal/render"
)

// Renderer draws one version of a site as a PNG (V19). *render.Renderer is
// the one serve uses; nil turns thumbnails off (V18).
type Renderer interface {
	Render(ctx context.Context, site domain.SiteID, open render.OpenFunc) ([]byte, render.Report, error)
}

const (
	// thumbPoll is how often the worker looks for work no publish woke it for.
	thumbPoll = 5 * time.Minute
	// thumbRetry is how long the worker waits after the renderer did not
	// answer.
	thumbRetry = 30 * time.Second
	// thumbCommitTTL bounds a commit, which holds the site lock, so a stalled
	// S3 put cannot block the site's publish, delete, and prune, or the
	// worker. The put gets half, leaving the job's state move time to run.
	thumbCommitTTL = 30 * time.Second
	// thumbAttempts is how many times a job the browser lost partway is
	// tried before it fails.
	thumbAttempts = 3
)

// thumbWorker is the thumbnail state a Host keeps in memory. Its zero value
// is ready to use.
type thumbWorker struct {
	once sync.Once
	wake chan struct{}

	mu     sync.Mutex
	active *activeRender
}

// activeRender is the one job the worker is drawing.
type activeRender struct {
	job    meta.ThumbJob
	cancel context.CancelFunc
}

func (t *thumbWorker) wakeCh() chan struct{} {
	t.once.Do(func() { t.wake = make(chan struct{}, 1) })
	return t.wake
}

func (t *thumbWorker) setActive(a *activeRender) {
	t.mu.Lock()
	t.active = a
	t.mu.Unlock()
}

// wakeThumbs tells the thumbnail worker there may be new work. It never
// blocks, so publish never waits on the renderer (V18).
func (h *Host) wakeThumbs() {
	select {
	case h.thumbs.wakeCh() <- struct{}{}:
	default:
	}
}

// cancelRender cancels the site's job in flight, if it draws one of vers or
// vers is empty. It does not wait: the job's commit takes the site lock the
// caller holds, and finds the version gone (V20). The caller holds the site
// lock.
func (h *Host) cancelRender(site domain.SiteID, vers ...domain.VersionID) {
	h.thumbs.mu.Lock()
	defer h.thumbs.mu.Unlock()
	a := h.thumbs.active
	if a == nil || a.job.Site != site {
		return
	}
	for _, v := range vers {
		if v == a.job.Version {
			a.cancel()
			return
		}
	}
	if len(vers) == 0 {
		a.cancel()
	}
}

// RunThumbs draws thumbnails, one job at a time, until ctx ends.
func (h *Host) RunThumbs(ctx context.Context) {
	for ctx.Err() == nil {
		wait := thumbPoll
		worked, err := h.thumbOnce(ctx)
		switch {
		case errors.Is(err, domain.ErrUnavailable):
			wait = thumbRetry
		case err != nil:
			log.Printf("thumbnails: %v", err)
		case worked:
			continue
		}
		select {
		case <-ctx.Done():
		case <-h.thumbs.wakeCh():
		case <-time.After(wait):
		}
	}
}

// thumbOnce queues a job for each current version that has none, then draws
// the oldest pending one. False means there was none. Only this loop renders
// (V16) and it draws one job at a time, so between jobs none is really
// rendering: one left there by a crash or an error after its claim is
// requeued first.
func (h *Host) thumbOnce(ctx context.Context) (bool, error) {
	if err := h.Meta.ResetRendering(ctx, h.now()); err != nil {
		return false, err
	}
	if _, err := h.Meta.EnqueueThumbs(ctx, h.now()); err != nil {
		return false, err
	}
	job, ok, err := h.Meta.ClaimThumb(ctx, h.now())
	if err != nil || !ok {
		return false, err
	}
	return true, h.drawThumb(ctx, job)
}

// drawThumb renders a claimed job and records the outcome. The site lock is
// held to start the job and to commit it, never while the page renders.
func (h *Host) drawThumb(ctx context.Context, job meta.ThumbJob) error {
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ok, err := h.startRender(ctx, job, cancel)
	if err != nil || !ok {
		return err
	}
	start := time.Now()
	shot, rep, err := h.Renderer.Render(rctx, job.Site, func(ctx context.Context, p string) (io.ReadCloser, string, error) {
		return h.openVersion(ctx, job.Site, job.Version, p)
	})
	log.Printf("thumbnail %s/%s in %v: %s, err=%v", job.Site, job.Version, time.Since(start).Round(time.Millisecond), rep.Summary(), err)
	cctx, ccancel := context.WithTimeout(context.WithoutCancel(ctx), h.thumbCommit)
	defer ccancel()
	return h.commitRender(cctx, job, shot, err, rctx.Err() != nil)
}

// startRender checks under the site lock that the job's version is still
// the live artifact's current one with thumbnails on, and makes it the
// active job delete and prune cancel. A job that fails the check is skipped.
func (h *Host) startRender(ctx context.Context, job meta.ThumbJob, cancel context.CancelFunc) (bool, error) {
	unlock := h.locks.lock(job.Site)
	defer unlock()
	ok, err := h.thumbWanted(ctx, job, true)
	if err != nil {
		return false, err
	}
	if !ok {
		_, err := h.Meta.MoveThumb(ctx, job.Version, domain.ThumbRendering, domain.ThumbSkipped, "", h.now())
		return false, err
	}
	h.thumbs.setActive(&activeRender{job: job, cancel: cancel})
	return true, nil
}

// commitRender records a job's outcome under the site lock (V20). The PNG is
// stored only if the version is still committed, its node live, and the
// setting on; otherwise it is discarded and the job skipped. A job
// cancelled while its version stays current, whose renderer did not answer,
// or whose put failed or ran out of time, goes back to pending. One the
// browser lost partway goes back to pending thumbAttempts - 1 times, then
// fails. ctx carries
// the commit's deadline.
func (h *Host) commitRender(ctx context.Context, job meta.ThumbJob, shot []byte, renderErr error, cancelled bool) error {
	unlock := h.locks.lock(job.Site)
	defer unlock()
	h.thumbs.setActive(nil)
	wanted, err := h.thumbWanted(ctx, job, false)
	if err != nil {
		return err
	}
	to, reason, ret := domain.ThumbDone, "", error(nil)
	switch {
	case !wanted:
		to = domain.ThumbSkipped
	case cancelled:
		to, ret = domain.ThumbPending, renderErr
	case errors.Is(renderErr, render.ErrInterrupted):
		if _, err := h.Meta.RetryThumb(ctx, job.Version, thumbAttempts, renderErr.Error(), h.now()); err != nil {
			return err
		}
		return renderErr
	case errors.Is(renderErr, domain.ErrUnavailable):
		to, ret = domain.ThumbPending, renderErr
	case renderErr != nil:
		to, reason = domain.ThumbFailed, renderErr.Error()
	default:
		if err := render.CheckPNG(shot); err != nil {
			to, reason = domain.ThumbFailed, err.Error()
		} else if err := h.putThumb(ctx, job, shot); err != nil {
			to, ret = domain.ThumbPending, err
		}
	}
	if _, err := h.Meta.MoveThumb(ctx, job.Version, domain.ThumbRendering, to, reason, h.now()); err != nil {
		return err
	}
	return ret
}

func (h *Host) putThumb(ctx context.Context, job meta.ThumbJob, shot []byte) error {
	ctx, cancel := context.WithTimeout(ctx, h.thumbCommit/2)
	defer cancel()
	return h.Blob.Put(ctx, thumbKey(job.Site, job.Version), shot, "image/png")
}

// thumbWanted reports whether job's thumbnail may be drawn and stored: its
// version committed, and current when current is set; the artifact live;
// thumbnails on (V18, V20). The caller holds the site lock.
func (h *Host) thumbWanted(ctx context.Context, job meta.ThumbJob, current bool) (bool, error) {
	chain, err := h.Meta.Chain(ctx, domain.NodeID(job.Site))
	if errors.Is(err, domain.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if chain[0].State != domain.StateLive || !domain.ThumbnailsOn(chain) {
		return false, nil
	}
	v, err := h.Meta.Version(ctx, job.Version)
	if errors.Is(err, domain.ErrNotFound) {
		return false, nil
	}
	if err != nil || v.State != domain.VersionCommitted {
		return false, err
	}
	if !current {
		return true, nil
	}
	s, err := h.Meta.Site(ctx, job.Site)
	if err != nil {
		return false, err
	}
	return s.Current == job.Version, nil
}

// Thumbnail opens the newest stored thumbnail of a site actor may read now
// (V21). No renderer configured, no access, thumbnails off, or none drawn
// yet are all ErrNotFound.
func (h *Host) Thumbnail(ctx context.Context, actor *domain.Principal, id domain.SiteID) (io.ReadCloser, error) {
	if h.Renderer == nil {
		return nil, domain.ErrNotFound
	}
	chain, err := h.artifact(ctx, id)
	if err != nil {
		return nil, err
	}
	if chain[0].State != domain.StateLive || !domain.Access(actor, chain, domain.NoGrant) || !domain.ThumbnailsOn(chain) {
		return nil, domain.ErrNotFound
	}
	ver, err := h.Meta.ThumbVersion(ctx, id)
	if err != nil {
		return nil, err
	}
	r, _, err := h.Blob.Get(ctx, thumbKey(id, ver))
	if errors.Is(err, blob.ErrNotFound) {
		return nil, domain.ErrNotFound
	}
	return r, err
}

// ThumbnailsShown reports which of ids have a thumbnail the endpoint serves
// now to a caller who may read them (V18, V21). The caller has checked
// access; with no renderer configured, none has.
func (h *Host) ThumbnailsShown(ctx context.Context, ids []domain.SiteID) (map[domain.SiteID]bool, error) {
	if h.Renderer == nil || len(ids) == 0 {
		return map[domain.SiteID]bool{}, nil
	}
	return h.Meta.ThumbsShown(ctx, ids)
}

// ThumbnailSites lists the sites whose thumbnail an admin can open now.
func (h *Host) ThumbnailSites(ctx context.Context) (map[domain.SiteID]bool, error) {
	out := map[domain.SiteID]bool{}
	if h.Renderer == nil {
		return out, nil
	}
	ids, err := h.Meta.ThumbSites(ctx)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		chain, err := h.Meta.Chain(ctx, domain.NodeID(id))
		if errors.Is(err, domain.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out[id] = chain[0].State == domain.StateLive && domain.ThumbnailsOn(chain)
	}
	return out, nil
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
