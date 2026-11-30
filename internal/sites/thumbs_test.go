package sites

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"testing"
	"time"

	"github.com/noomz/artifact-host/internal/domain"
	"github.com/noomz/artifact-host/internal/render"
)

// fakeRenderer reads the page's index through open, then waits for release
// when it is set. It ignores cancellation, so a result can arrive after the
// version is gone.
type fakeRenderer struct {
	started chan string // the index body each render read
	release chan struct{}
	err     error
}

func (f *fakeRenderer) Render(ctx context.Context, _ domain.SiteID, open render.OpenFunc) ([]byte, render.Report, error) {
	r, _, err := open(ctx, "/")
	if err != nil {
		return nil, render.Report{}, err
	}
	body, _ := io.ReadAll(r)
	r.Close()
	if f.started != nil {
		f.started <- string(body)
	}
	if f.release != nil {
		<-f.release
	}
	if f.err != nil {
		return nil, render.Report{}, f.err
	}
	return testPNG(), render.Report{}, nil
}

func testPNG() []byte {
	var buf bytes.Buffer
	_ = png.Encode(&buf, image.NewGray(image.Rect(0, 0, 4, 4)))
	return buf.Bytes()
}

func page(body string) []domain.File {
	return []domain.File{{Path: "index.html", Body: []byte(body)}}
}

func thumbObjects(t *testing.T, h *Host, site domain.SiteID) int {
	t.Helper()
	objs, err := h.Blob.List(context.Background(), string(site)+"/_thumb/")
	if err != nil {
		t.Fatal(err)
	}
	return len(objs)
}

func jobState(t *testing.T, h *Host, ver domain.VersionID) domain.ThumbState {
	t.Helper()
	j, err := h.Meta.ThumbJobOf(context.Background(), ver)
	if errors.Is(err, domain.ErrNotFound) {
		return "gone"
	}
	if err != nil {
		t.Fatal(err)
	}
	return j.State
}

func TestThumbnailDrawnFromPinnedVersionAndServed(t *testing.T) {
	h, ada := setup(t)
	ctx := context.Background()
	f := &fakeRenderer{started: make(chan string, 1), release: make(chan struct{})}
	h.Renderer = f
	v1, err := h.Publish(ctx, ada, PublishIn{Visibility: domain.VisOwner, Files: page("one")})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := h.thumbOnce(ctx); done <- err }()
	if got := <-f.started; got != "one" {
		t.Fatalf("render read %q", got)
	}
	// A republish while v1 renders does not change what the job draws.
	v2, err := h.Publish(ctx, ada, PublishIn{Site: v1.Site, Files: page("two")})
	if err != nil {
		t.Fatal(err)
	}
	close(f.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if s := jobState(t, h, v1.Version); s != domain.ThumbDone {
		t.Fatalf("v1 job %s, want done", s)
	}
	r, err := h.Thumbnail(ctx, &ada, v1.Site)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(r)
	r.Close()
	if !bytes.Equal(got, testPNG()) {
		t.Fatal("thumbnail is not the rendered PNG")
	}
	for name, p := range map[string]*domain.Principal{"anonymous": nil, "another user": {User: "user2"}} {
		if _, err := h.Thumbnail(ctx, p, v1.Site); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("%s: err %v, want ErrNotFound", name, err)
		}
	}
	f.started, f.release = nil, nil
	if worked, err := h.thumbOnce(ctx); err != nil || !worked {
		t.Fatalf("second job: %v %v", worked, err)
	}
	if s := jobState(t, h, v2.Version); s != domain.ThumbDone {
		t.Fatalf("v2 job %s, want done", s)
	}
}

// V20: delete cancels the job and takes the site lock; a result that comes
// back afterwards is discarded and leaves no PNG.
func TestLateThumbnailAfterDeleteIsDiscarded(t *testing.T) {
	h, ada := setup(t)
	ctx := context.Background()
	f := &fakeRenderer{started: make(chan string, 1), release: make(chan struct{})}
	h.Renderer = f
	out, err := h.Publish(ctx, ada, PublishIn{Visibility: domain.VisPublic, Files: page("x")})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := h.thumbOnce(ctx); done <- err }()
	<-f.started
	deleted := make(chan error, 1)
	go func() { deleted <- h.DeleteSite(ctx, out.Site) }()
	select {
	case err := <-deleted:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("delete waited on the renderer")
	}
	close(f.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if n := thumbObjects(t, h, out.Site); n != 0 {
		t.Fatalf("%d thumbnail objects after delete", n)
	}
	if s := jobState(t, h, out.Version); s != "gone" {
		t.Fatalf("job %s after delete", s)
	}
}

func TestLateThumbnailAfterPruneIsDiscarded(t *testing.T) {
	h, ada := setup(t)
	ctx := context.Background()
	h.Retention = Retention{Keep: 1, Prune: true}
	f := &fakeRenderer{started: make(chan string, 1), release: make(chan struct{})}
	h.Renderer = f
	v1, err := h.Publish(ctx, ada, PublishIn{Visibility: domain.VisPublic, Files: page("one")})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := h.thumbOnce(ctx); done <- err }()
	<-f.started
	// Promotion of v2 prunes v1 while its job renders.
	if _, err := h.Publish(ctx, ada, PublishIn{Site: v1.Site, Files: page("two")}); err != nil {
		t.Fatal(err)
	}
	close(f.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if n := thumbObjects(t, h, v1.Site); n != 0 {
		t.Fatalf("%d thumbnail objects for a pruned version", n)
	}
	if s := jobState(t, h, v1.Version); s != "gone" {
		t.Fatalf("pruned version's job %s", s)
	}
}

func TestThumbnailsOffSkipsAndHides(t *testing.T) {
	h, ada := setup(t)
	ctx := context.Background()
	h.Renderer = &fakeRenderer{}
	out, err := h.Publish(ctx, ada, PublishIn{Visibility: domain.VisOwner, Files: page("x")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.thumbOnce(ctx); err != nil {
		t.Fatal(err)
	}
	chain, err := h.Meta.Chain(ctx, domain.NodeID(out.Site))
	if err != nil {
		t.Fatal(err)
	}
	project := chain[len(chain)-1].ID
	if err := h.SetThumbnails(ctx, ada, project, domain.KindProject, domain.ThumbsOff); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Thumbnail(ctx, &ada, out.Site); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("off: err %v, want ErrNotFound", err)
	}
	if shown, _ := h.ThumbnailSites(ctx); shown[out.Site] {
		t.Fatal("admin list shows a thumbnail that is off")
	}
	// A new version is not drawn while off.
	v2, err := h.Publish(ctx, ada, PublishIn{Site: out.Site, Files: page("y")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.thumbOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if s := jobState(t, h, v2.Version); s != domain.ThumbSkipped {
		t.Fatalf("job while off %s, want skipped", s)
	}
	// On again: the old thumbnail shows, and the skipped job is redrawn.
	if err := h.SetThumbnails(ctx, ada, project, domain.KindProject, domain.ThumbsInherit); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Thumbnail(ctx, &ada, out.Site); err != nil {
		t.Fatalf("on: %v", err)
	}
	if _, err := h.thumbOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if s := jobState(t, h, v2.Version); s != domain.ThumbDone {
		t.Fatalf("job after on %s, want done", s)
	}
}

func TestRendererDownRequeuesAndFailureIsFinal(t *testing.T) {
	h, ada := setup(t)
	ctx := context.Background()
	f := &fakeRenderer{err: domain.ErrUnavailable}
	h.Renderer = f
	out, err := h.Publish(ctx, ada, PublishIn{Visibility: domain.VisPublic, Files: page("x")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.thumbOnce(ctx); !errors.Is(err, domain.ErrUnavailable) {
		t.Fatalf("err %v, want ErrUnavailable", err)
	}
	if s := jobState(t, h, out.Version); s != domain.ThumbPending {
		t.Fatalf("job %s after renderer down, want pending", s)
	}
	f.err = errors.New("render: page crashed")
	if _, err := h.thumbOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if s := jobState(t, h, out.Version); s != domain.ThumbFailed {
		t.Fatalf("job %s after a crash, want failed", s)
	}
	if worked, err := h.thumbOnce(ctx); worked || err != nil {
		t.Fatalf("failed job retried: %v %v", worked, err)
	}
}

func TestCancelledThumbnailGoesBackToPending(t *testing.T) {
	h, ada := setup(t)
	f := &fakeRenderer{started: make(chan string, 1), release: make(chan struct{})}
	h.Renderer = f
	out, err := h.Publish(context.Background(), ada, PublishIn{Visibility: domain.VisPublic, Files: page("x")})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := h.thumbOnce(ctx); done <- err }()
	<-f.started
	cancel()
	close(f.release)
	<-done
	if s := jobState(t, h, out.Version); s != domain.ThumbPending {
		t.Fatalf("job %s after shutdown, want pending", s)
	}
	if n := thumbObjects(t, h, out.Site); n != 0 {
		t.Fatalf("%d thumbnail objects from a cancelled job", n)
	}
}

// V18: publish neither fails nor waits while the renderer is busy, and with
// no renderer there are no thumbnails.
func TestPublishNeverWaitsOnRenderer(t *testing.T) {
	h, ada := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	f := &fakeRenderer{started: make(chan string, 1), release: make(chan struct{})}
	h.Renderer = f
	worker := make(chan struct{})
	go func() { h.RunThumbs(ctx); close(worker) }()
	defer func() { cancel(); close(f.release); <-worker }()
	first, err := h.Publish(ctx, ada, PublishIn{Visibility: domain.VisPublic, Files: page("x")})
	if err != nil {
		t.Fatal(err)
	}
	<-f.started
	start := time.Now()
	for i := 0; i < 3; i++ {
		if _, err := h.Publish(ctx, ada, PublishIn{Site: first.Site, Files: page("y")}); err != nil {
			t.Fatal(err)
		}
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("3 publishes took %v while the renderer was busy", d)
	}
}

func TestNoRendererHidesThumbnails(t *testing.T) {
	h, ada := setup(t)
	ctx := context.Background()
	h.Renderer = &fakeRenderer{}
	out, err := h.Publish(ctx, ada, PublishIn{Visibility: domain.VisPublic, Files: page("x")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.thumbOnce(ctx); err != nil {
		t.Fatal(err)
	}
	h.Renderer = nil
	if _, err := h.Thumbnail(ctx, &ada, out.Site); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("err %v, want ErrNotFound with no renderer", err)
	}
}

// V20: a stalled S3 put gives up at the commit's deadline, so the site lock
// it holds frees and a same-site publish goes through; the job is pending.
func TestStalledThumbnailPutReleasesTheSiteLock(t *testing.T) {
	h, ada := setup(t)
	ctx := context.Background()
	h.thumbCommit = 200 * time.Millisecond
	h.Renderer = &fakeRenderer{}
	out, err := h.Publish(ctx, ada, PublishIn{Visibility: domain.VisPublic, Files: page("x")})
	if err != nil {
		t.Fatal(err)
	}
	stalled := gate(h.Blob) // never released: the put waits for its deadline
	h.Blob = stalled
	done := make(chan error, 1)
	go func() { _, err := h.thumbOnce(ctx); done <- err }()
	<-stalled.started
	published := make(chan error, 1)
	go func() {
		_, err := h.Publish(ctx, ada, PublishIn{Site: out.Site, Files: page("y")})
		published <- err
	}()
	select {
	case err := <-published:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("publish blocked behind a stalled thumbnail put")
	}
	if err := <-done; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("worker err %v, want the put's deadline", err)
	}
	if s := jobState(t, h, out.Version); s != domain.ThumbPending {
		t.Fatalf("job %s after a stalled put, want pending", s)
	}
}

// A job a failed loop left in rendering, after its claim, is drawn by the
// next loop rather than stuck until restart.
func TestJobLeftRenderingIsDrawnByTheNextLoop(t *testing.T) {
	h, ada := setup(t)
	ctx := context.Background()
	h.Renderer = &fakeRenderer{}
	out, err := h.Publish(ctx, ada, PublishIn{Visibility: domain.VisPublic, Files: page("x")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Meta.EnqueueThumbs(ctx, h.now()); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := h.Meta.ClaimThumb(ctx, h.now()); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if worked, err := h.thumbOnce(ctx); err != nil || !worked {
		t.Fatalf("next loop: %v %v", worked, err)
	}
	if s := jobState(t, h, out.Version); s != domain.ThumbDone {
		t.Fatalf("job %s, want done", s)
	}
}

// A sidecar that is down costs a job nothing; a browser lost partway, which
// a page can cause every time, fails the job on its third try.
func TestInterruptedRenderFailsAfterThreeTries(t *testing.T) {
	h, ada := setup(t)
	ctx := context.Background()
	f := &fakeRenderer{err: domain.ErrUnavailable}
	h.Renderer = f
	out, err := h.Publish(ctx, ada, PublishIn{Visibility: domain.VisPublic, Files: page("x")})
	if err != nil {
		t.Fatal(err)
	}
	for range 5 {
		if _, err := h.thumbOnce(ctx); !errors.Is(err, domain.ErrUnavailable) {
			t.Fatalf("err %v", err)
		}
	}
	f.err = fmt.Errorf("%w: devtools connection closed", render.ErrInterrupted)
	for try := 1; try <= thumbAttempts; try++ {
		if _, err := h.thumbOnce(ctx); !errors.Is(err, render.ErrInterrupted) {
			t.Fatalf("try %d: err %v", try, err)
		}
		want := domain.ThumbPending
		if try == thumbAttempts {
			want = domain.ThumbFailed
		}
		if s := jobState(t, h, out.Version); s != want {
			t.Fatalf("after try %d: %s, want %s", try, s, want)
		}
	}
	if worked, err := h.thumbOnce(ctx); worked || err != nil {
		t.Fatalf("failed job retried: %v %v", worked, err)
	}
}

// V18: moving an artifact, or a folder holding one, out from under an
// ancestor with thumbnails off redraws what was skipped.
func TestMoveOutOfAnOffFolderRequeuesSkippedJobs(t *testing.T) {
	h, ada := setup(t)
	ctx := context.Background()
	h.Renderer = &fakeRenderer{}
	work := mustProject(t, h, ada, "Work")
	off := mustFolder(t, h, ada, work.ID, "", "Off")
	inner := mustFolder(t, h, ada, work.ID, off.ID, "Inner")
	if err := h.SetThumbnails(ctx, ada, off.ID, domain.KindFolder, domain.ThumbsOff); err != nil {
		t.Fatal(err)
	}
	art, err := h.Publish(ctx, ada, PublishIn{Visibility: domain.VisOwner, Project: work.ID, Folder: off.ID, Files: page("a")})
	if err != nil {
		t.Fatal(err)
	}
	nested, err := h.Publish(ctx, ada, PublishIn{Visibility: domain.VisOwner, Project: work.ID, Folder: inner.ID, Files: page("b")})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := h.thumbOnce(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for _, v := range []domain.VersionID{art.Version, nested.Version} {
		if s := jobState(t, h, v); s != domain.ThumbSkipped {
			t.Fatalf("job under an off folder %s, want skipped", s)
		}
	}
	if err := h.Move(ctx, ada, domain.NodeID(art.Site), domain.KindArtifact, work.ID); err != nil {
		t.Fatal(err)
	}
	if err := h.Move(ctx, ada, inner.ID, domain.KindFolder, work.ID); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if worked, err := h.thumbOnce(ctx); err != nil || !worked {
			t.Fatalf("after move: %v %v", worked, err)
		}
	}
	for _, v := range []domain.VersionID{art.Version, nested.Version} {
		if s := jobState(t, h, v); s != domain.ThumbDone {
			t.Fatalf("job after the move %s, want done", s)
		}
	}
}
