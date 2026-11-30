package meta

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/noomz/artifact-host/internal/domain"
)

// addQuotaLimits stores per-owner limits (V14), and indexes versions whose
// inventory is pending, which every admission checks (V15).
func addQuotaLimits(tx *sql.Tx) error {
	_, err := tx.Exec(`
CREATE TABLE quota_limits (
  owner_user_id TEXT UNIQUE REFERENCES users(id) ON DELETE CASCADE,
  owner_team_id TEXT UNIQUE REFERENCES teams(id) ON DELETE CASCADE,
  bytes INTEGER NOT NULL CHECK (bytes >= 0),
  CHECK ((owner_user_id IS NULL) <> (owner_team_id IS NULL))
);
CREATE INDEX versions_inventory_pending ON versions (id) WHERE bytes IS NULL;
`)
	return err
}

// ErrOwnerChanged is an admission whose site's owner is no longer the one
// whose lock the caller holds.
var ErrOwnerChanged = errors.New("site owner changed")

// Admission is what a version admission checks against. Owner is the site's
// owner as the caller read it before taking the owner's lock. DataBytes is
// the owner's live data bytes in the data DB, read under that lock (site-data
// V7). DefaultLimit applies when the owner has no limit of its own.
type Admission struct {
	Owner        domain.ProjectOwner
	DataBytes    int64
	DefaultLimit *int64
}

// AdmitVersion begins an uploading version (see beginVersion) if its owner's
// quota admits it, all in one transaction, which begins IMMEDIATE, so no
// other admission can run between the check and the insert (V14). The owner
// is the owner of the site's project; another owner than a.Owner is
// ErrOwnerChanged. Its limit is its quota_limits row, else a.DefaultLimit;
// with neither, nothing is checked. Usage counts every version row, whatever
// its state, since a row stays until its files are deleted, plus a.DataBytes.
// While any version lacks its inventory, nothing is enforced (V15). A refusal
// is a *domain.QuotaError.
func (m *DB) AdmitVersion(ctx context.Context, site domain.SiteID, ver domain.VersionID, files []domain.VersionFile, leaseUntil, now time.Time, a Admission) error {
	tx, err := m.sql.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	owner, err := siteOwner(ctx, tx, site)
	if err != nil {
		return err
	}
	if owner != a.Owner {
		return ErrOwnerChanged
	}
	limit, err := limitOf(ctx, tx, owner, a.DefaultLimit)
	if err != nil {
		return err
	}
	if limit != nil {
		usage, err := usageOf(ctx, tx, owner)
		if err != nil {
			return err
		}
		if usage != nil {
			*usage += a.DataBytes
		}
		if add := sumSizes(files); usage != nil && *usage+add > *limit {
			pending, err := inventoryPending(ctx, tx)
			if err != nil {
				return err
			}
			if !pending {
				return &domain.QuotaError{Usage: *usage, Limit: *limit}
			}
		}
	}
	if err := beginVersion(ctx, tx, site, ver, files, leaseUntil, now); err != nil {
		return err
	}
	return tx.Commit()
}

// Quotas reports each owner's usage and limit.
func (m *DB) Quotas(ctx context.Context, owners []domain.ProjectOwner, defaultLimit *int64) ([]domain.Quota, error) {
	out := make([]domain.Quota, 0, len(owners))
	for _, o := range owners {
		q, err := quotaOf(ctx, m.sql, o, defaultLimit)
		if err != nil {
			return nil, err
		}
		if q.Name, err = ownerName(ctx, m.sql, o); err != nil {
			return nil, err
		}
		out = append(out, q)
	}
	return out, nil
}

// SetQuota sets an owner's limit, or with nil removes it, so the default
// applies. An owner that does not exist is ErrNotFound.
func (m *DB) SetQuota(ctx context.Context, owner domain.ProjectOwner, limit *int64) error {
	tx, err := m.sql.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := ownerName(ctx, tx, owner); err != nil {
		return err
	}
	col, id := ownerColumn(owner)
	if limit == nil {
		_, err = tx.ExecContext(ctx, `DELETE FROM quota_limits WHERE `+col+` = ?`, id)
	} else {
		_, err = tx.ExecContext(ctx, `INSERT INTO quota_limits (`+col+`, bytes) VALUES (?, ?)
ON CONFLICT (`+col+`) DO UPDATE SET bytes = excluded.bytes`, id, *limit)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

// OwnerQuota is an owner's quota counting the main DB only.
func (m *DB) OwnerQuota(ctx context.Context, owner domain.ProjectOwner, defaultLimit *int64) (domain.Quota, error) {
	return quotaOf(ctx, m.sql, owner, defaultLimit)
}

// SiteOwner is the owner of the site's project.
func (m *DB) SiteOwner(ctx context.Context, site domain.SiteID) (domain.ProjectOwner, error) {
	return siteOwner(ctx, m.sql, site)
}

// OwnerSites lists the ids of every artifact in the owner's projects.
func (m *DB) OwnerSites(ctx context.Context, owner domain.ProjectOwner) ([]domain.SiteID, error) {
	col, id := ownerColumn(owner)
	rows, err := m.sql.QueryContext(ctx, `SELECT a.id FROM nodes p JOIN nodes a ON a.project_id = p.id
WHERE p.kind = 'project' AND p.`+col+` = ? AND a.kind = 'artifact'`, id)
	if err != nil {
		return nil, err
	}
	return scanSiteIDs(rows)
}

// SiteOwners maps each of sites that exists to its owner.
func (m *DB) SiteOwners(ctx context.Context, sites []domain.SiteID) (map[domain.SiteID]domain.ProjectOwner, error) {
	ids, err := json.Marshal(sites)
	if err != nil {
		return nil, err
	}
	rows, err := m.sql.QueryContext(ctx, `SELECT a.id, p.owner_user_id, p.owner_team_id
FROM json_each(?) j JOIN nodes a ON a.id = j.value AND a.kind = 'artifact' JOIN nodes p ON p.id = a.project_id`, string(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[domain.SiteID]domain.ProjectOwner{}
	for rows.Next() {
		var id domain.SiteID
		var user, team sql.NullString
		if err := rows.Scan(&id, &user, &team); err != nil {
			return nil, err
		}
		if user.Valid {
			out[id] = domain.UserOwner(domain.UserID(user.String))
		} else {
			out[id] = domain.TeamOwner(domain.TeamID(team.String))
		}
	}
	return out, rows.Err()
}

// ExistingSites returns those of sites that have a row, deleting or not.
func (m *DB) ExistingSites(ctx context.Context, sites []domain.SiteID) ([]domain.SiteID, error) {
	ids, err := json.Marshal(sites)
	if err != nil {
		return nil, err
	}
	rows, err := m.sql.QueryContext(ctx, `SELECT id FROM sites WHERE id IN (SELECT value FROM json_each(?))`, string(ids))
	if err != nil {
		return nil, err
	}
	return scanSiteIDs(rows)
}

func scanSiteIDs(rows *sql.Rows) ([]domain.SiteID, error) {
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

// quotaOf reads an owner's limit and usage, and whether the limit is
// enforced.
func quotaOf(ctx context.Context, q queryer, owner domain.ProjectOwner, defaultLimit *int64) (domain.Quota, error) {
	limit, err := limitOf(ctx, q, owner, defaultLimit)
	if err != nil {
		return domain.Quota{}, err
	}
	usage, err := usageOf(ctx, q, owner)
	if err != nil {
		return domain.Quota{}, err
	}
	pending, err := inventoryPending(ctx, q)
	if err != nil {
		return domain.Quota{}, err
	}
	return domain.Quota{Owner: owner, Usage: usage, Limit: limit, Enforced: limit != nil && !pending}, nil
}

// limitOf is the owner's quota_limits row, else defaultLimit.
func limitOf(ctx context.Context, q queryer, owner domain.ProjectOwner, defaultLimit *int64) (*int64, error) {
	col, id := ownerColumn(owner)
	var limit int64
	err := q.QueryRowContext(ctx, `SELECT bytes FROM quota_limits WHERE `+col+` = ?`, id).Scan(&limit)
	switch {
	case err == nil:
		return &limit, nil
	case errors.Is(err, sql.ErrNoRows):
		return defaultLimit, nil
	default:
		return nil, err
	}
}

// usageOf sums the bytes of every version of the owner's projects, in any
// state, or is nil while any of them lacks its inventory.
func usageOf(ctx context.Context, q queryer, owner domain.ProjectOwner) (*int64, error) {
	col, id := ownerColumn(owner)
	var used, unknown int64
	if err := q.QueryRowContext(ctx, `SELECT COALESCE(sum(v.bytes), 0), count(*) - count(v.bytes)
FROM nodes p JOIN nodes a ON a.project_id = p.id JOIN versions v ON v.site_id = a.id
WHERE p.kind = 'project' AND p.`+col+` = ?`, id).Scan(&used, &unknown); err != nil {
		return nil, err
	}
	if unknown > 0 {
		return nil, nil
	}
	return &used, nil
}

// inventoryPending reports whether any version lacks its inventory, which
// holds off every quota (V15).
func inventoryPending(ctx context.Context, q queryer) (bool, error) {
	var pending bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM versions WHERE bytes IS NULL)`).Scan(&pending)
	return pending, err
}

func siteOwner(ctx context.Context, q queryer, site domain.SiteID) (domain.ProjectOwner, error) {
	var user, team sql.NullString
	err := q.QueryRowContext(ctx, `SELECT p.owner_user_id, p.owner_team_id FROM nodes a JOIN nodes p ON p.id = a.project_id
WHERE a.id = ? AND a.kind = 'artifact'`, site).Scan(&user, &team)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ProjectOwner{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.ProjectOwner{}, err
	}
	if user.Valid {
		return domain.UserOwner(domain.UserID(user.String)), nil
	}
	return domain.TeamOwner(domain.TeamID(team.String)), nil
}

func ownerName(ctx context.Context, q queryer, owner domain.ProjectOwner) (string, error) {
	table, id := "users", string(owner.User())
	if owner.User() == "" {
		table, id = "teams", string(owner.Team())
	}
	var name string
	err := q.QueryRowContext(ctx, `SELECT name FROM `+table+` WHERE id = ?`, id).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", domain.ErrNotFound
	}
	return name, err
}

func ownerColumn(owner domain.ProjectOwner) (col, id string) {
	if owner.User() != "" {
		return "owner_user_id", string(owner.User())
	}
	return "owner_team_id", string(owner.Team())
}

func sumSizes(files []domain.VersionFile) int64 {
	var n int64
	for _, f := range files {
		n += f.Size
	}
	return n
}
