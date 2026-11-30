package meta

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/noomz/artifact-host/internal/domain"
)

// thumbsDB has user u and artifact s in u's Default project.
func thumbsDB(t *testing.T) (*DB, domain.NodeID) {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "thumbs.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ctx := context.Background()
	if err := db.CreateUser(ctx, "u", "Ada", []byte{1}); err != nil {
		t.Fatal(err)
	}
	if err := db.InsertArtifact(ctx, domain.Site{ID: "s", Owner: "u", Visibility: domain.VisPublic}, "", ""); err != nil {
		t.Fatal(err)
	}
	chain, err := db.Chain(ctx, "s")
	if err != nil {
		t.Fatal(err)
	}
	return db, chain[len(chain)-1].ID
}

func commit(t *testing.T, db *DB, ver domain.VersionID) {
	t.Helper()
	ctx := context.Background()
	now := time.Now()
	if err := db.BeginVersion(ctx, "s", ver, nil, now.Add(time.Minute), now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitVersion(ctx, "s", ver, Commit{Visibility: domain.VisPublic}, now); err != nil {
		t.Fatal(err)
	}
}

func claim(t *testing.T, db *DB) ThumbJob {
	t.Helper()
	j, ok, err := db.ClaimThumb(context.Background(), time.Now())
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	return j
}

func state(t *testing.T, db *DB, ver domain.VersionID) domain.ThumbState {
	t.Helper()
	j, err := db.ThumbJobOf(context.Background(), ver)
	if err != nil {
		t.Fatalf("job %s: %v", ver, err)
	}
	return j.State
}

func TestThumbJobsFollowTheCurrentVersion(t *testing.T) {
	db, _ := thumbsDB(t)
	ctx := context.Background()
	now := time.Now()
	if n, err := db.EnqueueThumbs(ctx, now); err != nil || n != 0 {
		t.Fatalf("site without a version: enqueued %d %v", n, err)
	}
	commit(t, db, "v1")
	if n, err := db.EnqueueThumbs(ctx, now); err != nil || n != 1 {
		t.Fatalf("enqueue %d %v", n, err)
	}
	if n, _ := db.EnqueueThumbs(ctx, now); n != 0 {
		t.Fatalf("second enqueue added %d", n)
	}
	if j := claim(t, db); j != (ThumbJob{Site: "s", Version: "v1", State: domain.ThumbRendering}) {
		t.Fatalf("claimed %+v", j)
	}
	if _, ok, _ := db.ClaimThumb(ctx, now); ok {
		t.Fatal("claimed a job twice")
	}
	if err := db.ResetRendering(ctx, now); err != nil {
		t.Fatal(err)
	}
	claim(t, db)
	if _, err := db.ThumbVersion(ctx, "s"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("thumbnail before done: %v", err)
	}
	if ok, err := db.MoveThumb(ctx, "v1", domain.ThumbRendering, domain.ThumbDone, "", now); err != nil || !ok {
		t.Fatalf("done %v %v", ok, err)
	}
	if _, err := db.MoveThumb(ctx, "v1", domain.ThumbDone, domain.ThumbPending, "", now); err == nil {
		t.Fatal("done to pending is not a legal move")
	}

	// A new version shows the old thumbnail until its own is done.
	commit(t, db, "v2")
	if n, _ := db.EnqueueThumbs(ctx, now); n != 1 {
		t.Fatalf("enqueue after republish added %d", n)
	}
	if v, err := db.ThumbVersion(ctx, "s"); err != nil || v != "v1" {
		t.Fatalf("thumbnail %q %v, want v1", v, err)
	}
	claim(t, db)
	if _, err := db.MoveThumb(ctx, "v2", domain.ThumbRendering, domain.ThumbDone, "", now); err != nil {
		t.Fatal(err)
	}
	if v, _ := db.ThumbVersion(ctx, "s"); v != "v2" {
		t.Fatalf("thumbnail %q, want v2", v)
	}
	if sites, err := db.ThumbSites(ctx); err != nil || !reflect.DeepEqual(sites, []domain.SiteID{"s"}) {
		t.Fatalf("thumb sites %v %v", sites, err)
	}

	// A pruned version takes its job with it.
	if ok, err := db.MarkVersionPruning(ctx, "v1", now); err != nil || !ok {
		t.Fatalf("pruning %v %v", ok, err)
	}
	if v, _ := db.ThumbVersion(ctx, "s"); v != "v2" {
		t.Fatalf("thumbnail %q after prune mark", v)
	}
	if err := db.DeleteVersion(ctx, "v1", domain.VersionPruning); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ThumbJobOf(ctx, "v1"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("job of deleted version: %v", err)
	}
}

func TestSetThumbnailsRequeuesSkippedCurrentJobs(t *testing.T) {
	db, project := thumbsDB(t)
	ctx := context.Background()
	now := time.Now()
	commit(t, db, "v1")
	if _, err := db.EnqueueThumbs(ctx, now); err != nil {
		t.Fatal(err)
	}
	claim(t, db)
	if _, err := db.MoveThumb(ctx, "v1", domain.ThumbRendering, domain.ThumbSkipped, "", now); err != nil {
		t.Fatal(err)
	}
	if err := db.SetThumbnails(ctx, project, domain.ThumbsOn, now); err != nil {
		t.Fatal(err)
	}
	if got := state(t, db, "v1"); got != domain.ThumbPending {
		t.Fatalf("after setting on: %s, want pending", got)
	}
	if n, _ := db.Node(ctx, project); n.Thumbnails != domain.ThumbsOn {
		t.Fatalf("setting %q", n.Thumbnails)
	}
	if _, err := db.BeginDelete(ctx, "s", true); err != nil {
		t.Fatal(err)
	}
	if err := db.SetThumbnails(ctx, "s", domain.ThumbsOff, now); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("setting on a deleting node: %v", err)
	}
	if err := db.SetThumbnails(ctx, "missing", domain.ThumbsOff, now); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("setting on a missing node: %v", err)
	}
}

func TestEnqueueSkipsDeletingArtifacts(t *testing.T) {
	db, _ := thumbsDB(t)
	ctx := context.Background()
	commit(t, db, "v1")
	if _, err := db.BeginDelete(ctx, "s", true); err != nil {
		t.Fatal(err)
	}
	if n, err := db.EnqueueThumbs(ctx, time.Now()); err != nil || n != 0 {
		t.Fatalf("enqueued %d %v for a deleting artifact", n, err)
	}
}

func TestRetryThumbFailsOnTheLastTry(t *testing.T) {
	db, _ := thumbsDB(t)
	ctx := context.Background()
	now := time.Now()
	commit(t, db, "v1")
	if _, err := db.EnqueueThumbs(ctx, now); err != nil {
		t.Fatal(err)
	}
	for try, want := range []domain.ThumbState{domain.ThumbPending, domain.ThumbPending, domain.ThumbFailed} {
		claim(t, db)
		got, err := db.RetryThumb(ctx, "v1", 3, "connection closed", now)
		if err != nil || got != want || state(t, db, "v1") != want {
			t.Fatalf("try %d: moved to %q (%v), stored %s, want %s", try+1, got, err, state(t, db, "v1"), want)
		}
	}
	if got, err := db.RetryThumb(ctx, "v1", 3, "x", now); err != nil || got != "" {
		t.Fatalf("retry of a failed job: %q %v", got, err)
	}
}
