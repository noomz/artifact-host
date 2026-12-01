package meta

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/noomz/artifact-host/internal/domain"
)

// A DB at the schema before version titles keeps its versions, which gain an
// empty title and digest until the backfill fills them.
func TestMigrationAddsVersionSummary(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pre.db")
	before := 0
	for before < len(migrations) && migrations[before].id < 80 {
		before++
	}
	if err := openWith(t, path, migrations[:before]); err != nil {
		t.Fatal(err)
	}
	execRaw(t, path, `INSERT INTO users VALUES ('u', 'Ada', x'01');
INSERT INTO sites (id, owner_id, visibility, current_version) VALUES ('s', 'u', 'public', 'v');
INSERT INTO versions (id, site_id, seq, state, bytes, created_at, state_at) VALUES ('v', 's', 1, 'committed', 3, 100, 100);`)
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	sites, err := db.AdminSites(ctx)
	if err != nil || len(sites) != 1 {
		t.Fatalf("admin sites %+v %v", sites, err)
	}
	if s := sites[0]; s.OwnerName != "Ada" || s.Title != "" || s.Digest != "" || s.Bytes != 3 || s.Updated.Unix() != 100 {
		t.Fatalf("migrated site %+v", s)
	}
	pending, err := db.PendingSummary(ctx)
	if err != nil || len(pending) != 1 || pending[0].ID != "v" {
		t.Fatalf("pending summary %+v %v", pending, err)
	}
	if err := db.RecordSummary(ctx, "v", "Home", "abc"); err != nil {
		t.Fatal(err)
	}
	// A second record does not overwrite the first.
	if err := db.RecordSummary(ctx, "v", "Other", "def"); err != nil {
		t.Fatal(err)
	}
	if sites, _ := db.AdminSites(ctx); sites[0].Title != "Home" || sites[0].Digest != "abc" {
		t.Fatalf("after record %+v", sites[0])
	}
	if pending, _ := db.PendingSummary(ctx); len(pending) != 0 {
		t.Fatalf("still pending %+v", pending)
	}
}

// AdminSites gives one row per site whatever its version count, with its
// newest committed versions, and a site with no current version too.
func TestAdminSitesOneRowPerSite(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "admin.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	must(t, db.CreateUser(ctx, "u", "Ada", []byte{1}))
	must(t, db.InsertSite(ctx, domain.Site{ID: "s", Owner: "u", Visibility: domain.VisPublic}))
	must(t, db.InsertSite(ctx, domain.Site{ID: "empty", Owner: "u", Visibility: domain.VisOwner}))
	now := time.Unix(1000, 0)
	var last domain.VersionID
	for i := 0; i < 7; i++ {
		ver := domain.VersionID("v" + string(rune('0'+i)))
		c := Content{Files: []domain.VersionFile{{Path: "index.html", Size: int64(i + 1), ContentType: "text/html"}}, Title: "t", Digest: "d"}
		must(t, db.AdmitVersion(ctx, "s", ver, c, now.Add(time.Minute), now, Admission{Owner: domain.UserOwner("u")}))
		must(t, db.CommitVersion(ctx, "s", ver, Commit{Visibility: domain.VisPublic}, now))
		last = ver
		now = now.Add(time.Second)
	}
	sites, err := db.AdminSites(ctx)
	if err != nil || len(sites) != 2 {
		t.Fatalf("admin sites %+v %v", sites, err)
	}
	empty, s := sites[0], sites[1]
	if empty.ID != "empty" || empty.Current != "" || !empty.Updated.IsZero() || empty.Versions != nil {
		t.Fatalf("site without a version %+v", empty)
	}
	if s.Current != last || s.Title != "t" || s.Digest != "d" || s.Bytes != 7 || s.Stored != 28 {
		t.Fatalf("site %+v", s)
	}
	if len(s.Versions) != adminVersions || s.Versions[0].ID != last || s.Versions[0].Seq != 7 || s.Versions[4].Seq != 3 {
		t.Fatalf("versions %+v", s.Versions)
	}
}
