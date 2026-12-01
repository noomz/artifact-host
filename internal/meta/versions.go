package meta

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/noomz/artifact-host/internal/domain"
)

// ErrLeaseLost means a commit found its version no longer uploading under a
// live lease: the reconciler abandoned it, or the lease ran out.
var ErrLeaseLost = errors.New("version lease lost")

// Version is one row of versions. Bytes is nil until the version's file
// inventory is recorded (V15).
type Version struct {
	ID         domain.VersionID
	Site       domain.SiteID
	Seq        int64
	State      domain.VersionState
	Bytes      *int64
	LeaseUntil time.Time
	StateAt    time.Time
}

// Content is what a version holds: its files, the <title> of its index.html,
// and a digest over every file's path and bytes. An empty Digest means not
// computed yet.
type Content struct {
	Files  []domain.VersionFile
	Title  string
	Digest string
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// moveVersion is the one place a version changes state. It refuses a move the
// domain table forbids, and moves the row only if it is still in from and
// matches guard, an extra SQL condition on versions.
func moveVersion(ctx context.Context, q execer, id domain.VersionID, from, to domain.VersionState, now time.Time, guard string, args ...any) (bool, error) {
	if !domain.CanMove(from, to) {
		return false, fmt.Errorf("version %s: %s to %s is not a legal move", id, from, to)
	}
	res, err := q.ExecContext(ctx, `UPDATE versions SET state = ?, state_at = ? WHERE id = ? AND state = ?`+guard,
		append([]any{to, now.Unix(), id, from}, args...)...)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// BeginVersion is AdmitVersion with no default quota and no title or digest:
// only a limit set for the site's owner refuses it.
func (m *DB) BeginVersion(ctx context.Context, site domain.SiteID, ver domain.VersionID, files []domain.VersionFile, leaseUntil, now time.Time) error {
	owner, err := m.SiteOwner(ctx, site)
	if err != nil {
		return err
	}
	return m.AdmitVersion(ctx, site, ver, Content{Files: files}, leaseUntil, now, Admission{Owner: owner})
}

// beginVersion inserts an uploading version with the site's next seq, its
// file inventory, byte count, title and digest, and a lease until leaseUntil.
func beginVersion(ctx context.Context, tx *sql.Tx, site domain.SiteID, ver domain.VersionID, c Content, leaseUntil, now time.Time) error {
	var seq int64
	if err := tx.QueryRowContext(ctx, `INSERT INTO version_seq (site_id, last) VALUES (?, 1)
ON CONFLICT (site_id) DO UPDATE SET last = last + 1 RETURNING last`, site).Scan(&seq); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO versions (id, site_id, seq, state, lease_until, bytes, created_at, state_at, title, digest)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, ver, site, seq, domain.VersionUploading, leaseUntil.Unix(), sumSizes(c.Files), now.Unix(), now.Unix(), c.Title, c.Digest); err != nil {
		return err
	}
	return insertFiles(ctx, tx, ver, c.Files)
}

func insertFiles(ctx context.Context, tx *sql.Tx, ver domain.VersionID, files []domain.VersionFile) error {
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO version_files (version_id, path, size, content_type) VALUES (?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, f := range files {
		if _, err := stmt.ExecContext(ctx, ver, f.Path, f.Size, f.ContentType); err != nil {
			return err
		}
	}
	return nil
}

// RenewLease extends an uploading version's lease. False means the version
// is no longer uploading, so the uploader must stop.
func (m *DB) RenewLease(ctx context.Context, ver domain.VersionID, until time.Time) (bool, error) {
	res, err := m.sql.ExecContext(ctx, `UPDATE versions SET lease_until = ? WHERE id = ? AND state = ?`, until.Unix(), ver, domain.VersionUploading)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// Commit is what a publish changes on its site as its version goes live.
type Commit struct {
	Visibility domain.Visibility
	Team       domain.TeamID
	// Name nil keeps the name.
	Name *string
	// Parent "" keeps the artifact where it is.
	Parent domain.NodeID
	// Thumbnails "" keeps the setting.
	Thumbnails domain.Thumbnails
	// Data nil keeps the site's data switch. Set here, the switch changes
	// with the version that goes live, so concurrent publishes apply it in
	// commit order.
	Data *bool
}

// CommitVersion marks an uploading version committed and makes it the site's
// current version, applying c, in one transaction. It returns ErrLeaseLost if
// the version is no longer uploading under a live lease, an error from
// MoveNode for a bad Parent, and ErrGrantExposed, changing nothing, if the
// site has an active grant and would end up effectively public (V6).
func (m *DB) CommitVersion(ctx context.Context, site domain.SiteID, ver domain.VersionID, c Commit, now time.Time) error {
	tx, err := m.sql.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	moved, err := moveVersion(ctx, tx, ver, domain.VersionUploading, domain.VersionCommitted, now,
		` AND site_id = ? AND lease_until >= ?`, site, now.Unix())
	if err != nil {
		return err
	}
	if !moved {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM versions WHERE id = ? AND site_id = ?`, ver, site).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return domain.ErrNotFound
		}
		return ErrLeaseLost
	}
	if c.Parent != "" {
		if err := moveNode(ctx, tx, domain.NodeID(site), c.Parent); err != nil {
			return err
		}
	}
	if c.Thumbnails != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE nodes SET thumbnails = ? WHERE id = ? AND kind = 'artifact'`, c.Thumbnails, site); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sites SET current_version = ?, visibility = ?, team_id = ?, name = COALESCE(?, name), data = COALESCE(?, data) WHERE id = ?`,
		ver, c.Visibility, nullIfEmpty(string(c.Team)), c.Name, c.Data, site); err != nil {
		return err
	}
	if err := refuseExposedGrants(ctx, tx, domain.NodeID(site), now); err != nil {
		return err
	}
	return tx.Commit()
}

// AbandonVersion moves an uploading version to abandoned.
func (m *DB) AbandonVersion(ctx context.Context, ver domain.VersionID, now time.Time) (bool, error) {
	return moveVersion(ctx, m.sql, ver, domain.VersionUploading, domain.VersionAbandoned, now, "")
}

// AbandonExpired moves an uploading version to abandoned only if its lease
// ended before now.
func (m *DB) AbandonExpired(ctx context.Context, ver domain.VersionID, now time.Time) (bool, error) {
	return moveVersion(ctx, m.sql, ver, domain.VersionUploading, domain.VersionAbandoned, now, ` AND lease_until < ?`, now.Unix())
}

// MarkPruning moves the site's committed non-current versions beyond the
// newest keep-1 by seq to pruning, so the current version and keep-1 others
// remain, and returns them. It marks nothing while any version of the site
// lacks its inventory: a legacy row with an empty prefix must not hold a
// retention slot that a real version loses.
func (m *DB) MarkPruning(ctx context.Context, site domain.SiteID, keep int, now time.Time) ([]domain.VersionID, error) {
	if keep < 1 {
		return nil, fmt.Errorf("keep %d: must be at least 1", keep)
	}
	tx, err := m.sql.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var pending int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM versions WHERE site_id = ? AND bytes IS NULL`, site).Scan(&pending); err != nil {
		return nil, err
	}
	if pending > 0 {
		return nil, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT id FROM versions WHERE site_id = ? AND state = ?
AND id IS NOT (SELECT current_version FROM sites WHERE id = ?) ORDER BY seq DESC LIMIT -1 OFFSET ?`,
		site, domain.VersionCommitted, site, keep-1)
	if err != nil {
		return nil, err
	}
	ids, err := scanIDs(rows)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		if _, err := moveVersion(ctx, tx, id, domain.VersionCommitted, domain.VersionPruning, now, ""); err != nil {
			return nil, err
		}
	}
	return ids, tx.Commit()
}

// MarkVersionPruning moves one committed version to pruning unless it is its
// site's current version.
func (m *DB) MarkVersionPruning(ctx context.Context, ver domain.VersionID, now time.Time) (bool, error) {
	return moveVersion(ctx, m.sql, ver, domain.VersionCommitted, domain.VersionPruning, now,
		` AND id IS NOT (SELECT current_version FROM sites WHERE id = versions.site_id)`)
}

// DeleteVersion removes a version row that is still in state, which must be
// final. Call it only after the version's S3 prefix is deleted.
func (m *DB) DeleteVersion(ctx context.Context, ver domain.VersionID, state domain.VersionState) error {
	if !state.Final() {
		return fmt.Errorf("version %s: cannot delete a %s row", ver, state)
	}
	_, err := m.sql.ExecContext(ctx, `DELETE FROM versions WHERE id = ? AND state = ?`, ver, state)
	return err
}

// Version reads one version row.
func (m *DB) Version(ctx context.Context, ver domain.VersionID) (Version, error) {
	vs, err := m.versions(ctx, `id = ?`, ver)
	if err != nil {
		return Version{}, err
	}
	if len(vs) == 0 {
		return Version{}, domain.ErrNotFound
	}
	return vs[0], nil
}

// SiteVersions lists a site's versions, newest seq first.
func (m *DB) SiteVersions(ctx context.Context, site domain.SiteID) ([]Version, error) {
	return m.versions(ctx, `site_id = ? ORDER BY seq DESC`, site)
}

// ExpiredUploads lists uploading versions whose lease ended before now.
func (m *DB) ExpiredUploads(ctx context.Context, now time.Time) ([]Version, error) {
	return m.versions(ctx, `state = ? AND lease_until < ?`, domain.VersionUploading, now.Unix())
}

// VersionsIn lists versions in a state that entered it at or before cutoff.
func (m *DB) VersionsIn(ctx context.Context, state domain.VersionState, cutoff time.Time) ([]Version, error) {
	return m.versions(ctx, `state = ? AND state_at <= ?`, state, cutoff.Unix())
}

// PendingInventory lists versions whose file inventory is not recorded.
func (m *DB) PendingInventory(ctx context.Context) ([]Version, error) {
	return m.versions(ctx, `bytes IS NULL ORDER BY site_id, seq`)
}

// SitesOverKeep lists sites with more than keep-1 committed non-current
// versions.
func (m *DB) SitesOverKeep(ctx context.Context, keep int) ([]domain.SiteID, error) {
	rows, err := m.sql.QueryContext(ctx, `SELECT v.site_id FROM versions v JOIN sites s ON s.id = v.site_id
WHERE v.state = ? AND v.id IS NOT s.current_version GROUP BY v.site_id HAVING count(*) > ?`, domain.VersionCommitted, keep-1)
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

// RecordInventory writes a version's files and byte count, which marks its
// inventory done. It does nothing to a version already done, so a rerun after
// a crash cannot double-count.
func (m *DB) RecordInventory(ctx context.Context, ver domain.VersionID, files []domain.VersionFile) error {
	tx, err := m.sql.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE versions SET bytes = ? WHERE id = ? AND bytes IS NULL`, sumSizes(files), ver)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	if err := insertFiles(ctx, tx, ver, files); err != nil {
		return err
	}
	return tx.Commit()
}

// PendingSummary lists committed versions whose title and digest are not
// recorded.
func (m *DB) PendingSummary(ctx context.Context) ([]Version, error) {
	return m.versions(ctx, `state = ? AND digest = '' ORDER BY site_id, seq`, domain.VersionCommitted)
}

// RecordSummary sets a committed version's title and digest. It does nothing
// to a version that has a digest already.
func (m *DB) RecordSummary(ctx context.Context, ver domain.VersionID, title, digest string) error {
	_, err := m.sql.ExecContext(ctx, `UPDATE versions SET title = ?, digest = ? WHERE id = ? AND state = ? AND digest = ''`, title, digest, ver, domain.VersionCommitted)
	return err
}

// InventoryStatus counts versions with and without a recorded inventory.
func (m *DB) InventoryStatus(ctx context.Context) (done, pending int, err error) {
	err = m.sql.QueryRowContext(ctx, `SELECT count(bytes), count(*) - count(bytes) FROM versions`).Scan(&done, &pending)
	return done, pending, err
}

// VersionFiles lists a version's recorded files by path.
func (m *DB) VersionFiles(ctx context.Context, ver domain.VersionID) ([]domain.VersionFile, error) {
	rows, err := m.sql.QueryContext(ctx, `SELECT path, size, content_type FROM version_files WHERE version_id = ? ORDER BY path`, ver)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.VersionFile
	for rows.Next() {
		var f domain.VersionFile
		if err := rows.Scan(&f.Path, &f.Size, &f.ContentType); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

func (m *DB) versions(ctx context.Context, where string, args ...any) ([]Version, error) {
	rows, err := m.sql.QueryContext(ctx, `SELECT id, site_id, seq, state, bytes, COALESCE(lease_until, 0), state_at FROM versions WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Version
	for rows.Next() {
		var v Version
		var bytes sql.NullInt64
		var lease, at int64
		if err := rows.Scan(&v.ID, &v.Site, &v.Seq, &v.State, &bytes, &lease, &at); err != nil {
			return nil, err
		}
		if bytes.Valid {
			v.Bytes = &bytes.Int64
		}
		v.LeaseUntil = time.Unix(lease, 0)
		v.StateAt = time.Unix(at, 0)
		out = append(out, v)
	}
	return out, rows.Err()
}

func scanIDs(rows *sql.Rows) ([]domain.VersionID, error) {
	defer rows.Close()
	var out []domain.VersionID
	for rows.Next() {
		var id domain.VersionID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
