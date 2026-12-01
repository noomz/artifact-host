package sites

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noomz/artifact-host/internal/blob"
	"github.com/noomz/artifact-host/internal/domain"
	"github.com/noomz/artifact-host/internal/meta"
)

func currentOf(t *testing.T, h *Host, site domain.SiteID) meta.AdminSite {
	t.Helper()
	all, err := h.Meta.AdminSites(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range all {
		if s.ID == site {
			return s
		}
	}
	t.Fatalf("no site %s in %+v", site, all)
	return meta.AdminSite{}
}

func TestPageTitle(t *testing.T) {
	for page, want := range map[string]string{
		"<html><head><title>Tom &amp; Jerry\n   show</title></head>": "Tom & Jerry show",
		"<TITLE lang=en> &lt;hi&gt; &#x41; </TITLE>":                 "<hi> A",
		"<h1>no title</h1>":                               "",
		"<titlex>not it</titlex><title>it</title>":        "it",
		"<title>" + strings.Repeat("ก", 250) + "</title>": strings.Repeat("ก", maxTitle),
	} {
		if got := pageTitle([]byte(page)); got != want {
			t.Errorf("pageTitle(%.40q) = %q, want %q", page, got, want)
		}
	}
}

func TestPublishStoresTitleAndDigest(t *testing.T) {
	h, ada := setup(t)
	ctx := context.Background()
	titled, err := h.Publish(ctx, ada, PublishIn{Files: []domain.File{{Path: "index.html", Body: []byte("<title>Q3 &amp; Q4\n plan</title>")}}})
	if err != nil {
		t.Fatal(err)
	}
	if s := currentOf(t, h, titled.Site); s.Title != "Q3 & Q4 plan" || len(s.Digest) != 64 {
		t.Fatalf("titled %+v", s)
	}
	bare, err := h.Publish(ctx, ada, PublishIn{Files: html()})
	if err != nil {
		t.Fatal(err)
	}
	if s := currentOf(t, h, bare.Site); s.Title != "" || len(s.Digest) != 64 {
		t.Fatalf("no title %+v", s)
	}
}

func TestDigestFollowsFileSet(t *testing.T) {
	a := []domain.File{{Path: "index.html", Body: []byte("hi")}, {Path: "a/app.js", Body: []byte("1")}}
	reordered := []domain.File{a[1], a[0]}
	otherBytes := []domain.File{a[0], {Path: "a/app.js", Body: []byte("2")}}
	otherPath := []domain.File{a[0], {Path: "a/b.js", Body: []byte("1")}}
	fewer := a[:1]
	d := versionContent(a).Digest
	if versionContent(reordered).Digest != d {
		t.Error("same files in another order gave another digest")
	}
	for name, fs := range map[string][]domain.File{"bytes": otherBytes, "path": otherPath, "fewer": fewer} {
		if versionContent(fs).Digest == d {
			t.Errorf("different %s gave the same digest", name)
		}
	}

	h, ada := setup(t)
	ctx := context.Background()
	one, err := h.Publish(ctx, ada, PublishIn{Files: a})
	if err != nil {
		t.Fatal(err)
	}
	two, err := h.Publish(ctx, ada, PublishIn{Files: reordered})
	if err != nil {
		t.Fatal(err)
	}
	three, err := h.Publish(ctx, ada, PublishIn{Files: otherBytes})
	if err != nil {
		t.Fatal(err)
	}
	if x, y, z := currentOf(t, h, one.Site).Digest, currentOf(t, h, two.Site).Digest, currentOf(t, h, three.Site).Digest; x != y || x == z || x != d {
		t.Fatalf("published digests %s %s %s, want %s", x, y, z, d)
	}
}

// A version published before titles and digests were kept gets them from
// the backfill, equal to what a publish of the same files records now.
func TestBackfillFillsTitleAndDigest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := meta.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	h := New(db, testDataDB(t), blob.NewMemory())
	ctx := context.Background()
	if err := db.CreateUser(ctx, "u", "Ada", []byte{1}); err != nil {
		t.Fatal(err)
	}
	files := []domain.File{{Path: "index.html", Body: []byte("<title>Old &amp; gold</title>")}, {Path: "a/app.js", Body: []byte("1")}}
	old, err := h.Publish(ctx, domain.Principal{User: "u"}, PublishIn{Files: files})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = raw.Exec(`UPDATE versions SET title = '', digest = ''`)
	raw.Close()
	if err != nil {
		t.Fatal(err)
	}
	if s := currentOf(t, h, old.Site); s.Digest != "" {
		t.Fatalf("setup left a digest %+v", s)
	}
	if _, err := h.Backfill(ctx); err != nil {
		t.Fatal(err)
	}
	fresh, err := h.Publish(ctx, domain.Principal{User: "u"}, PublishIn{Files: files})
	if err != nil {
		t.Fatal(err)
	}
	got, want := currentOf(t, h, old.Site), currentOf(t, h, fresh.Site)
	if got.Title != "Old & gold" || got.Digest == "" || got.Digest != want.Digest {
		t.Fatalf("backfilled %q %s, fresh publish %q %s", got.Title, got.Digest, want.Title, want.Digest)
	}
}

func TestBackfillLeavesVersionWithoutFilesPending(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gone.db")
	db, err := meta.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	store := blob.NewMemory()
	h := New(db, testDataDB(t), store)
	ctx := context.Background()
	if err := db.CreateUser(ctx, "u", "Ada", []byte{1}); err != nil {
		t.Fatal(err)
	}
	var ids []domain.SiteID
	for _, body := range []string{"<title>C</title>", "<title>D</title>"} {
		out, err := h.Publish(ctx, domain.Principal{User: "u"}, PublishIn{Files: []domain.File{{Path: "index.html", Body: []byte(body)}}})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, out.Site)
		if err := store.DeletePrefix(ctx, objectKey(out.Site, out.Version, "")); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = raw.Exec(`UPDATE versions SET title = '', digest = ''`)
	raw.Close()
	if err != nil {
		t.Fatal(err)
	}
	h.Backfill(ctx)
	for _, id := range ids {
		if s := currentOf(t, h, id); s.Digest != "" {
			t.Fatalf("site %s with no files got digest %s", id, s.Digest)
		}
	}
}
