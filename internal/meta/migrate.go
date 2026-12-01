package meta

import (
	"database/sql"
	"fmt"
	"time"
)

// migration is one schema step. Steps run in id order, each in its own
// transaction, and are recorded in schema_migrations in that transaction.
// Append new steps to migrations; never edit or reorder applied ones.
type migration struct {
	id   int
	name string
	up   func(*sql.Tx) error
}

var migrations = []migration{
	{1, "base schema", baseSchema},
	{2, "sites.name", addSiteName},
	{3, "version lifecycle", versionLifecycle},
	{10, "nodes tree and Default projects", addNodes},
	{11, "flag the Default project", flagDefaultProject},
	{30, "node and file tags", addTags},
	{40, "quota limits", addQuotaLimits},
	{50, "thumbnail jobs", addThumbJobs},
	{51, "thumbnail attempts", addThumbAttempts},
	{60, "search walk index", addSearchIndex},
	{70, "site data flag", addSiteData},
	{80, "version title and digest", addVersionSummary},
}

// migrate applies the steps the DB lacks. It refuses a DB that records a
// step it does not know, which means a newer binary already migrated it.
func migrate(db *sql.DB, steps []migration) error {
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (
  id INTEGER PRIMARY KEY,
  name TEXT NOT NULL,
  applied_at INTEGER NOT NULL
)`); err != nil {
		return err
	}
	applied, err := appliedMigrations(db)
	if err != nil {
		return err
	}
	known := map[int]bool{}
	for i, s := range steps {
		if i > 0 && s.id <= steps[i-1].id {
			return fmt.Errorf("migration %d is not after %d", s.id, steps[i-1].id)
		}
		known[s.id] = true
	}
	for id := range applied {
		if !known[id] {
			return fmt.Errorf("database has migration %d, which this binary does not know; it was migrated by a newer version", id)
		}
	}
	for _, s := range steps {
		if applied[s.id] {
			continue
		}
		if err := apply(db, s); err != nil {
			return fmt.Errorf("migration %d %s: %w", s.id, s.name, err)
		}
	}
	return nil
}

func appliedMigrations(db *sql.DB) (map[int]bool, error) {
	rows, err := db.Query(`SELECT id FROM schema_migrations`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int]bool{}
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

func apply(db *sql.DB, s migration) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.up(tx); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO schema_migrations (id, name, applied_at) VALUES (?, ?, ?)`, s.id, s.name, time.Now().Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

// baseSchema is the schema from before migrations were recorded, so it must
// stay a no-op on those databases.
func baseSchema(tx *sql.Tx) error {
	_, err := tx.Exec(`
CREATE TABLE IF NOT EXISTS users (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL,
  token_hash BLOB NOT NULL UNIQUE
);
CREATE TABLE IF NOT EXISTS teams (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS team_members (
  team_id TEXT NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
  user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  PRIMARY KEY (team_id, user_id)
);
CREATE TABLE IF NOT EXISTS sites (
  id TEXT PRIMARY KEY,
  owner_id TEXT NOT NULL REFERENCES users(id),
  team_id TEXT REFERENCES teams(id),
  visibility TEXT NOT NULL,
  current_version TEXT
);
CREATE TABLE IF NOT EXISTS versions (
  id TEXT PRIMARY KEY,
  site_id TEXT NOT NULL REFERENCES sites(id) ON DELETE CASCADE
);
CREATE TABLE IF NOT EXISTS site_passwords (
  id TEXT PRIMARY KEY,
  site_id TEXT NOT NULL UNIQUE REFERENCES sites(id) ON DELETE CASCADE,
  hash TEXT NOT NULL CHECK (hash LIKE '$argon2id$%'),
  UNIQUE (id, site_id)
);
CREATE TABLE IF NOT EXISTS site_links (
  id TEXT PRIMARY KEY,
  site_id TEXT NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
  token_hash BLOB NOT NULL UNIQUE CHECK (length(token_hash) = 32),
  label TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL,
  UNIQUE (id, site_id)
);
CREATE INDEX IF NOT EXISTS site_links_site ON site_links (site_id);
CREATE TABLE IF NOT EXISTS grant_sessions (
  id_hash BLOB PRIMARY KEY CHECK (length(id_hash) = 32),
  site_id TEXT NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
  password_id TEXT,
  link_id TEXT,
  expires_at INTEGER NOT NULL,
  CHECK ((password_id IS NULL) <> (link_id IS NULL)),
  FOREIGN KEY (password_id, site_id) REFERENCES site_passwords(id, site_id) ON DELETE CASCADE,
  FOREIGN KEY (link_id, site_id) REFERENCES site_links(id, site_id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS grant_sessions_password ON grant_sessions (password_id, site_id);
CREATE INDEX IF NOT EXISTS grant_sessions_link ON grant_sessions (link_id, site_id);
CREATE INDEX IF NOT EXISTS grant_sessions_site ON grant_sessions (site_id);
`)
	return err
}

// versionLifecycle gives versions a state, a per-site seq, a lease, and a byte
// count (V12). Legacy rows become committed with seq in rowid order. Their
// bytes stay NULL until the inventory backfill lists them in S3 (V15), which
// also deletes legacy non-current rows whose prefix is empty: SQL cannot see
// S3, so that part of V12 cannot happen here.
func versionLifecycle(tx *sql.Tx) error {
	_, err := tx.Exec(`
ALTER TABLE versions ADD COLUMN seq INTEGER;
ALTER TABLE versions ADD COLUMN state TEXT NOT NULL DEFAULT 'committed'
  CHECK (state IN ('uploading', 'committed', 'pruning', 'abandoned'));
ALTER TABLE versions ADD COLUMN lease_until INTEGER;
ALTER TABLE versions ADD COLUMN bytes INTEGER;
ALTER TABLE versions ADD COLUMN created_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE versions ADD COLUMN state_at INTEGER NOT NULL DEFAULT 0;
UPDATE versions SET seq = (SELECT count(*) FROM versions v WHERE v.site_id = versions.site_id AND v.rowid <= versions.rowid);
CREATE UNIQUE INDEX versions_site_seq ON versions (site_id, seq);
CREATE INDEX versions_state ON versions (state);
CREATE TABLE version_seq (
  site_id TEXT PRIMARY KEY REFERENCES sites(id) ON DELETE CASCADE,
  last INTEGER NOT NULL
);
INSERT INTO version_seq (site_id, last) SELECT site_id, max(seq) FROM versions GROUP BY site_id;
CREATE TABLE version_files (
  version_id TEXT NOT NULL REFERENCES versions(id) ON DELETE CASCADE,
  path TEXT NOT NULL,
  size INTEGER NOT NULL,
  content_type TEXT NOT NULL,
  PRIMARY KEY (version_id, path)
);
`)
	return err
}

// addSiteData adds the owner's per-site data switch (site-data §C). Every
// existing site starts off.
func addSiteData(tx *sql.Tx) error {
	_, err := tx.Exec(`ALTER TABLE sites ADD COLUMN data INTEGER NOT NULL DEFAULT 0 CHECK (data IN (0, 1))`)
	return err
}

// addVersionSummary adds each version's page title and content digest
// (admin-ui PLAN). Existing rows keep them empty until the backfill reads their files.
func addVersionSummary(tx *sql.Tx) error {
	_, err := tx.Exec(`
ALTER TABLE versions ADD COLUMN title TEXT NOT NULL DEFAULT '';
ALTER TABLE versions ADD COLUMN digest TEXT NOT NULL DEFAULT '';
`)
	return err
}

func addSiteName(tx *sql.Tx) error {
	var count int
	if err := tx.QueryRow(`SELECT count(*) FROM pragma_table_info('sites') WHERE name = 'name'`).Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		return nil
	}
	_, err := tx.Exec(`ALTER TABLE sites ADD COLUMN name TEXT NOT NULL DEFAULT ''`)
	return err
}

// flagDefaultProject replaces finding a user's Default project by name with
// a flag, so the project cannot be renamed away. The name stays reserved in
// code.
func flagDefaultProject(tx *sql.Tx) error {
	_, err := tx.Exec(`
ALTER TABLE nodes ADD COLUMN is_default INTEGER NOT NULL DEFAULT 0
  CHECK (is_default IN (0, 1) AND (is_default = 0 OR (kind = 'project' AND owner_user_id IS NOT NULL)));
UPDATE nodes SET is_default = 1
  WHERE kind = 'project' AND owner_user_id IS NOT NULL AND name = 'Default' AND state = 'live';
DROP INDEX nodes_default_project;
CREATE UNIQUE INDEX nodes_default_project ON nodes (owner_user_id) WHERE is_default = 1;
`)
	return err
}
