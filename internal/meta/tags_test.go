package meta

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/noomz/artifact-host/internal/domain"
)

// commitFiles publishes ver of site s with one file per path.
func commitFiles(t *testing.T, db *DB, ver domain.VersionID, paths ...string) {
	t.Helper()
	ctx := context.Background()
	now := time.Now()
	var files []domain.VersionFile
	for _, p := range paths {
		files = append(files, domain.VersionFile{Path: p, Size: 1, ContentType: "text/html"})
	}
	if err := db.BeginVersion(ctx, "s", ver, files, now.Add(time.Minute), now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitVersion(ctx, "s", ver, Commit{Visibility: domain.VisPublic}, now); err != nil {
		t.Fatal(err)
	}
}

func wantTags(t *testing.T, what string, got []domain.Tag, err error, want ...domain.Tag) {
	t.Helper()
	if want == nil {
		want = []domain.Tag{}
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("%s: %v %v, want %v", what, got, err, want)
	}
}

func shownFileTags(t *testing.T, db *DB) map[string][]domain.Tag {
	t.Helper()
	_, files, err := db.Tags(context.Background(), []domain.NodeID{"s"})
	if err != nil {
		t.Fatal(err)
	}
	return files["s"]
}

func TestNodeTagLimitAndIdempotence(t *testing.T) {
	db := versionsDB(t)
	ctx := context.Background()
	for i := 0; i < domain.MaxTags; i++ {
		if _, err := db.AddNodeTag(ctx, "s", domain.Tag(fmt.Sprintf("t%02d", i))); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.AddNodeTag(ctx, "s", "one-too-many"); !errors.Is(err, ErrTooManyTags) || !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("21st tag: %v", err)
	}
	got, err := db.AddNodeTag(ctx, "s", "t00")
	if err != nil || len(got) != domain.MaxTags {
		t.Fatalf("re-adding a tag at the limit: %d tags, %v", len(got), err)
	}
	got, err = db.RemoveNodeTag(ctx, "s", "t00")
	if err != nil || len(got) != domain.MaxTags-1 {
		t.Fatalf("remove: %d tags, %v", len(got), err)
	}
	got, err = db.RemoveNodeTag(ctx, "s", "t00")
	if err != nil || len(got) != domain.MaxTags-1 {
		t.Fatalf("removing an absent tag: %d tags, %v", len(got), err)
	}
	if _, err := db.AddNodeTag(ctx, "missing", "x"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("tag on missing node: %v", err)
	}
}

func TestFileTagsFollowCurrentVersion(t *testing.T) {
	db := versionsDB(t)
	ctx := context.Background()
	if _, err := db.AddFileTag(ctx, "s", "index.html", "x"); !errors.Is(err, ErrNoSuchFile) || !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("tag on a site with no version: %v", err)
	}
	commitFiles(t, db, "v1", "index.html", "docs/รายงาน:1.html")
	got, err := db.AddFileTag(ctx, "s", "docs/รายงาน:1.html", "report")
	wantTags(t, "tag file", got, err, "report")
	got, err = db.AddFileTag(ctx, "s", "index.html", "home")
	wantTags(t, "tag index", got, err, "home")
	if _, err := db.AddFileTag(ctx, "s", "missing.html", "x"); !errors.Is(err, ErrNoSuchFile) {
		t.Fatalf("tag on missing path: %v", err)
	}

	commitFiles(t, db, "v2", "index.html")
	if shown := shownFileTags(t, db); !reflect.DeepEqual(shown, map[string][]domain.Tag{"index.html": {"home"}}) {
		t.Fatalf("after republish without the file: %v", shown)
	}
	if _, err := db.AddFileTag(ctx, "s", "docs/รายงาน:1.html", "more"); !errors.Is(err, ErrNoSuchFile) {
		t.Fatalf("tag on a path the current version lacks: %v", err)
	}
	commitFiles(t, db, "v3", "index.html", "docs/รายงาน:1.html")
	if shown := shownFileTags(t, db); !reflect.DeepEqual(shown, map[string][]domain.Tag{"index.html": {"home"}, "docs/รายงาน:1.html": {"report"}}) {
		t.Fatalf("after the file returns: %v", shown)
	}

	commitFiles(t, db, "v4", "index.html")
	got, err = db.RemoveFileTag(ctx, "s", "docs/รายงาน:1.html", "report")
	wantTags(t, "remove a hidden tag", got, err)
	commitFiles(t, db, "v5", "index.html", "docs/รายงาน:1.html")
	if shown := shownFileTags(t, db); len(shown["docs/รายงาน:1.html"]) != 0 {
		t.Fatalf("removed hidden tag came back: %v", shown)
	}

	// V15: until the current version's inventory is done, file tags are
	// refused and none show.
	if _, err := db.sql.Exec(`UPDATE versions SET bytes = NULL WHERE id = 'v5'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.AddFileTag(ctx, "s", "index.html", "y"); !errors.Is(err, ErrInventoryPending) || !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("tag while inventory pending: %v", err)
	}
	if shown := shownFileTags(t, db); len(shown) != 0 {
		t.Fatalf("tags shown while inventory pending: %v", shown)
	}
}

func TestFileTagLimit(t *testing.T) {
	db := versionsDB(t)
	ctx := context.Background()
	commitFiles(t, db, "v1", "index.html", "b.html")
	for i := 0; i < domain.MaxTags; i++ {
		if _, err := db.AddFileTag(ctx, "s", "index.html", domain.Tag(fmt.Sprintf("t%02d", i))); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.AddFileTag(ctx, "s", "index.html", "x"); !errors.Is(err, ErrTooManyTags) {
		t.Fatalf("21st file tag: %v", err)
	}
	if _, err := db.AddFileTag(ctx, "s", "b.html", "x"); err != nil {
		t.Fatalf("the limit is per file: %v", err)
	}
	if _, err := db.AddNodeTag(ctx, "s", "x"); err != nil {
		t.Fatalf("file tags do not count against the node: %v", err)
	}
}

func TestTagsOnDeletingAndDeletedNodes(t *testing.T) {
	db := versionsDB(t)
	ctx := context.Background()
	commitFiles(t, db, "v1", "index.html")
	project, err := db.CreateProject(ctx, domain.UserOwner("u"), "Work", domain.VisInherit, "")
	if err != nil {
		t.Fatal(err)
	}
	folder, err := db.CreateFolder(ctx, project.ID, "Docs", domain.VisInherit, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []domain.NodeID{project.ID, folder.ID, "s"} {
		if _, err := db.AddNodeTag(ctx, id, "keep"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.AddFileTag(ctx, "s", "index.html", "keep"); err != nil {
		t.Fatal(err)
	}

	if _, err := db.BeginDelete(ctx, folder.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := db.AddNodeTag(ctx, folder.ID, "late"); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("tag on deleting folder: %v", err)
	}
	if _, err := db.RemoveNodeTag(ctx, folder.ID, "keep"); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("untag on deleting folder: %v", err)
	}

	if err := db.DeleteSite(ctx, "s"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.BeginDelete(ctx, project.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteContainers(ctx, project.ID); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`SELECT count(*) FROM node_tags`, `SELECT count(*) FROM file_tags`} {
		var n int
		if err := db.sql.QueryRow(q).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s = %d %v after deletes", q, n, err)
		}
	}
}
