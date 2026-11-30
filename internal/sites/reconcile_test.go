package sites

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/noomz/artifact-host/internal/blob"
	"github.com/noomz/artifact-host/internal/domain"
	"github.com/noomz/artifact-host/internal/meta"
)

func TestLifecycleExpiredLeaseWithLatePut(t *testing.T) {
	h, actor := setup(t)
	clk := withClock(h)
	ctx := context.Background()
	site, live := publishN(t, h, actor, "", 1)
	// A process died mid-upload: row uploading, one file stored.
	ver := domain.VersionID("dead")
	if err := h.Meta.BeginVersion(ctx, site, ver, nil, clk.now().Add(time.Minute), clk.now()); err != nil {
		t.Fatal(err)
	}
	if err := h.Blob.Put(ctx, objectKey(site, ver, "index.html"), []byte("x"), ""); err != nil {
		t.Fatal(err)
	}
	if err := h.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if v, _ := h.Meta.Version(ctx, ver); v.State != domain.VersionUploading {
		t.Fatalf("live lease reconciled: %+v", v)
	}
	clk.advance(2 * time.Minute)
	if err := h.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if v, _ := h.Meta.Version(ctx, ver); v.State != domain.VersionAbandoned || len(objects(t, h, objectKey(site, ver, ""))) != 0 {
		t.Fatalf("expired upload not abandoned and deleted: %+v", v)
	}
	// A put that was in flight lands after the delete.
	if err := h.Blob.Put(ctx, objectKey(site, ver, "late.html"), []byte("x"), ""); err != nil {
		t.Fatal(err)
	}
	clk.advance(30 * time.Minute)
	if err := h.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Meta.Version(ctx, ver); err != nil {
		t.Fatalf("abandoned row removed before its hour: %v", err)
	}
	clk.advance(31 * time.Minute)
	if err := h.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Meta.Version(ctx, ver); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("abandoned row after an hour: %v", err)
	}
	if keys := objects(t, h, objectKey(site, ver, "")); len(keys) != 0 {
		t.Fatalf("late put survived: %v", keys)
	}
	if current(t, h, site) != live || len(objects(t, h, objectKey(site, live, ""))) != 3 {
		t.Fatal("reconcile touched the live version")
	}
}

func TestLifecyclePruneOffKeepsEveryVersion(t *testing.T) {
	h, actor := setup(t)
	site, _ := publishN(t, h, actor, "", 7)
	if err := h.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if ids := committedIDs(t, h, site); len(ids) != 7 {
		t.Fatalf("prune off kept %d versions", len(ids))
	}
}

func TestLifecycleFailedPruneDeleteKeepsRowCounted(t *testing.T) {
	h, actor := setup(t)
	h.Retention = Retention{Keep: 1, Prune: true}
	ctx := context.Background()
	site, old := publishN(t, h, actor, "", 1)
	stored := h.Blob
	h.Blob = failingDelete{stored}
	_, last := publishN(t, h, actor, site, 1)
	v, err := h.Meta.Version(ctx, old)
	if err != nil || v.State != domain.VersionPruning || v.Bytes == nil || *v.Bytes == 0 {
		t.Fatalf("old version after failed delete: %+v %v", v, err)
	}
	h.Blob = stored
	if err := h.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if ids := committedIDs(t, h, site); len(ids) != 1 || ids[0] != last {
		t.Fatalf("after reconcile kept %v", ids)
	}
}

func TestLifecycleKillMidPruneFinishes(t *testing.T) {
	h, actor := setup(t)
	ctx := context.Background()
	site, last := publishN(t, h, actor, "", 3)
	// Prune marked them, then the process died before any S3 delete.
	marked, err := h.Meta.MarkPruning(ctx, site, 1, time.Now())
	if err != nil || len(marked) != 2 {
		t.Fatalf("marked %v %v", marked, err)
	}
	if err := h.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if ids := committedIDs(t, h, site); len(ids) != 1 || ids[0] != last {
		t.Fatalf("kept %v", ids)
	}
}

func TestLifecycleLegacyBackfill(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	// The last schema before version states: v0 is a failed upload with no
	// files, v1 is live, v2 an older upload whose files remain.
	_, err = raw.Exec(`CREATE TABLE users (id TEXT PRIMARY KEY, name TEXT NOT NULL, token_hash BLOB NOT NULL UNIQUE);
CREATE TABLE sites (id TEXT PRIMARY KEY, owner_id TEXT NOT NULL REFERENCES users(id), team_id TEXT, visibility TEXT NOT NULL, current_version TEXT, name TEXT NOT NULL DEFAULT '');
CREATE TABLE versions (id TEXT PRIMARY KEY, site_id TEXT NOT NULL REFERENCES sites(id) ON DELETE CASCADE);
INSERT INTO users VALUES ('u', 'Ada', x'01');
INSERT INTO sites (id, owner_id, team_id, visibility, current_version, name) VALUES ('s', 'u', NULL, 'public', 'v1', '');
INSERT INTO versions VALUES ('v2', 's'), ('v0', 's'), ('v1', 's');`)
	raw.Close()
	if err != nil {
		t.Fatal(err)
	}
	db, err := meta.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	h := New(db, testDataDB(t), blob.NewMemory())
	h.Retention = Retention{Keep: 1, Prune: true}
	ctx := context.Background()
	for key, body := range map[string]string{"s/v1/index.html": "live!", "s/v1/a/app.js": "1", "s/v2/index.html": "old"} {
		if err := h.Blob.Put(ctx, key, []byte(body), ""); err != nil {
			t.Fatal(err)
		}
	}
	// Prune waits for the inventory, so the empty v0 cannot take a slot.
	if marked, err := h.Meta.MarkPruning(ctx, "s", 1, time.Now()); err != nil || len(marked) != 0 {
		t.Fatalf("pruned before backfill: %v %v", marked, err)
	}
	status, err := h.Backfill(ctx)
	if err != nil || status != (BackfillStatus{Done: 2, Pending: 0}) {
		t.Fatalf("backfill %+v %v", status, err)
	}
	if _, err := h.Meta.Version(ctx, "v0"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("empty legacy version kept: %v", err)
	}
	v1, _ := h.Meta.Version(ctx, "v1")
	files, _ := h.Meta.VersionFiles(ctx, "v1")
	if v1.Bytes == nil || *v1.Bytes != 6 || len(files) != 2 || files[0] != (domain.VersionFile{Path: "a/app.js", Size: 1, ContentType: "text/javascript; charset=utf-8"}) {
		t.Fatalf("v1 inventory %+v %+v", v1, files)
	}
	if again, err := h.Backfill(ctx); err != nil || again != status {
		t.Fatalf("rerun %+v %v", again, err)
	}
	if err := h.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if ids := committedIDs(t, h, "s"); len(ids) != 1 || ids[0] != "v1" {
		t.Fatalf("after backfill and prune kept %v", ids)
	}
	out, err := h.Publish(ctx, domain.Principal{User: "u"}, PublishIn{Site: "s", Files: html()})
	if err != nil {
		t.Fatal(err)
	}
	if vs := versions(t, h, "s"); vs[0].ID != out.Version || vs[0].Seq != 4 {
		t.Fatalf("new version after legacy rows: %+v", vs[0])
	}
}
