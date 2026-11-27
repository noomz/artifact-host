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
