package meta

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/noomz/artifact-host/internal/domain"
)

// ClearSite in chunks smaller than the site: each chunk keeps the site's
// totals equal to what is left, tombstones go too, other sites and
// collections stay, and the feed sends every earlier since to resync.
func TestClearSiteChunks(t *testing.T) {
	ctx := context.Background()
	d := openDataT(t)
	now := time.Now()
	put := func(site domain.SiteID, c, id, b string) domain.Written {
		t.Helper()
		w, err := d.PutDoc(ctx, site, coll(t, c), docID(t, id), domain.ExpectAbsent(), body(t, b), domain.NewRev(), now, nil)
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	for i := range 5 {
		put("s1", "notes", fmt.Sprintf("n%d", i), `"12345"`)
	}
	gone := put("s1", "notes", "gone", `"x"`)
	if _, err := d.DeleteDoc(ctx, "s1", coll(t, "notes"), docID(t, "gone"), gone.Rev, domain.NewRev(), now); err != nil {
		t.Fatal(err)
	}
	put("s1", "keep", "k", `"kk"`)
	put("s2", "notes", "other", `"o"`)
	feed, err := d.Feed(ctx, "s1", coll(t, "keep"), 0)
	if err != nil {
		t.Fatal(err)
	}

	notes := coll(t, "notes")
	if err := d.ClearSite(ctx, "s1", &notes, 2); err != nil {
		t.Fatal(err)
	}
	u, err := d.Usage(ctx, "s1")
	if err != nil {
		t.Fatal(err)
	}
	if u.Bytes != 4 || u.Docs != 1 || len(u.Collections) != 1 || u.Collections[0].Name.String() != "keep" {
		t.Fatalf("after collection clear %+v", u)
	}
	var rows int
	if err := d.sql.QueryRow(`SELECT count(*) FROM data_docs WHERE site_id = 's1' AND collection = 'notes'`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("notes rows left %d %v", rows, err)
	}
	if _, err := d.Feed(ctx, "s1", coll(t, "keep"), feed.Seq); !errors.Is(err, domain.ErrResync) {
		t.Fatalf("feed from before clear: %v", err)
	}
	again, err := d.Feed(ctx, "s1", coll(t, "keep"), 0)
	if err != nil || again.Seq <= feed.Seq || len(again.Changes) != 1 {
		t.Fatalf("reload %+v %v (before %d)", again, err, feed.Seq)
	}
	if w := put("s1", "notes", "new", `1`); w.Seq != again.Seq+1 {
		t.Fatalf("seq after clear %d, want %d", w.Seq, again.Seq+1)
	}

	if err := d.ClearSite(ctx, "s1", nil, 1); err != nil {
		t.Fatal(err)
	}
	if u, err := d.Usage(ctx, "s1"); err != nil || u.Bytes != 0 || u.Docs != 0 || len(u.Collections) != 0 {
		t.Fatalf("after full clear %+v %v", u, err)
	}
	if u, err := d.Usage(ctx, "s2"); err != nil || u.Bytes != 3 || u.Docs != 1 {
		t.Fatalf("other site %+v %v", u, err)
	}
	// A site that never had data clears to nothing and gains no row.
	// (The cut-short case is TestClearCutShortResyncs.)
	if err := d.ClearSite(ctx, "s3", nil, 10); err != nil {
		t.Fatal(err)
	}
	if u, err := d.Usage(ctx, "s3"); err != nil || u.Bytes != 0 || u.Docs != 0 {
		t.Fatalf("empty site %+v %v", u, err)
	}
}

// A clear cut short after its first chunk has deleted rows without
// tombstones, so that chunk alone must send pollers to resync.
func TestClearCutShortResyncs(t *testing.T) {
	ctx := context.Background()
	d := openDataT(t)
	for i := range 3 {
		if _, err := d.PutDoc(ctx, "s1", coll(t, "notes"), docID(t, fmt.Sprintf("n%d", i)), domain.ExpectAbsent(), body(t, "1"), domain.NewRev(), time.Now(), nil); err != nil {
			t.Fatal(err)
		}
	}
	feed, err := d.Feed(ctx, "s1", coll(t, "notes"), 0)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := d.clearChunk(ctx, "s1", `SELECT rowid FROM data_docs WHERE site_id = ? LIMIT ?`, []any{"s1", 1}); err != nil || n != 1 {
		t.Fatalf("one chunk: %d %v", n, err)
	}
	if _, err := d.Feed(ctx, "s1", coll(t, "notes"), feed.Seq); !errors.Is(err, domain.ErrResync) {
		t.Fatalf("feed after a cut-short clear: %v", err)
	}
	if u, err := d.Usage(ctx, "s1"); err != nil || u.Docs != 2 || u.Bytes != 2 {
		t.Fatalf("totals after one chunk %+v %v", u, err)
	}
}
