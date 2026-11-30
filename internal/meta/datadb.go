package meta

import "database/sql"

// DataDB is site-data.db: site data bodies, kept out of the main DB so its
// backups stay small and data writes never queue on its connection (V12).
type DataDB struct {
	sql *sql.DB
}

// OpenData opens site-data.db with its own connection and migrations.
func OpenData(path string) (*DataDB, error) {
	db, err := openSQLite(path, dataMigrations)
	if err != nil {
		return nil, err
	}
	return &DataDB{sql: db}, nil
}

func (d *DataDB) Close() error { return d.sql.Close() }

// dataMigrations are site-data.db's steps, numbered apart from the main DB's.
// Append new steps; never edit or reorder applied ones.
var dataMigrations = []migration{
	{1, "data docs", dataSchema},
}

// dataSchema holds one row per document and one per site with data. A write
// takes the site's next_seq and adjusts bytes and docs in the same
// transaction (V4, V7). A deleted doc stays as a tombstone with no body, so
// the change feed can report it (V5); purged_seq is the highest seq of a
// purged tombstone, and a feed asking for less gets 410. The feed is per
// collection, so it reads data_docs_feed. Limits from V6 are checked here too.
func dataSchema(tx *sql.Tx) error {
	_, err := tx.Exec(`
CREATE TABLE data_sites (
  site_id TEXT PRIMARY KEY,
  next_seq INTEGER NOT NULL DEFAULT 1 CHECK (next_seq >= 1),
  bytes INTEGER NOT NULL DEFAULT 0 CHECK (bytes >= 0),
  docs INTEGER NOT NULL DEFAULT 0 CHECK (docs BETWEEN 0 AND 10000),
  purged_seq INTEGER NOT NULL DEFAULT 0 CHECK (purged_seq >= 0)
);
CREATE TABLE data_docs (
  site_id TEXT NOT NULL REFERENCES data_sites(site_id) ON DELETE CASCADE,
  collection TEXT NOT NULL
    CHECK (length(collection) BETWEEN 1 AND 64 AND collection NOT GLOB '*[^a-z0-9_-]*'),
  id TEXT NOT NULL
    CHECK (length(id) BETWEEN 1 AND 128 AND id NOT GLOB '*[^A-Za-z0-9._-]*'),
  rev TEXT NOT NULL CHECK (rev <> ''),
  seq INTEGER NOT NULL CHECK (seq >= 1),
  body TEXT,
  bytes INTEGER NOT NULL,
  updated_at INTEGER NOT NULL,
  deleted INTEGER NOT NULL DEFAULT 0,
  CHECK ((deleted = 0 AND body IS NOT NULL AND bytes = length(CAST(body AS BLOB)) AND bytes <= 1048576)
      OR (deleted = 1 AND body IS NULL AND bytes = 0)),
  PRIMARY KEY (site_id, collection, id)
);
CREATE UNIQUE INDEX data_docs_seq ON data_docs (site_id, seq);
CREATE INDEX data_docs_feed ON data_docs (site_id, collection, seq);
`)
	return err
}
