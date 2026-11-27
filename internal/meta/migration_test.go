package meta

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/noomz/artifact-host/internal/domain"
)

func TestForeignKeysOnEveryConnection(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "fk.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.sql.SetConnMaxLifetime(time.Nanosecond)
	time.Sleep(time.Millisecond)
	var on int
	if err := db.sql.QueryRow(`PRAGMA foreign_keys`).Scan(&on); err != nil {
		t.Fatal(err)
	}
	if on != 1 {
		t.Fatalf("foreign_keys = %d on replacement connection", on)
	}
}

// legacyDB writes a database in the shape a pre-migration binary left: no
// schema_migrations, and sites without the name column.
func legacyDB(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "legacy.db")
	execRaw(t, path, `CREATE TABLE users (id TEXT PRIMARY KEY, name TEXT NOT NULL, token_hash BLOB NOT NULL UNIQUE);
 CREATE TABLE teams (id TEXT PRIMARY KEY, name TEXT NOT NULL);
 CREATE TABLE sites (id TEXT PRIMARY KEY, owner_id TEXT NOT NULL REFERENCES users(id), team_id TEXT REFERENCES teams(id), visibility TEXT NOT NULL, current_version TEXT);
 INSERT INTO users VALUES ('u','Ada',x'01'); INSERT INTO sites VALUES ('s','u',NULL,'public','v');`)
	return path
}

func execRaw(t *testing.T, path, query string) {
	t.Helper()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(query); err != nil {
		t.Fatal(err)
	}
}

func queryInts(t *testing.T, path, query string) []int {
	t.Helper()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	rows, err := raw.Query(query)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []int
	for rows.Next() {
		var n int
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		out = append(out, n)
	}
	return out
}

func appliedIDs(t *testing.T, path string) []int {
	t.Helper()
	return queryInts(t, path, `SELECT id FROM schema_migrations ORDER BY id`)
}

func allIDs() []int {
	var out []int
	for _, s := range migrations {
		out = append(out, s.id)
	}
	return out
}

func TestFreshDBRecordsEveryStep(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fresh.db")
	for i := 0; i < 2; i++ {
		db, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		if i == 0 {
			if err := db.CreateUser(ctx, "u", "Ada", []byte{1}); err != nil {
				t.Fatal(err)
			}
			if err := db.InsertSite(ctx, domain.Site{ID: "s", Owner: "u", Visibility: domain.VisPublic, Name: "Home"}); err != nil {
				t.Fatal(err)
			}
		}
		if site, err := db.Site(ctx, "s"); err != nil || site.Name != "Home" {
			t.Fatalf("open %d: %+v %v", i, site, err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		if got := appliedIDs(t, path); !reflect.DeepEqual(got, allIDs()) {
			t.Fatalf("open %d applied %v, want %v", i, got, allIDs())
		}
	}
}

func TestLegacySitesGainNames(t *testing.T) {
	path := legacyDB(t)
	for i := 0; i < 2; i++ {
		db, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		site, err := db.Site(context.Background(), "s")
		if err != nil || site.Name != "" || site.Current != "v" {
			t.Fatalf("migrated: %+v %v", site, err)
		}
		if site.Owner != "u" || site.Visibility != domain.VisPublic {
			t.Fatalf("site changed: %+v", site)
		}
		if u, err := db.UserByTokenHash(context.Background(), []byte{1}); err != nil || u.ID != "u" {
			t.Fatalf("token lookup: %+v %v", u, err)
		}
		active, err := db.HasActiveGrant(context.Background(), "s", time.Now())
		if err != nil || active {
			t.Fatalf("legacy site grant: %v %v", active, err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// A database written by the last binary before migrations were recorded:
// full schema, name column present, rows in every table.
func TestPreMigrationDBKeepsEveryRow(t *testing.T) {
	path := legacyDB(t)
	execRaw(t, path, `ALTER TABLE sites ADD COLUMN name TEXT NOT NULL DEFAULT '';
 UPDATE sites SET name = 'Home';
 INSERT INTO teams VALUES ('t','Ops');
 CREATE TABLE team_members (team_id TEXT NOT NULL REFERENCES teams(id) ON DELETE CASCADE, user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE, PRIMARY KEY (team_id, user_id));
 INSERT INTO team_members VALUES ('t','u');
 CREATE TABLE versions (id TEXT PRIMARY KEY, site_id TEXT NOT NULL REFERENCES sites(id) ON DELETE CASCADE);
 INSERT INTO versions VALUES ('v','s'), ('v0','s');
 CREATE TABLE site_passwords (id TEXT PRIMARY KEY, site_id TEXT NOT NULL UNIQUE REFERENCES sites(id) ON DELETE CASCADE, hash TEXT NOT NULL CHECK (hash LIKE '$argon2id$%'), UNIQUE (id, site_id));
 INSERT INTO site_passwords VALUES ('p','s','$argon2id$v=19$x');
 CREATE TABLE site_links (id TEXT PRIMARY KEY, site_id TEXT NOT NULL REFERENCES sites(id) ON DELETE CASCADE, token_hash BLOB NOT NULL UNIQUE CHECK (length(token_hash) = 32), label TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL, expires_at INTEGER NOT NULL, UNIQUE (id, site_id));
 INSERT INTO site_links VALUES ('l','s',zeroblob(32),'team',1,4102444800);
 CREATE TABLE grant_sessions (id_hash BLOB PRIMARY KEY CHECK (length(id_hash) = 32), site_id TEXT NOT NULL REFERENCES sites(id) ON DELETE CASCADE, password_id TEXT, link_id TEXT, expires_at INTEGER NOT NULL, CHECK ((password_id IS NULL) <> (link_id IS NULL)), FOREIGN KEY (password_id, site_id) REFERENCES site_passwords(id, site_id) ON DELETE CASCADE, FOREIGN KEY (link_id, site_id) REFERENCES site_links(id, site_id) ON DELETE CASCADE);
 INSERT INTO grant_sessions VALUES (randomblob(32),'s','p',NULL,4102444800), (randomblob(32),'s',NULL,'l',4102444800);`)
	counts := `SELECT (SELECT count(*) FROM users) UNION ALL SELECT (SELECT count(*) FROM teams) UNION ALL SELECT (SELECT count(*) FROM team_members)
 UNION ALL SELECT (SELECT count(*) FROM sites WHERE name = 'Home') UNION ALL SELECT (SELECT count(*) FROM versions)
 UNION ALL SELECT (SELECT count(*) FROM site_passwords) UNION ALL SELECT (SELECT count(*) FROM site_links) UNION ALL SELECT (SELECT count(*) FROM grant_sessions)`
	before := queryInts(t, path, counts)
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if active, err := db.HasActiveGrant(context.Background(), "s", time.Now()); err != nil || !active {
		t.Fatalf("grant after migration: %v %v", active, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if after := queryInts(t, path, counts); !reflect.DeepEqual(before, after) {
		t.Fatalf("row counts %v, want %v", after, before)
	}
	if got := appliedIDs(t, path); !reflect.DeepEqual(got, allIDs()) {
		t.Fatalf("applied %v, want %v", got, allIDs())
	}
}

func openWith(t *testing.T, path string, steps []migration) error {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	return migrate(db, steps)
}

func TestInterruptedStepResumes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "interrupted.db")
	// Synthetic steps go after the real ones, whatever ids those reach.
	next := migrations[len(migrations)-1].id + 1
	// The first fails on a rerun, so a clean resume proves it ran once.
	once := migration{next, "once", func(tx *sql.Tx) error {
		_, err := tx.Exec(`CREATE TABLE once (n INTEGER); INSERT INTO once VALUES (1)`)
		return err
	}}
	failing := migration{next + 1, "fourth", func(tx *sql.Tx) error {
		if _, err := tx.Exec(`CREATE TABLE half (n INTEGER)`); err != nil {
			return err
		}
		return errors.New("disk on fire")
	}}
	fixed := migration{next + 1, "fourth", func(tx *sql.Tx) error {
		_, err := tx.Exec(`CREATE TABLE half (n INTEGER)`)
		return err
	}}
	steps := append(append([]migration{}, migrations...), once, failing)
	if err := openWith(t, path, steps); err == nil || !strings.Contains(err.Error(), "disk on fire") {
		t.Fatalf("first open: %v", err)
	}
	if got, want := appliedIDs(t, path), append(allIDs(), next); !reflect.DeepEqual(got, want) {
		t.Fatalf("after failure applied %v, want %v", got, want)
	}
	if n := queryInts(t, path, `SELECT count(*) FROM sqlite_master WHERE name = 'half'`); n[0] != 0 {
		t.Fatal("failed step left its table behind")
	}
	steps[len(steps)-1] = fixed
	if err := openWith(t, path, steps); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if got, want := appliedIDs(t, path), append(allIDs(), next, next+1); !reflect.DeepEqual(got, want) {
		t.Fatalf("after resume applied %v, want %v", got, want)
	}
	if n := queryInts(t, path, `SELECT count(*) FROM once`); n[0] != 1 {
		t.Fatalf("step %d ran %d times", next, n[0])
	}
}

func TestNewerDBRefusesToOpen(t *testing.T) {
	path := legacyDB(t)
	execRaw(t, path, `CREATE TABLE schema_migrations (id INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at INTEGER NOT NULL);
 INSERT INTO schema_migrations VALUES (999, 'from the future', 1);`)
	db, err := Open(path)
	if err == nil {
		db.Close()
		t.Fatal("opened a database migrated by a newer binary")
	}
	if !strings.Contains(err.Error(), "999") {
		t.Fatalf("error does not name the unknown step: %v", err)
	}
	if got := appliedIDs(t, path); !reflect.DeepEqual(got, []int{999}) {
		t.Fatalf("applied %v before refusing", got)
	}
	if n := queryInts(t, path, `SELECT count(*) FROM pragma_table_info('sites') WHERE name = 'name'`); n[0] != 0 {
		t.Fatal("ran a step before refusing")
	}
}

func TestMigrationFlagsDefaultProject(t *testing.T) {
	path := filepath.Join(t.TempDir(), "step10.db")
	var upto []migration
	for _, s := range migrations {
		if s.id <= 10 {
			upto = append(upto, s)
		}
	}
	if err := openWith(t, path, upto); err != nil {
		t.Fatal(err)
	}
	execRaw(t, path, `INSERT INTO users VALUES ('u','Ada',x'01');
 INSERT INTO nodes (id, kind, project_id, name, owner_user_id, visibility) VALUES ('d','project','d','Default','u','inherit'), ('w','project','w','Work','u','inherit');`)
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got := queryInts(t, path, `SELECT is_default FROM nodes WHERE id = 'd' UNION ALL SELECT is_default FROM nodes WHERE id = 'w'`); !reflect.DeepEqual(got, []int{1, 0}) {
		t.Fatalf("is_default for Default, Work = %v", got)
	}
	ctx := context.Background()
	if id, err := defaultProject(ctx, db.sql, "u"); err != nil || id != "d" {
		t.Fatalf("defaultProject = %q %v", id, err)
	}
	if err := db.RenameNode(ctx, "d", "Mine"); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("rename default: %v", err)
	}
	if err := db.RenameNode(ctx, "w", "Default"); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("rename to Default: %v", err)
	}
	if _, err := db.BeginDelete(ctx, "d", true); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("delete default: %v", err)
	}
	if _, err := db.sql.Exec(`UPDATE nodes SET is_default = 1 WHERE id = 'w'`); err == nil {
		t.Fatal("a second default project for one user was accepted")
	}
	if err := db.CreateTeam(ctx, "t", "Ops"); err != nil {
		t.Fatal(err)
	}
	team, err := db.CreateProject(ctx, domain.TeamOwner("t"), "Shared", domain.VisInherit, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.sql.Exec(`UPDATE nodes SET is_default = 1 WHERE id = ?`, team.ID); err == nil {
		t.Fatal("a team default project was accepted")
	}
}
