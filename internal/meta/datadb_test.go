package meta

import (
	"context"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/noomz/artifact-host/internal/domain"
)

// A DB at step 60, the last step before site data, gains the flag with every
// site off, and the flag reads back through every site query.
func TestSiteDataFlagOnPre70DB(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pre70.db")
	var upto []migration
	for _, s := range migrations {
		if s.id < 70 {
			upto = append(upto, s)
		}
	}
	if err := openWith(t, path, upto); err != nil {
		t.Fatal(err)
	}
	execRaw(t, path, `INSERT INTO users VALUES ('u','Ada',x'01');
 INSERT INTO sites (id, owner_id, visibility, current_version, name) VALUES ('a','u','owner','v','A'), ('b','u','public','v','B');`)
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got := appliedIDs(t, path); !reflect.DeepEqual(got, allIDs()) {
		t.Fatalf("applied %v, want %v", got, allIDs())
	}
	ctx := context.Background()
	if _, err := db.sql.Exec(`UPDATE sites SET data = 1 WHERE id = 'a'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.sql.Exec(`UPDATE sites SET data = 2 WHERE id = 'b'`); err == nil {
		t.Fatal("data = 2 accepted")
	}
	want := map[domain.SiteID]bool{"a": true, "b": false}
	for id, on := range want {
		if s, err := db.Site(ctx, id); err != nil || s.Data != on {
			t.Fatalf("Site(%s).Data = %v %v, want %v", id, s.Data, err, on)
		}
	}
	list, err := db.ListSites(ctx)
	if err != nil {
		t.Fatal(err)
	}
	live, err := db.LiveSites(ctx, []domain.SiteID{"a", "b"})
	if err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string][]domain.Site{"ListSites": list, "LiveSites": live} {
		if len(got) != 2 {
			t.Fatalf("%s returned %d sites", name, len(got))
		}
		for _, s := range got {
			if s.Data != want[s.ID] {
				t.Fatalf("%s: site %s Data = %v", name, s.ID, s.Data)
			}
		}
	}
}

func TestNewSiteHasDataOff(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "new.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	if err := db.CreateUser(ctx, "u", "Ada", []byte{1}); err != nil {
		t.Fatal(err)
	}
	if err := db.InsertSite(ctx, domain.Site{ID: "s", Owner: "u", Visibility: domain.VisOwner}); err != nil {
		t.Fatal(err)
	}
	if s, err := db.Site(ctx, "s"); err != nil || s.Data {
		t.Fatalf("new site Data = %v %v", s.Data, err)
	}
}

func dataAppliedAt(t *testing.T, path string) []int {
	t.Helper()
	return queryInts(t, path, `SELECT applied_at FROM schema_migrations ORDER BY id`)
}

func TestDataDBFreshThenReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "site-data.db")
	d, err := OpenData(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	var want []int
	for _, s := range dataMigrations {
		want = append(want, s.id)
	}
	if got := appliedIDs(t, path); !reflect.DeepEqual(got, want) {
		t.Fatalf("applied %v, want %v", got, want)
	}
	first := dataAppliedAt(t, path)
	d, err = OpenData(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	d.Close()
	if got := dataAppliedAt(t, path); !reflect.DeepEqual(got, first) {
		t.Fatalf("reopen reapplied: %v then %v", first, got)
	}
}

func TestDataDBRefusesUnknownStep(t *testing.T) {
	path := filepath.Join(t.TempDir(), "site-data.db")
	execRaw(t, path, `CREATE TABLE schema_migrations (id INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at INTEGER NOT NULL);
 INSERT INTO schema_migrations VALUES (999, 'from the future', 1);`)
	d, err := OpenData(path)
	if err == nil {
		d.Close()
		t.Fatal("opened a data DB migrated by a newer binary")
	}
	if !strings.Contains(err.Error(), "999") {
		t.Fatalf("error does not name the unknown step: %v", err)
	}
	if n := queryInts(t, path, `SELECT count(*) FROM sqlite_master WHERE name = 'data_docs'`); n[0] != 0 {
		t.Fatal("ran a step before refusing")
	}
}

// V12: a write held open on the main DB does not hold up the data DB.
func TestDataDBDoesNotQueueOnMainDB(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(filepath.Join(dir, "artifact-host.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	d, err := OpenData(filepath.Join(dir, "site-data.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	tx, err := db.sql.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := d.sql.ExecContext(ctx, `INSERT INTO data_sites (site_id) VALUES ('s')`); err != nil {
		t.Fatalf("data write while main DB is held: %v", err)
	}
}

// V6 limits and the tombstone shape, enforced by the schema itself.
func TestDataDocConstraints(t *testing.T) {
	d, err := OpenData(filepath.Join(t.TempDir(), "site-data.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.sql.Exec(`INSERT INTO data_sites (site_id) VALUES ('s')`); err != nil {
		t.Fatal(err)
	}
	mib := 1 << 20
	big := `"` + strings.Repeat("x", mib-2) + `"`
	type doc struct {
		site, coll, id, rev string
		body                any
		bytes, deleted      int
	}
	live := func(coll, id, body string) doc { return doc{"s", coll, id, "r", body, len(body), 0} }
	cases := []struct {
		name string
		doc  doc
		ok   bool
	}{
		{"plain", live("notes", "a", `{}`), true},
		{"id charset", live("notes", "A-z.0_9", `1`), true},
		{"id 128", live("notes", strings.Repeat("i", 128), `1`), true},
		{"id 129", live("notes", strings.Repeat("i", 129), `1`), false},
		{"id empty", live("notes", "", `1`), false},
		{"id slash", live("notes", "a/b", `1`), false},
		{"id space", live("notes", "a b", `1`), false},
		{"id trailing dash", live("notes", "a-", `1`), true},
		{"collection 64", live(strings.Repeat("c", 64), "a", `1`), true},
		{"collection 65", live(strings.Repeat("c", 65), "a", `1`), false},
		{"collection empty", live("", "a", `1`), false},
		{"collection upper", live("Notes", "a", `1`), false},
		{"collection dot", live("no.tes", "a", `1`), false},
		{"collection dash underscore", live("my_notes-2", "a", `1`), true},
		{"body 1 MiB", live("big", "a", big), true},
		{"body over 1 MiB", live("big", "b", big+" "), false},
		{"bytes not body length", doc{"s", "notes", "x", "r", `{}`, 3, 0}, false},
		{"bytes count UTF-8", doc{"s", "notes", "u", "r", `"ก"`, 5, 0}, true},
		{"live without body", doc{"s", "notes", "y", "r", nil, 0, 0}, false},
		{"tombstone", doc{"s", "notes", "t", "r", nil, 0, 1}, true},
		{"tombstone with body", doc{"s", "notes", "t2", "r", `{}`, 2, 1}, false},
		{"tombstone with bytes", doc{"s", "notes", "t3", "r", nil, 4, 1}, false},
		{"empty rev", doc{"s", "notes", "e", "", `1`, 1, 0}, false},
		{"unknown site", doc{"nope", "notes", "a", "r", `1`, 1, 0}, false},
	}
	seq := 0
	for _, c := range cases {
		seq++
		_, err := d.sql.Exec(`INSERT INTO data_docs (site_id, collection, id, rev, seq, body, bytes, updated_at, deleted) VALUES (?, ?, ?, ?, ?, ?, ?, 1, ?)`,
			c.doc.site, c.doc.coll, c.doc.id, c.doc.rev, seq, c.doc.body, c.doc.bytes, c.doc.deleted)
		if (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok %v", c.name, err, c.ok)
		}
	}
	if _, err := d.sql.Exec(`INSERT INTO data_docs (site_id, collection, id, rev, seq, body, bytes, updated_at) VALUES ('s', 'notes', 'dup-seq', 'r', 1, '1', 1, 1)`); err == nil {
		t.Error("two docs of one site share a seq")
	}
	if _, err := d.sql.Exec(`DELETE FROM data_sites WHERE site_id = 's'`); err != nil {
		t.Fatal(err)
	}
	if n := queryCount(t, d, `SELECT count(*) FROM data_docs`); n != 0 {
		t.Errorf("%d docs left after their site row was deleted", n)
	}
}

func queryCount(t *testing.T, d *DataDB, q string) int {
	t.Helper()
	var n int
	if err := d.sql.QueryRow(q).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
