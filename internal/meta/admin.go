package meta

import (
	"context"
	"time"

	"github.com/noomz/artifact-host/internal/domain"
)

// adminVersions is how many of a site's newest committed versions AdminSites
// returns.
const adminVersions = 5

// AdminSite is a site as the admin dashboard lists it: the site, its owner's
// name, and its current version's title, digest, bytes and time. A site with
// no current version has empty strings and zeros there.
type AdminSite struct {
	domain.Site
	OwnerName string
	Title     string
	Digest    string
	Bytes     int64
	Updated   time.Time
	// Stored is the bytes of every version row of the site.
	Stored int64
	// Versions are the site's newest committed versions, newest first.
	Versions []VersionInfo
}

// VersionInfo is one committed version in a site's history.
type VersionInfo struct {
	ID      domain.VersionID
	Seq     int64
	Created time.Time
	Bytes   int64
}

// AdminSites lists every site, by id, for the admin dashboard.
func (m *DB) AdminSites(ctx context.Context) ([]AdminSite, error) {
	rows, err := m.sql.QueryContext(ctx, `SELECT s.id, s.owner_id, COALESCE(u.name, ''), COALESCE(s.team_id, ''), s.visibility,
  COALESCE(s.current_version, ''), s.name, s.data,
  COALESCE(v.title, ''), COALESCE(v.digest, ''), COALESCE(v.bytes, 0), COALESCE(v.created_at, 0),
  (SELECT COALESCE(sum(bytes), 0) FROM versions a WHERE a.site_id = s.id)
FROM sites s
LEFT JOIN users u ON u.id = s.owner_id
LEFT JOIN versions v ON v.id = s.current_version
ORDER BY s.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AdminSite
	index := map[domain.SiteID]int{}
	for rows.Next() {
		var a AdminSite
		var updated int64
		if err := rows.Scan(&a.ID, &a.Owner, &a.OwnerName, &a.Team, &a.Visibility, &a.Current, &a.Name, &a.Data,
			&a.Title, &a.Digest, &a.Bytes, &updated, &a.Stored); err != nil {
			return nil, err
		}
		if updated > 0 {
			a.Updated = time.Unix(updated, 0)
		}
		index[a.ID] = len(out)
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	history, err := m.recentVersions(ctx)
	if err != nil {
		return nil, err
	}
	for site, vs := range history {
		if i, ok := index[site]; ok {
			out[i].Versions = vs
		}
	}
	return out, nil
}

// recentVersions returns each site's newest committed versions, newest first.
func (m *DB) recentVersions(ctx context.Context) (map[domain.SiteID][]VersionInfo, error) {
	rows, err := m.sql.QueryContext(ctx, `SELECT site_id, id, seq, created_at, COALESCE(bytes, 0) FROM (
  SELECT site_id, id, seq, created_at, bytes, row_number() OVER (PARTITION BY site_id ORDER BY seq DESC) AS n
  FROM versions WHERE state = ?
) WHERE n <= ? ORDER BY site_id, seq DESC`, domain.VersionCommitted, adminVersions)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[domain.SiteID][]VersionInfo{}
	for rows.Next() {
		var site domain.SiteID
		var v VersionInfo
		var created int64
		if err := rows.Scan(&site, &v.ID, &v.Seq, &created, &v.Bytes); err != nil {
			return nil, err
		}
		v.Created = time.Unix(created, 0)
		out[site] = append(out[site], v)
	}
	return out, rows.Err()
}
