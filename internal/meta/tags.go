package meta

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/noomz/artifact-host/internal/domain"
)

var (
	// ErrTooManyTags is a tag past domain.MaxTags on one node or file.
	ErrTooManyTags = fmt.Errorf("%w: at most %d tags per node or file", domain.ErrConflict, domain.MaxTags)
	// ErrInventoryPending is a file tag on a site whose current version has
	// no recorded file inventory yet (V15).
	ErrInventoryPending = fmt.Errorf("%w: file inventory of the current version is not done", domain.ErrConflict)
	// ErrNoSuchFile is a file tag on a path the current version lacks.
	ErrNoSuchFile = fmt.Errorf("%w: no file at that path in the current version", domain.ErrInvalid)
)

// addTags creates node and file tags (V9). File tags key on (site, path), not
// on a version, so they outlive republishes.
func addTags(tx *sql.Tx) error {
	_, err := tx.Exec(`
CREATE TABLE node_tags (
  node_id TEXT NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
  tag TEXT NOT NULL,
  PRIMARY KEY (node_id, tag)
);
CREATE INDEX node_tags_tag ON node_tags (tag);
CREATE TABLE file_tags (
  site_id TEXT NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
  path TEXT NOT NULL,
  tag TEXT NOT NULL,
  PRIMARY KEY (site_id, path, tag)
);
CREATE INDEX file_tags_tag ON file_tags (tag);
`)
	return err
}

// visibleFileTags selects the file tags of the sites in a JSON array whose
// path is in the site's current committed version with a recorded inventory.
// Tags on other paths stay stored but hidden until the path returns.
const visibleFileTags = `SELECT ft.site_id, ft.path, ft.tag FROM file_tags ft
JOIN sites s ON s.id = ft.site_id
JOIN versions v ON v.id = s.current_version AND v.state = 'committed' AND v.bytes IS NOT NULL
JOIN version_files vf ON vf.version_id = v.id AND vf.path = ft.path
WHERE ft.site_id IN (SELECT value FROM json_each(?))`

// AddNodeTag tags a live node and returns its tags. It returns ErrConflict
// for a node being deleted and ErrTooManyTags past the limit. Adding a tag the
// node has changes nothing.
func (m *DB) AddNodeTag(ctx context.Context, id domain.NodeID, tag domain.Tag) ([]domain.Tag, error) {
	return m.inTx(ctx, func(tx *sql.Tx) ([]domain.Tag, error) {
		if _, err := liveNode(ctx, tx, id); err != nil {
			return nil, err
		}
		if err := insertTag(ctx, tx, `INSERT OR IGNORE INTO node_tags (node_id, tag) VALUES (?, ?)`,
			`SELECT count(*) FROM node_tags WHERE node_id = ?`, []any{id}, tag); err != nil {
			return nil, err
		}
		return nodeTags(ctx, tx, id)
	})
}

// RemoveNodeTag untags a live node and returns its tags.
func (m *DB) RemoveNodeTag(ctx context.Context, id domain.NodeID, tag domain.Tag) ([]domain.Tag, error) {
	return m.inTx(ctx, func(tx *sql.Tx) ([]domain.Tag, error) {
		if _, err := liveNode(ctx, tx, id); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM node_tags WHERE node_id = ? AND tag = ?`, id, tag); err != nil {
			return nil, err
		}
		return nodeTags(ctx, tx, id)
	})
}

// AddFileTag tags the file at path, already cleaned, in a live site's current
// version and returns that file's tags. It returns ErrInventoryPending while
// the version's inventory is not done, ErrNoSuchFile when the version lacks
// path, and ErrTooManyTags past the limit.
func (m *DB) AddFileTag(ctx context.Context, site domain.SiteID, path string, tag domain.Tag) ([]domain.Tag, error) {
	return m.inTx(ctx, func(tx *sql.Tx) ([]domain.Tag, error) {
		if err := liveSite(ctx, tx, site); err != nil {
			return nil, err
		}
		var ver domain.VersionID
		var bytes sql.NullInt64
		err := tx.QueryRowContext(ctx, `SELECT v.id, v.bytes FROM sites s JOIN versions v ON v.id = s.current_version
WHERE s.id = ? AND v.state = 'committed'`, site).Scan(&ver, &bytes)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return nil, ErrNoSuchFile
		case err != nil:
			return nil, err
		case !bytes.Valid:
			return nil, ErrInventoryPending
		}
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM version_files WHERE version_id = ? AND path = ?`, ver, path).Scan(&n); err != nil {
			return nil, err
		}
		if n == 0 {
			return nil, ErrNoSuchFile
		}
		if err := insertTag(ctx, tx, `INSERT OR IGNORE INTO file_tags (site_id, path, tag) VALUES (?, ?, ?)`,
			`SELECT count(*) FROM file_tags WHERE site_id = ? AND path = ?`, []any{site, path}, tag); err != nil {
			return nil, err
		}
		return fileTags(ctx, tx, site, path)
	})
}

// RemoveFileTag untags the file at path in a live site and returns the
// file's visible tags. The path need not be in the current version, so a tag
// hidden by a republish can still be removed.
func (m *DB) RemoveFileTag(ctx context.Context, site domain.SiteID, path string, tag domain.Tag) ([]domain.Tag, error) {
	return m.inTx(ctx, func(tx *sql.Tx) ([]domain.Tag, error) {
		if err := liveSite(ctx, tx, site); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM file_tags WHERE site_id = ? AND path = ? AND tag = ?`, site, path, tag); err != nil {
			return nil, err
		}
		return fileTags(ctx, tx, site, path)
	})
}

// Tags returns the tags of the nodes ids and, for those that are artifacts,
// the visible tags of their files by path. It checks no ACL.
func (m *DB) Tags(ctx context.Context, ids []domain.NodeID) (map[domain.NodeID][]domain.Tag, map[domain.SiteID]map[string][]domain.Tag, error) {
	list, err := json.Marshal(append([]domain.NodeID{}, ids...))
	if err != nil {
		return nil, nil, err
	}
	nodes := map[domain.NodeID][]domain.Tag{}
	if err := eachRow(ctx, m.sql, func(r *sql.Rows) error {
		var id domain.NodeID
		var tag domain.Tag
		if err := r.Scan(&id, &tag); err != nil {
			return err
		}
		nodes[id] = append(nodes[id], tag)
		return nil
	}, `SELECT node_id, tag FROM node_tags WHERE node_id IN (SELECT value FROM json_each(?)) ORDER BY node_id, tag`, string(list)); err != nil {
		return nil, nil, err
	}
	files := map[domain.SiteID]map[string][]domain.Tag{}
	if err := eachRow(ctx, m.sql, func(r *sql.Rows) error {
		var site domain.SiteID
		var path string
		var tag domain.Tag
		if err := r.Scan(&site, &path, &tag); err != nil {
			return err
		}
		if files[site] == nil {
			files[site] = map[string][]domain.Tag{}
		}
		files[site][path] = append(files[site][path], tag)
		return nil
	}, visibleFileTags+` ORDER BY ft.site_id, ft.path, ft.tag`, string(list)); err != nil {
		return nil, nil, err
	}
	return nodes, files, nil
}

func (m *DB) inTx(ctx context.Context, fn func(*sql.Tx) ([]domain.Tag, error)) ([]domain.Tag, error) {
	tx, err := m.sql.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	out, err := fn(tx)
	if err != nil {
		return nil, err
	}
	return out, tx.Commit()
}

func liveNode(ctx context.Context, q queryer, id domain.NodeID) (domain.Node, error) {
	n, err := nodeByID(ctx, q, id)
	if err != nil {
		return domain.Node{}, err
	}
	if n.State != domain.StateLive {
		return domain.Node{}, domain.ErrConflict
	}
	return n, nil
}

func liveSite(ctx context.Context, q queryer, site domain.SiteID) error {
	n, err := liveNode(ctx, q, domain.NodeID(site))
	if err == nil && n.Kind != domain.KindArtifact {
		return domain.ErrNotFound
	}
	return err
}

// insertTag runs insert with key and tag, then, if it added a row, refuses
// with ErrTooManyTags when count over key passes domain.MaxTags.
func insertTag(ctx context.Context, tx *sql.Tx, insert, count string, key []any, tag domain.Tag) error {
	res, err := tx.ExecContext(ctx, insert, append(key, tag)...)
	if err != nil {
		return err
	}
	if added, err := res.RowsAffected(); err != nil || added == 0 {
		return err
	}
	var n int
	if err := tx.QueryRowContext(ctx, count, key...).Scan(&n); err != nil {
		return err
	}
	if n > domain.MaxTags {
		return ErrTooManyTags
	}
	return nil
}

func nodeTags(ctx context.Context, q queryer, id domain.NodeID) ([]domain.Tag, error) {
	return queryTags(ctx, q, `SELECT tag FROM node_tags WHERE node_id = ? ORDER BY tag`, id)
}

func fileTags(ctx context.Context, q queryer, site domain.SiteID, path string) ([]domain.Tag, error) {
	list, err := json.Marshal([]domain.SiteID{site})
	if err != nil {
		return nil, err
	}
	return queryTags(ctx, q, `SELECT tag FROM (`+visibleFileTags+`) WHERE path = ? ORDER BY tag`, string(list), path)
}

func queryTags(ctx context.Context, q queryer, query string, args ...any) ([]domain.Tag, error) {
	out := []domain.Tag{}
	err := eachRow(ctx, q, func(r *sql.Rows) error {
		var tag domain.Tag
		if err := r.Scan(&tag); err != nil {
			return err
		}
		out = append(out, tag)
		return nil
	}, query, args...)
	return out, err
}

func eachRow(ctx context.Context, q queryer, scan func(*sql.Rows) error, query string, args ...any) error {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}
