package meta

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/noomz/artifact-host/internal/domain"
)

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
	{2, "tombstone and live indexes", dataIndexes},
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

// dataIndexes let the purge find old tombstones, and the list and the limit
// checks read live docs, without walking tombstones (V5, V12).
func dataIndexes(tx *sql.Tx) error {
	_, err := tx.Exec(`
CREATE INDEX data_docs_tombstones ON data_docs (updated_at) WHERE deleted = 1;
CREATE INDEX data_docs_live ON data_docs (site_id, collection, id) WHERE deleted = 0;
`)
	return err
}

// The bounded reads of V12, shared with the test that checks their plans.
const (
	listSQL = `SELECT id, rev, bytes, updated_at FROM data_docs
WHERE site_id = ? AND collection = ? AND id > ? AND deleted = 0 ORDER BY id LIMIT ?`
	feedSQL = `SELECT id, rev, deleted, seq FROM data_docs
WHERE site_id = ? AND collection = ? AND seq > ? ORDER BY seq LIMIT ?`
	purgeSQL = `SELECT site_id, seq FROM data_docs WHERE deleted = 1 AND updated_at < ? ORDER BY updated_at LIMIT ?`
)

// DataQuota is an enforced quota for a data write (V7): the owner's main-DB
// usage, its limit, and its sites, whose live data bytes the write sums in
// its own transaction. The caller holds the owner's lock, so neither file
// changes the owner's usage between the reads and the write.
type DataQuota struct {
	Main  int64
	Limit int64
	Sites []domain.SiteID
}

// PutDoc creates or replaces a doc in one transaction (V4): expect must hold
// against the stored doc, the site's limits (V6) and quota (V7, nil when not
// enforced) must admit it, and the write takes the site's next seq. A
// precondition that fails against a live doc is a *domain.ConflictError, a
// replace of a doc that is absent or a tombstone is ErrNotFound.
func (d *DataDB) PutDoc(ctx context.Context, site domain.SiteID, c domain.Collection, id domain.DocID, expect domain.Expect, body domain.DocBody, rev domain.Rev, now time.Time, quota *DataQuota) (domain.Written, error) {
	return d.write(ctx, site, c, id, expect, &body, rev, now, quota)
}

// DeleteDoc replaces a live doc at rev match with a tombstone, which frees
// its bytes and takes the site's next seq.
func (d *DataDB) DeleteDoc(ctx context.Context, site domain.SiteID, c domain.Collection, id domain.DocID, match, rev domain.Rev, now time.Time) (domain.Written, error) {
	return d.write(ctx, site, c, id, domain.ExpectRev(match), nil, rev, now, nil)
}

// write stores body, or a tombstone when body is nil.
func (d *DataDB) write(ctx context.Context, site domain.SiteID, c domain.Collection, id domain.DocID, expect domain.Expect, body *domain.DocBody, rev domain.Rev, now time.Time, quota *DataQuota) (domain.Written, error) {
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return domain.Written{}, err
	}
	defer tx.Rollback()
	var curRev string
	var oldBytes int64
	var deleted bool
	err = tx.QueryRowContext(ctx, `SELECT rev, bytes, deleted FROM data_docs WHERE site_id = ? AND collection = ? AND id = ?`,
		site, c.String(), id.String()).Scan(&curRev, &oldBytes, &deleted)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return domain.Written{}, err
	}
	live := err == nil && !deleted
	want, matching := expect.Rev()
	switch {
	case live && (!matching || curRev != want.String()):
		cur, err := getDoc(ctx, tx, site, c, id)
		if err != nil {
			return domain.Written{}, err
		}
		return domain.Written{}, &domain.ConflictError{Current: cur}
	case !live && matching:
		return domain.Written{}, domain.ErrNotFound
	}

	var newBytes, addDocs int64
	var text any
	if body != nil {
		newBytes, addDocs, text = int64(len(body.Bytes())), 1, string(body.Bytes())
	}
	if live {
		addDocs--
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO data_sites (site_id) VALUES (?) ON CONFLICT DO NOTHING`, site); err != nil {
		return domain.Written{}, err
	}
	var seq, docs int64
	if err := tx.QueryRowContext(ctx, `SELECT next_seq, docs FROM data_sites WHERE site_id = ?`, site).Scan(&seq, &docs); err != nil {
		return domain.Written{}, err
	}
	if body != nil && !live {
		if err := checkLimits(ctx, tx, site, c, docs); err != nil {
			return domain.Written{}, err
		}
	}
	if quota != nil && body != nil {
		var data int64
		ids, err := json.Marshal(quota.Sites)
		if err != nil {
			return domain.Written{}, err
		}
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(sum(bytes), 0) FROM data_sites WHERE site_id IN (SELECT value FROM json_each(?))`,
			string(ids)).Scan(&data); err != nil {
			return domain.Written{}, err
		}
		// A write that does not grow the doc is always admitted, so an owner
		// already over the limit can still shrink data.
		if usage := quota.Main + data; newBytes > oldBytes && usage-oldBytes+newBytes > quota.Limit {
			return domain.Written{}, &domain.QuotaError{Usage: usage, Limit: quota.Limit}
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO data_docs (site_id, collection, id, rev, seq, body, bytes, updated_at, deleted)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (site_id, collection, id) DO UPDATE SET rev = excluded.rev, seq = excluded.seq, body = excluded.body,
  bytes = excluded.bytes, updated_at = excluded.updated_at, deleted = excluded.deleted`,
		site, c.String(), id.String(), rev.String(), seq, text, newBytes, now.Unix(), body == nil); err != nil {
		return domain.Written{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE data_sites SET next_seq = next_seq + 1, bytes = bytes + ?, docs = docs + ? WHERE site_id = ?`,
		newBytes-oldBytes, addDocs, site); err != nil {
		return domain.Written{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.Written{}, err
	}
	return domain.Written{ID: id, Rev: rev, Seq: domain.Seq(seq), Created: !live}, nil
}

// checkLimits refuses a new live doc past MaxDocs, or in a collection with
// no live doc past MaxCollections (V6). Only live docs count.
func checkLimits(ctx context.Context, tx *sql.Tx, site domain.SiteID, c domain.Collection, docs int64) error {
	if docs >= domain.MaxDocs {
		return fmt.Errorf("%w: %d docs", domain.ErrDataLimit, domain.MaxDocs)
	}
	var known bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM data_docs WHERE site_id = ? AND collection = ? AND deleted = 0)`,
		site, c.String()).Scan(&known); err != nil || known {
		return err
	}
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT count(DISTINCT collection) FROM data_docs WHERE site_id = ? AND deleted = 0`,
		site).Scan(&n); err != nil {
		return err
	}
	if n >= domain.MaxCollections {
		return fmt.Errorf("%w: %d collections", domain.ErrDataLimit, domain.MaxCollections)
	}
	return nil
}

// Doc reads a live doc, or ErrNotFound.
func (d *DataDB) Doc(ctx context.Context, site domain.SiteID, c domain.Collection, id domain.DocID) (domain.Doc, error) {
	return getDoc(ctx, d.sql, site, c, id)
}

func getDoc(ctx context.Context, q queryer, site domain.SiteID, c domain.Collection, id domain.DocID) (domain.Doc, error) {
	var rev, body string
	var seq, at int64
	err := q.QueryRowContext(ctx, `SELECT rev, seq, body, updated_at FROM data_docs WHERE site_id = ? AND collection = ? AND id = ? AND deleted = 0`,
		site, c.String(), id.String()).Scan(&rev, &seq, &body, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Doc{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Doc{}, err
	}
	r, err := domain.ParseRev(rev)
	if err != nil {
		return domain.Doc{}, err
	}
	b, err := domain.ParseDocBody([]byte(body))
	if err != nil {
		return domain.Doc{}, err
	}
	return domain.Doc{ID: id, Rev: r, Seq: domain.Seq(seq), Body: b, UpdatedAt: time.Unix(at, 0)}, nil
}

// ListDocs reads up to ListPageSize live docs of a collection with ids after
// after (zero for the first page), by id.
func (d *DataDB) ListDocs(ctx context.Context, site domain.SiteID, c domain.Collection, after domain.DocID) (domain.ListPage, error) {
	rows, err := d.sql.QueryContext(ctx, listSQL,
		site, c.String(), after.String(), domain.ListPageSize+1)
	if err != nil {
		return domain.ListPage{}, err
	}
	defer rows.Close()
	var page domain.ListPage
	for rows.Next() {
		var id, rev string
		var info domain.DocInfo
		var at int64
		if err := rows.Scan(&id, &rev, &info.Bytes, &at); err != nil {
			return domain.ListPage{}, err
		}
		if info.ID, err = domain.ParseDocID(id); err != nil {
			return domain.ListPage{}, err
		}
		if info.Rev, err = domain.ParseRev(rev); err != nil {
			return domain.ListPage{}, err
		}
		info.UpdatedAt = time.Unix(at, 0)
		page.Items = append(page.Items, info)
	}
	if err := rows.Err(); err != nil {
		return domain.ListPage{}, err
	}
	if len(page.Items) > domain.ListPageSize {
		page.Items = page.Items[:domain.ListPageSize]
		page.Next = page.Items[domain.ListPageSize-1].ID
	}
	return page, nil
}

// Feed reads up to FeedPageSize changes of a collection with seq above
// since, oldest first (V4). A since above 0 but below the site's purged_seq
// is ErrResync (V5); 0 reads everything kept. The page's Seq is the last
// change's on a full page, else the site's last seq, read in the same
// transaction, so a poller skips other collections' writes and misses none
// of this one's.
func (d *DataDB) Feed(ctx context.Context, site domain.SiteID, c domain.Collection, since domain.Seq) (domain.FeedPage, error) {
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return domain.FeedPage{}, err
	}
	defer tx.Rollback()
	var next, purged int64 = 1, 0
	err = tx.QueryRowContext(ctx, `SELECT next_seq, purged_seq FROM data_sites WHERE site_id = ?`, site).Scan(&next, &purged)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return domain.FeedPage{}, err
	}
	if since > 0 && int64(since) < purged {
		return domain.FeedPage{}, domain.ErrResync
	}
	rows, err := tx.QueryContext(ctx, feedSQL, site, c.String(), since, domain.FeedPageSize)
	if err != nil {
		return domain.FeedPage{}, err
	}
	defer rows.Close()
	page := domain.FeedPage{Seq: domain.Seq(next - 1)}
	for rows.Next() {
		var id, rev string
		var ch domain.Change
		if err := rows.Scan(&id, &rev, &ch.Deleted, &ch.Seq); err != nil {
			return domain.FeedPage{}, err
		}
		if ch.ID, err = domain.ParseDocID(id); err != nil {
			return domain.FeedPage{}, err
		}
		if ch.Rev, err = domain.ParseRev(rev); err != nil {
			return domain.FeedPage{}, err
		}
		page.Changes = append(page.Changes, ch)
	}
	if err := rows.Err(); err != nil {
		return domain.FeedPage{}, err
	}
	if len(page.Changes) == domain.FeedPageSize {
		page.Seq = page.Changes[len(page.Changes)-1].Seq
	}
	return page, nil
}

// DataBytes sums the live data bytes of sites.
func (d *DataDB) DataBytes(ctx context.Context, sites []domain.SiteID) (int64, error) {
	ids, err := json.Marshal(sites)
	if err != nil {
		return 0, err
	}
	var n int64
	err = d.sql.QueryRowContext(ctx, `SELECT COALESCE(sum(bytes), 0) FROM data_sites WHERE site_id IN (SELECT value FROM json_each(?))`, string(ids)).Scan(&n)
	return n, err
}

// SiteBytes is the live data bytes of every site that has some.
func (d *DataDB) SiteBytes(ctx context.Context) (map[domain.SiteID]int64, error) {
	rows, err := d.sql.QueryContext(ctx, `SELECT site_id, bytes FROM data_sites WHERE bytes > 0`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[domain.SiteID]int64{}
	for rows.Next() {
		var id domain.SiteID
		var n int64
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

// PurgeTombstones deletes up to limit tombstones written before cutoff,
// oldest first, and raises each site's purged_seq to the highest seq it
// purged (V5). It reports how many it deleted.
func (d *DataDB) PurgeTombstones(ctx context.Context, cutoff time.Time, limit int) (int, error) {
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	type tomb struct {
		site domain.SiteID
		seq  int64
	}
	rows, err := tx.QueryContext(ctx, purgeSQL, cutoff.Unix(), limit)
	if err != nil {
		return 0, err
	}
	var purge []tomb
	for rows.Next() {
		var t tomb
		if err := rows.Scan(&t.site, &t.seq); err != nil {
			rows.Close()
			return 0, err
		}
		purge = append(purge, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, t := range purge {
		if _, err := tx.ExecContext(ctx, `DELETE FROM data_docs WHERE site_id = ? AND seq = ?`, t.site, t.seq); err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE data_sites SET purged_seq = max(purged_seq, ?) WHERE site_id = ?`, t.seq, t.site); err != nil {
			return 0, err
		}
	}
	return len(purge), tx.Commit()
}

// Usage reads a site's live bytes and docs and its collections. A site that
// never had data has none.
func (d *DataDB) Usage(ctx context.Context, site domain.SiteID) (domain.DataUsage, error) {
	var u domain.DataUsage
	err := d.sql.QueryRowContext(ctx, `SELECT bytes, docs FROM data_sites WHERE site_id = ?`, site).Scan(&u.Bytes, &u.Docs)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return domain.DataUsage{}, err
	}
	rows, err := d.sql.QueryContext(ctx, `SELECT collection, count(*), sum(bytes) FROM data_docs
WHERE site_id = ? AND deleted = 0 GROUP BY collection ORDER BY collection`, site)
	if err != nil {
		return domain.DataUsage{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var c domain.CollectionUsage
		if err := rows.Scan(&name, &c.Docs, &c.Bytes); err != nil {
			return domain.DataUsage{}, err
		}
		if c.Name, err = domain.ParseCollection(name); err != nil {
			return domain.DataUsage{}, err
		}
		u.Collections = append(u.Collections, c)
	}
	return u, rows.Err()
}

// ClearSite deletes a site's docs, or with c one collection's, tombstones
// included, up to chunk rows per transaction. Each chunk lowers the site's
// totals in its own transaction, so a clear cut short leaves them right and
// the freed bytes count at once (V7). It writes no tombstones: a last
// transaction takes the site's next seq and raises purged_seq to it, so a
// feed asked for any earlier seq is ErrResync and every poller reloads its
// list (V5). The site's row stays, so seq never goes back. The caller holds
// the owner's lock, so no write lands between chunks.
func (d *DataDB) ClearSite(ctx context.Context, site domain.SiteID, c *domain.Collection, chunk int) error {
	sel, args := `SELECT rowid FROM data_docs WHERE site_id = ? LIMIT ?`, []any{site, chunk}
	if c != nil {
		sel, args = `SELECT rowid FROM data_docs WHERE site_id = ? AND collection = ? LIMIT ?`, []any{site, c.String(), chunk}
	}
	for {
		n, err := d.clearChunk(ctx, site, sel, args)
		if err != nil {
			return err
		}
		if n < chunk {
			break
		}
	}
	_, err := d.sql.ExecContext(ctx, `UPDATE data_sites SET purged_seq = next_seq, next_seq = next_seq + 1 WHERE site_id = ?`, site)
	return err
}

// clearChunk deletes the rows sel picks and takes their bytes and live docs
// off the site's totals, in one transaction.
func (d *DataDB) clearChunk(ctx context.Context, site domain.SiteID, sel string, args []any) (int, error) {
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `DELETE FROM data_docs WHERE rowid IN (`+sel+`) RETURNING bytes, deleted`, args...)
	if err != nil {
		return 0, err
	}
	var n int
	var bytes, live int64
	for rows.Next() {
		var b int64
		var deleted bool
		if err := rows.Scan(&b, &deleted); err != nil {
			rows.Close()
			return 0, err
		}
		n++
		bytes += b
		if !deleted {
			live++
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if n == 0 {
		return 0, nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE data_sites SET bytes = bytes - ?, docs = docs - ? WHERE site_id = ?`, bytes, live, site); err != nil {
		return 0, err
	}
	return n, tx.Commit()
}

// DataSites lists up to limit site ids with data, after after, by id.
func (d *DataDB) DataSites(ctx context.Context, after domain.SiteID, limit int) ([]domain.SiteID, error) {
	rows, err := d.sql.QueryContext(ctx, `SELECT site_id FROM data_sites WHERE site_id > ? ORDER BY site_id LIMIT ?`, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.SiteID
	for rows.Next() {
		var id domain.SiteID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// DropSite deletes up to chunk of a site's docs per transaction, then its
// site row, so no transaction holds the writer for an unbounded delete.
func (d *DataDB) DropSite(ctx context.Context, site domain.SiteID, chunk int) error {
	for {
		res, err := d.sql.ExecContext(ctx, `DELETE FROM data_docs WHERE rowid IN (SELECT rowid FROM data_docs WHERE site_id = ? LIMIT ?)`, site, chunk)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n < int64(chunk) {
			break
		}
	}
	_, err := d.sql.ExecContext(ctx, `DELETE FROM data_sites WHERE site_id = ?`, site)
	return err
}
