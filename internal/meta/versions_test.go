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

func TestLegacyVersionsGetSeqInRowidOrder(t *testing.T) {
	path := legacyDB(t)
	execRaw(t, path, `ALTER TABLE sites ADD COLUMN name TEXT NOT NULL DEFAULT '';
 INSERT INTO sites (id, owner_id, team_id, visibility, current_version, name) VALUES ('s2','u',NULL,'owner','b','');
 CREATE TABLE versions (id TEXT PRIMARY KEY, site_id TEXT NOT NULL REFERENCES sites(id) ON DELETE CASCADE);
 INSERT INTO versions VALUES ('z','s'), ('b','s2'), ('v','s'), ('a','s');`)
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	vs, err := db.SiteVersions(ctx, "s")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, v := range vs {
		if v.State != domain.VersionCommitted || v.Bytes != nil {
			t.Fatalf("legacy row %+v: want committed with no inventory", v)
		}
		got = append(got, string(v.ID)+":"+string(rune('0'+v.Seq)))
	}
	if want := []string{"a:3", "v:2", "z:1"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("seq %v, want %v", got, want)
	}
	if done, pending, err := db.InventoryStatus(ctx); err != nil || done != 0 || pending != 4 {
		t.Fatalf("inventory %d done %d pending %v", done, pending, err)
	}
	now := time.Now()
	if err := db.BeginVersion(ctx, "s", "next", nil, now.Add(time.Minute), now); err != nil {
		t.Fatal(err)
	}
	if v, _ := db.Version(ctx, "next"); v.Seq != 4 {
		t.Fatalf("next seq %d, want 4", v.Seq)
	}
}

func TestSeqNeverRepeats(t *testing.T) {
	db := versionsDB(t)
	ctx := context.Background()
	now := time.Now()
	if err := db.BeginVersion(ctx, "s", "v1", nil, now.Add(time.Minute), now); err != nil {
		t.Fatal(err)
	}
	if err := db.BeginVersion(ctx, "s", "v2", nil, now.Add(time.Minute), now); err != nil {
		t.Fatal(err)
	}
	if ok, err := db.AbandonVersion(ctx, "v2", now); err != nil || !ok {
		t.Fatalf("abandon %v %v", ok, err)
	}
	if err := db.DeleteVersion(ctx, "v2", domain.VersionAbandoned); err != nil {
		t.Fatal(err)
	}
	if err := db.BeginVersion(ctx, "s", "v3", nil, now.Add(time.Minute), now); err != nil {
		t.Fatal(err)
	}
	if v, _ := db.Version(ctx, "v3"); v.Seq != 3 {
		t.Fatalf("seq after deleting the top row = %d, want 3", v.Seq)
	}
}

func TestVersionMovesFollowTheTable(t *testing.T) {
	db := versionsDB(t)
	ctx := context.Background()
	now := time.Now()
	if err := db.BeginVersion(ctx, "s", "v1", []domain.VersionFile{{Path: "index.html", Size: 3, ContentType: "text/html"}}, now.Add(time.Minute), now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitVersion(ctx, "s", "v1", Commit{Visibility: domain.VisPublic}, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitVersion(ctx, "s", "v1", Commit{Visibility: domain.VisPublic}, now); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("second commit: %v", err)
	}
	if err := db.DeleteVersion(ctx, "v1", domain.VersionCommitted); err == nil {
		t.Fatal("deleted a committed row")
	}
	if ok, err := db.MarkVersionPruning(ctx, "v1", now); err != nil || ok {
		t.Fatalf("marked the current version pruning: %v %v", ok, err)
	}
	if ok, err := db.AbandonVersion(ctx, "v1", now); err != nil || ok {
		t.Fatalf("abandoned a committed version: %v %v", ok, err)
	}
	if _, err := moveVersion(ctx, db.sql, "v1", domain.VersionCommitted, domain.VersionUploading, now, ""); err == nil {
		t.Fatal("moved committed back to uploading")
	}
	if v, _ := db.Version(ctx, "v1"); v.State != domain.VersionCommitted || v.Bytes == nil || *v.Bytes != 3 {
		t.Fatalf("v1 after refused moves: %+v", v)
	}

	if err := db.BeginVersion(ctx, "s", "v2", nil, now.Add(time.Minute), now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitVersion(ctx, "s", "v2", Commit{Visibility: domain.VisPublic}, now.Add(2*time.Minute)); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("commit after the lease ended: %v", err)
	}
	if ok, err := db.AbandonExpired(ctx, "v2", now); err != nil || ok {
		t.Fatalf("abandoned a live lease: %v %v", ok, err)
	}
	if ok, err := db.RenewLease(ctx, "v2", now.Add(time.Hour)); err != nil || !ok {
		t.Fatalf("renew: %v %v", ok, err)
	}
	if ok, err := db.AbandonExpired(ctx, "v2", now.Add(30*time.Minute)); err != nil || ok {
		t.Fatalf("abandoned a renewed lease: %v %v", ok, err)
	}
	if ok, err := db.AbandonExpired(ctx, "v2", now.Add(2*time.Hour)); err != nil || !ok {
		t.Fatalf("abandon expired: %v %v", ok, err)
	}
	if ok, err := db.RenewLease(ctx, "v2", now.Add(3*time.Hour)); err != nil || ok {
		t.Fatalf("renewed an abandoned version: %v %v", ok, err)
	}
}

func TestCanMove(t *testing.T) {
	states := []domain.VersionState{domain.VersionUploading, domain.VersionCommitted, domain.VersionPruning, domain.VersionAbandoned}
	legal := map[[2]domain.VersionState]bool{
		{domain.VersionUploading, domain.VersionCommitted}: true,
		{domain.VersionUploading, domain.VersionAbandoned}: true,
		{domain.VersionCommitted, domain.VersionPruning}:   true,
	}
	for _, from := range states {
		for _, to := range states {
			if got := domain.CanMove(from, to); got != legal[[2]domain.VersionState{from, to}] {
				t.Errorf("CanMove(%s, %s) = %v", from, to, got)
			}
		}
	}
}

func versionsDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "versions.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ctx := context.Background()
	if err := db.CreateUser(ctx, "u", "Ada", []byte{1}); err != nil {
		t.Fatal(err)
	}
	if err := db.InsertSite(ctx, domain.Site{ID: "s", Owner: "u", Visibility: domain.VisPublic}); err != nil {
		t.Fatal(err)
	}
	return db
}
