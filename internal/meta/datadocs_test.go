package meta

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/noomz/artifact-host/internal/domain"
)

func openDataT(t *testing.T) *DataDB {
	t.Helper()
	d, err := OpenData(filepath.Join(t.TempDir(), "site-data.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

func coll(t *testing.T, s string) domain.Collection {
	t.Helper()
	c, err := domain.ParseCollection(s)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func docID(t *testing.T, s string) domain.DocID {
	t.Helper()
	id, err := domain.ParseDocID(s)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func body(t *testing.T, s string) domain.DocBody {
	t.Helper()
	b, err := domain.ParseDocBody([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// seedDocs inserts n live docs into collection c of site s in one
// transaction, as n creates would leave them.
func seedDocs(t testing.TB, d *DataDB, s domain.SiteID, c string, n int) {
	t.Helper()
	tx, err := d.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var next int64
	if err := tx.QueryRow(`INSERT INTO data_sites (site_id) VALUES (?) ON CONFLICT DO UPDATE SET site_id = site_id RETURNING next_seq`, s).Scan(&next); err != nil {
		t.Fatal(err)
	}
	for i := range n {
		if _, err := tx.Exec(`INSERT INTO data_docs (site_id, collection, id, rev, seq, body, bytes, updated_at) VALUES (?, ?, ?, 'r', ?, '{}', 2, 0)`,
			s, c, fmt.Sprintf("seed-%05d", i), next+int64(i)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.Exec(`UPDATE data_sites SET next_seq = ?, bytes = bytes + ?, docs = docs + ? WHERE site_id = ?`,
		next+int64(n), 2*n, n, s); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// BenchmarkDataPut10k is the data-DB transaction alone, no main-DB reads:
// a CAS replace on a site with 10,000 docs, on disk.
func BenchmarkDataPut10k(b *testing.B) {
	d, err := OpenData(filepath.Join(b.TempDir(), "site-data.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer d.Close()
	seedDocs(b, d, "s", "notes", domain.MaxDocs)
	ctx, now := context.Background(), time.Now()
	notes, _ := domain.ParseCollection("notes")
	body, _ := domain.ParseDocBody([]byte(`{"text":"a line of transcript","at":12345}`))
	revs := make([]domain.Rev, domain.MaxDocs)
	for i := range revs {
		revs[i], _ = domain.ParseRev("r")
	}
	lat := make([]time.Duration, 0, b.N)
	quota := &DataQuota{Main: 0, Limit: 1 << 30, Sites: []domain.SiteID{"s"}}
	b.ResetTimer()
	for n := range b.N {
		i := n % domain.MaxDocs
		id, _ := domain.ParseDocID(fmt.Sprintf("seed-%05d", i))
		start := time.Now()
		w, err := d.PutDoc(ctx, "s", notes, id, domain.ExpectRev(revs[i]), body, domain.NewRev(), now, quota)
		lat = append(lat, time.Since(start))
		if err != nil {
			b.Fatal(err)
		}
		revs[i] = w.Rev
	}
	b.StopTimer()
	slices.Sort(lat)
	b.ReportMetric(float64(lat[len(lat)/2].Microseconds()), "p50-µs")
	b.ReportMetric(float64(lat[len(lat)*95/100].Microseconds()), "p95-µs")
}

func TestDocCountLimitAtBoundary(t *testing.T) {
	d := openDataT(t)
	ctx, now := context.Background(), time.Now()
	notes := coll(t, "notes")
	seedDocs(t, d, "s", "notes", domain.MaxDocs-1)
	put := func(id string, e domain.Expect) (domain.Written, error) {
		return d.PutDoc(ctx, "s", notes, docID(t, id), e, body(t, "1"), domain.NewRev(), now, nil)
	}
	last, err := put("last", domain.ExpectAbsent())
	if err != nil {
		t.Fatalf("doc 10,000: %v", err)
	}
	if _, err := put("over", domain.ExpectAbsent()); !errors.Is(err, domain.ErrDataLimit) {
		t.Fatalf("doc 10,001: %v, want ErrDataLimit", err)
	}
	if _, err := put("last", domain.ExpectRev(last.Rev)); err != nil {
		t.Fatalf("replace at the limit: %v", err)
	}
	cur, _ := d.Doc(ctx, "s", notes, docID(t, "last"))
	if _, err := d.DeleteDoc(ctx, "s", notes, docID(t, "last"), cur.Rev, domain.NewRev(), now); err != nil {
		t.Fatal(err)
	}
	if _, err := put("over", domain.ExpectAbsent()); err != nil {
		t.Fatalf("create after a delete freed a slot: %v", err)
	}
}

func TestCollectionLimitAtBoundary(t *testing.T) {
	d := openDataT(t)
	ctx, now := context.Background(), time.Now()
	create := func(c string) (domain.Written, error) {
		return d.PutDoc(ctx, "s", coll(t, c), domain.NewDocID(), domain.ExpectAbsent(), body(t, "1"), domain.NewRev(), now, nil)
	}
	for i := range domain.MaxCollections {
		if _, err := create(fmt.Sprintf("c%02d", i)); err != nil {
			t.Fatalf("collection %d: %v", i+1, err)
		}
	}
	if _, err := create("c64"); !errors.Is(err, domain.ErrDataLimit) {
		t.Fatalf("collection 65: %v, want ErrDataLimit", err)
	}
	if _, err := create("c00"); err != nil {
		t.Fatalf("new doc in an existing collection at the limit: %v", err)
	}
	// Collections count live docs only: emptying c01 frees a slot.
	w1, err := d.ListDocs(ctx, "s", coll(t, "c01"), domain.DocID{})
	if err != nil || len(w1.Items) != 1 {
		t.Fatalf("c01: %+v %v", w1, err)
	}
	if _, err := d.DeleteDoc(ctx, "s", coll(t, "c01"), w1.Items[0].ID, w1.Items[0].Rev, domain.NewRev(), now); err != nil {
		t.Fatal(err)
	}
	if _, err := create("c64"); err != nil {
		t.Fatalf("collection 65 after one emptied: %v", err)
	}
}

// The plans read their indexes, by name: the list walks live docs only, the
// feed data_docs_feed, the purge the tombstone index (V5, V12).
func TestDataQueriesUseIndexes(t *testing.T) {
	d := openDataT(t)
	seedDocs(t, d, "s", "notes", domain.MaxDocs-1000)
	seedDocs(t, d, "s", "other", 1000)
	plan := func(q string, args ...any) string {
		rows, err := d.sql.Query("EXPLAIN QUERY PLAN "+q, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatal(err)
			}
			out = append(out, detail)
		}
		return strings.Join(out, "; ")
	}
	for name, c := range map[string]struct {
		q, want string
		args    []any
	}{
		"list":  {listSQL, "data_docs_live", []any{"s", "notes", "", 201}},
		"feed":  {feedSQL, "data_docs_feed", []any{"s", "notes", 0, 500}},
		"purge": {purgeSQL, "data_docs_tombstones", []any{0, 500}},
	} {
		p := plan(c.q, c.args...)
		t.Logf("%s: %s", name, p)
		if !strings.Contains(p, c.want) || strings.Contains(p, "TEMP B-TREE") || strings.HasPrefix(p, "SCAN data_docs") {
			t.Errorf("%s plan %q does not read %s in order", name, p, c.want)
		}
	}
}
