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

// ThumbJob is the thumbnail job of one version (V20).
type ThumbJob struct {
	Site    domain.SiteID
	Version domain.VersionID
	State   domain.ThumbState
}

// addThumbJobs adds one thumbnail job per version. A job goes with its
// version's row, so prune and delete need no extra step for it.
func addThumbJobs(tx *sql.Tx) error {
	_, err := tx.Exec(`
CREATE TABLE thumb_jobs (
  version_id TEXT PRIMARY KEY REFERENCES versions(id) ON DELETE CASCADE,
  site_id TEXT NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
  state TEXT NOT NULL CHECK (state IN ('pending', 'rendering', 'done', 'failed', 'skipped')),
  error TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  state_at INTEGER NOT NULL
);
CREATE INDEX thumb_jobs_state ON thumb_jobs (state, created_at);
CREATE INDEX thumb_jobs_site ON thumb_jobs (site_id, state);
`)
	return err
}

// addThumbAttempts counts the tries of a job the browser lost partway, so a
// page that takes Chrome down every time ends failed instead of looping.
func addThumbAttempts(tx *sql.Tx) error {
	_, err := tx.Exec(`ALTER TABLE thumb_jobs ADD COLUMN attempts INTEGER NOT NULL DEFAULT 0`)
	return err
}

// moveThumb is the one place a thumbnail job changes state. It refuses a move
// the domain table forbids, and moves the job only if it is still in from.
func moveThumb(ctx context.Context, q execer, ver domain.VersionID, from, to domain.ThumbState, reason string, now time.Time) (bool, error) {
	if !domain.CanMoveThumb(from, to) {
		return false, fmt.Errorf("thumbnail %s: %s to %s is not a legal move", ver, from, to)
	}
	res, err := q.ExecContext(ctx, `UPDATE thumb_jobs SET state = ?, error = ?, state_at = ? WHERE version_id = ? AND state = ?`,
		to, reason, now.Unix(), ver, from)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// MoveThumb moves a job from one state to another, with reason recorded for
// a failure. False means the job was not in from, or is gone with its
// version.
func (m *DB) MoveThumb(ctx context.Context, ver domain.VersionID, from, to domain.ThumbState, reason string, now time.Time) (bool, error) {
	return moveThumb(ctx, m.sql, ver, from, to, reason, now)
}

// RetryThumb ends one interrupted try of a rendering job: it counts the try
// and moves the job back to pending, or to failed with reason once it has
// been tried max times. It returns the state the job moved to, or "" when
// the job was not rendering.
func (m *DB) RetryThumb(ctx context.Context, ver domain.VersionID, max int, reason string, now time.Time) (domain.ThumbState, error) {
	if !domain.CanMoveThumb(domain.ThumbRendering, domain.ThumbPending) || !domain.CanMoveThumb(domain.ThumbRendering, domain.ThumbFailed) {
		return "", fmt.Errorf("thumbnail %s: a retry is not a legal move", ver)
	}
	var to domain.ThumbState
	err := m.sql.QueryRowContext(ctx, `UPDATE thumb_jobs SET attempts = attempts + 1,
  state = CASE WHEN attempts + 1 >= ? THEN ? ELSE ? END,
  error = CASE WHEN attempts + 1 >= ? THEN ? ELSE '' END,
  state_at = ?
WHERE version_id = ? AND state = ? RETURNING state`,
		max, domain.ThumbFailed, domain.ThumbPending, max, reason, now.Unix(), ver, domain.ThumbRendering).Scan(&to)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return to, err
}

// EnqueueThumbs adds a pending job for the current version of each live
// artifact that has none, and returns how many it added.
func (m *DB) EnqueueThumbs(ctx context.Context, now time.Time) (int64, error) {
	res, err := m.sql.ExecContext(ctx, `INSERT INTO thumb_jobs (version_id, site_id, state, created_at, state_at)
SELECT s.current_version, s.id, ?, ?, ? FROM sites s
JOIN nodes n ON n.id = s.id
JOIN versions v ON v.id = s.current_version
WHERE n.state = 'live' AND v.state = ?
  AND NOT EXISTS (SELECT 1 FROM thumb_jobs j WHERE j.version_id = s.current_version)`,
		domain.ThumbPending, now.Unix(), now.Unix(), domain.VersionCommitted)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ClaimThumb moves the oldest pending job to rendering and returns it. False
// means none is pending.
func (m *DB) ClaimThumb(ctx context.Context, now time.Time) (ThumbJob, bool, error) {
	tx, err := m.sql.BeginTx(ctx, nil)
	if err != nil {
		return ThumbJob{}, false, err
	}
	defer tx.Rollback()
	var j ThumbJob
	err = tx.QueryRowContext(ctx, `SELECT site_id, version_id FROM thumb_jobs WHERE state = ? ORDER BY created_at, version_id LIMIT 1`,
		domain.ThumbPending).Scan(&j.Site, &j.Version)
	if errors.Is(err, sql.ErrNoRows) {
		return ThumbJob{}, false, nil
	}
	if err != nil {
		return ThumbJob{}, false, err
	}
	if _, err := moveThumb(ctx, tx, j.Version, domain.ThumbPending, domain.ThumbRendering, "", now); err != nil {
		return ThumbJob{}, false, err
	}
	j.State = domain.ThumbRendering
	return j, true, tx.Commit()
}

// ResetRendering puts every rendering job back to pending. The caller is the
// one worker (V16), between jobs, so no job is really rendering.
func (m *DB) ResetRendering(ctx context.Context, now time.Time) error {
	_, err := m.sql.ExecContext(ctx, `UPDATE thumb_jobs SET state = ?, state_at = ? WHERE state = ?`,
		domain.ThumbPending, now.Unix(), domain.ThumbRendering)
	return err
}

// ThumbJobOf reads the job of one version.
func (m *DB) ThumbJobOf(ctx context.Context, ver domain.VersionID) (ThumbJob, error) {
	j := ThumbJob{Version: ver}
	err := m.sql.QueryRowContext(ctx, `SELECT site_id, state FROM thumb_jobs WHERE version_id = ?`, ver).Scan(&j.Site, &j.State)
	if errors.Is(err, sql.ErrNoRows) {
		return ThumbJob{}, domain.ErrNotFound
	}
	return j, err
}

// ThumbVersion returns the newest committed version of site whose thumbnail
// is done, or ErrNotFound.
func (m *DB) ThumbVersion(ctx context.Context, site domain.SiteID) (domain.VersionID, error) {
	var ver domain.VersionID
	err := m.sql.QueryRowContext(ctx, `SELECT j.version_id FROM thumb_jobs j JOIN versions v ON v.id = j.version_id
WHERE j.site_id = ? AND j.state = ? AND v.state = ? ORDER BY v.seq DESC LIMIT 1`,
		site, domain.ThumbDone, domain.VersionCommitted).Scan(&ver)
	if errors.Is(err, sql.ErrNoRows) {
		return "", domain.ErrNotFound
	}
	return ver, err
}

// ThumbSites lists the sites that have a done thumbnail of a committed
// version.
func (m *DB) ThumbSites(ctx context.Context) ([]domain.SiteID, error) {
	rows, err := m.sql.QueryContext(ctx, `SELECT DISTINCT j.site_id FROM thumb_jobs j JOIN versions v ON v.id = j.version_id
WHERE j.state = ? AND v.state = ? ORDER BY j.site_id`, domain.ThumbDone, domain.VersionCommitted)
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

// ThumbsShown reports which of ids are live artifacts whose thumbnail the
// endpoint would serve now: a done thumbnail of a committed version, and
// thumbnails on by the nearest explicit setting up the chain (V18). It
// checks no access.
func (m *DB) ThumbsShown(ctx context.Context, ids []domain.SiteID) (map[domain.SiteID]bool, error) {
	out := map[domain.SiteID]bool{}
	if len(ids) == 0 {
		return out, nil
	}
	list, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	err = eachRow(ctx, m.sql, func(r *sql.Rows) error {
		var id domain.SiteID
		if err := r.Scan(&id); err != nil {
			return err
		}
		out[id] = true
		return nil
	}, `WITH RECURSIVE up(site, parent, t) AS (
  SELECT n.id, n.parent_id, n.thumbnails FROM nodes n
  WHERE n.id IN (SELECT value FROM json_each(?)) AND n.kind = 'artifact' AND n.state = 'live'
  UNION ALL
  SELECT up.site, n.parent_id, n.thumbnails FROM up JOIN nodes n ON n.id = up.parent WHERE up.t = ?
)
SELECT site FROM up GROUP BY site HAVING max(t = ?) = 0
INTERSECT
SELECT j.site_id FROM thumb_jobs j JOIN versions v ON v.id = j.version_id
WHERE j.site_id IN (SELECT value FROM json_each(?)) AND j.state = ? AND v.state = ?`,
		string(list), domain.ThumbsInherit, domain.ThumbsOff, string(list), domain.ThumbDone, domain.VersionCommitted)
	return out, err
}

// ThumbsDone reports which of ids have a done thumbnail of a committed
// version. It checks neither the setting nor access.
func (m *DB) ThumbsDone(ctx context.Context, ids []domain.SiteID) (map[domain.SiteID]bool, error) {
	out := map[domain.SiteID]bool{}
	if len(ids) == 0 {
		return out, nil
	}
	list, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	err = eachRow(ctx, m.sql, func(r *sql.Rows) error {
		var id domain.SiteID
		if err := r.Scan(&id); err != nil {
			return err
		}
		out[id] = true
		return nil
	}, `SELECT DISTINCT j.site_id FROM thumb_jobs j JOIN versions v ON v.id = j.version_id
WHERE j.site_id IN (SELECT value FROM json_each(?)) AND j.state = ? AND v.state = ?`,
		string(list), domain.ThumbDone, domain.VersionCommitted)
	return out, err
}

// SetThumbnails sets a live node's thumbnail setting and, in the same
// transaction, requeues the skipped jobs of current versions in its subtree,
// so turning thumbnails back on renders what was skipped. A requeued job
// whose setting is still off is skipped again by the worker. It returns
// ErrConflict on a node being deleted.
func (m *DB) SetThumbnails(ctx context.Context, id domain.NodeID, t domain.Thumbnails, now time.Time) error {
	tx, err := m.sql.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	n, err := nodeByID(ctx, tx, id)
	if err != nil {
		return err
	}
	if n.State != domain.StateLive {
		return domain.ErrConflict
	}
	if _, err := tx.ExecContext(ctx, `UPDATE nodes SET thumbnails = ? WHERE id = ?`, t, id); err != nil {
		return err
	}
	if err := requeueSkippedThumbs(ctx, tx, id, now); err != nil {
		return err
	}
	return tx.Commit()
}

// requeueSkippedThumbs moves the skipped jobs of current versions in id's
// subtree back to pending, for a change that may turn their setting on: a
// new setting, or a move under another ancestor. The worker skips again any
// whose setting is still off.
func requeueSkippedThumbs(ctx context.Context, tx *sql.Tx, id domain.NodeID, now time.Time) error {
	rows, err := tx.QueryContext(ctx, subtreeIDs+`SELECT j.version_id FROM down
JOIN sites s ON s.id = down.id JOIN thumb_jobs j ON j.version_id = s.current_version WHERE j.state = ?`, id, domain.ThumbSkipped)
	if err != nil {
		return err
	}
	skipped, err := scanIDs(rows)
	if err != nil {
		return err
	}
	for _, ver := range skipped {
		if _, err := moveThumb(ctx, tx, ver, domain.ThumbSkipped, domain.ThumbPending, "", now); err != nil {
			return err
		}
	}
	return nil
}
