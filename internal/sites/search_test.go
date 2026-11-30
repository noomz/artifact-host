package sites

import (
	"context"
	"database/sql"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/noomz/artifact-host/internal/blob"
	"github.com/noomz/artifact-host/internal/domain"
	"github.com/noomz/artifact-host/internal/meta"
)

// V15, V23: an artifact published before the upgrade is found at once, its
// files only after the inventory backfill lists them, and each only once.
func TestSearchUntouchedLegacyArtifact(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = raw.Exec(`CREATE TABLE users (id TEXT PRIMARY KEY, name TEXT NOT NULL, token_hash BLOB NOT NULL UNIQUE);
CREATE TABLE sites (id TEXT PRIMARY KEY, owner_id TEXT NOT NULL REFERENCES users(id), team_id TEXT, visibility TEXT NOT NULL, current_version TEXT, name TEXT NOT NULL DEFAULT '');
CREATE TABLE versions (id TEXT PRIMARY KEY, site_id TEXT NOT NULL REFERENCES sites(id) ON DELETE CASCADE);
INSERT INTO users VALUES ('u', 'Ada', x'01');
INSERT INTO sites (id, owner_id, team_id, visibility, current_version, name) VALUES ('s', 'u', NULL, 'owner', 'v1', 'Old Home');
INSERT INTO versions VALUES ('v1', 's');`)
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
	ctx := context.Background()
	for _, key := range []string{"s/v1/index.html", "s/v1/a/app.js"} {
		if err := h.Blob.Put(ctx, key, []byte("x"), ""); err != nil {
			t.Fatal(err)
		}
	}
	found := func() []string {
		t.Helper()
		items, next, err := h.Search(ctx, domain.Principal{User: "u"}, SearchIn{})
		if err != nil || next != "" {
			t.Fatalf("search %v %q", err, next)
		}
		got := []string{}
		for _, it := range items {
			got = append(got, string(it.Kind)+":"+it.Path)
		}
		return got
	}
	if got, want := found(), []string{"project:Default", "artifact:Default/Old Home"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("before backfill %q, want %q", got, want)
	}
	for range 2 {
		if _, err := h.Backfill(ctx); err != nil {
			t.Fatal(err)
		}
		want := []string{"project:Default", "artifact:Default/Old Home", "file:Default/Old Home/a/app.js", "file:Default/Old Home/index.html"}
		if got := found(); !reflect.DeepEqual(got, want) {
			t.Fatalf("after backfill %q, want %q", got, want)
		}
	}
}
