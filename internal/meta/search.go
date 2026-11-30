package meta

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/base64"
	"encoding/json"
	"path"
	"slices"
	"strings"

	"github.com/noomz/artifact-host/internal/domain"

	"modernc.org/sqlite"
)

// addSearchIndex lets search walk a node's children from the index alone.
// It leads with parent_id, so it replaces nodes_parent.
func addSearchIndex(tx *sql.Tx) error {
	_, err := tx.Exec(`CREATE INDEX nodes_walk ON nodes (parent_id, state, kind, id, name, visibility, team_id);
DROP INDEX nodes_parent;`)
	return err
}

func init() {
	sqlite.MustRegisterDeterministicScalarFunction("ah_fold", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		s, _ := args[0].(string)
		return domain.Fold(s), nil
	})
}

// SearchQuery is one page of a search (V10). Q matches node names and file
// paths within their artifact, case-insensitively. Every tag in Tags must be
// on the node, or on the file for file results. Kind "" means every kind.
// In, when set, keeps what lies below that node, and its files when it is an
// artifact; the caller checks that Actor may find In. After is the previous
// page's next cursor.
type SearchQuery struct {
	Actor domain.Principal
	Q     string
	Tags  []domain.Tag
	Kind  domain.ItemKind
	In    domain.NodeID
	After *Cursor
	Limit int
}

// SearchItem is a node, or a file of an artifact's current version, which
// then carries the artifact's ID and the file's path. Path is the names from
// the project down, joined by "/", with an unnamed artifact shown by its ID.
type SearchItem struct {
	Kind     domain.ItemKind
	ID       domain.NodeID
	Name     string
	Path     string
	FilePath string
	Tags     []domain.Tag
}

// Cursor is the sort key of the last item on a page. Results are ordered by
// node path, then kind, ID, and file path, which together are unique. A
// file sorts by its artifact's path, so it follows its artifact.
type Cursor struct {
	Path string
	Rank int
	ID   domain.NodeID
	File string
}

// String encodes c for a client, which passes it back unchanged.
func (c Cursor) String() string {
	b, _ := json.Marshal([]any{c.Path, c.Rank, c.ID, c.File})
	return base64.RawURLEncoding.EncodeToString(b)
}

// ParseCursor decodes a cursor made by Cursor.String.
func ParseCursor(s string) (Cursor, error) {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return Cursor{}, domain.ErrInvalid
	}
	var c Cursor
	if err := json.Unmarshal(b, &[]any{&c.Path, &c.Rank, &c.ID, &c.File}); err != nil {
		return Cursor{}, domain.ErrInvalid
	}
	return c, nil
}

const owns = `(coalesce(n.owner_user_id = :user, 0) OR coalesce(n.owner_team_id IN mine, 0))`

// admits is domain.satisfies for one level with visibility vis and team
// team, given whether the caller owns the project: public and inherit admit
// anyone, owner the project's owner, team the owner and members of the
// level's team. Anything else, NULL included, admits no one.
func admits(vis, team, owns string) string {
	return `(CASE ` + vis + ` WHEN 'public' THEN 1 WHEN 'inherit' THEN 1 WHEN 'owner' THEN ` + owns +
		` WHEN 'team' THEN ` + owns + ` OR coalesce(` + team + ` IN mine, 0) ELSE 0 END)`
}

// shares is whether a level has team visibility naming a team of the caller's.
func shares(vis, team string) string {
	return `(` + vis + ` IS 'team' AND coalesce(` + team + ` IN mine, 0))`
}

// An artifact's own visibility and team live in its sites row.
const (
	stepVis  = `(CASE n.kind WHEN 'artifact' THEN s.visibility ELSE n.visibility END)`
	stepTeam = `(CASE n.kind WHEN 'artifact' THEN s.team_id ELSE n.team_id END)`
	stepName = `(CASE WHEN n.kind <> 'artifact' THEN n.name WHEN s.name <> '' THEN s.name ELSE n.id END)`
)

// matches is whether column col holds the search text, compared as
// domain.Fold does. On ASCII text domain.Fold is ASCII case folding, which
// LIKE does natively, so ah_fold runs only on text with other runes.
func matches(col string) string {
	return `(:q = '' OR CASE WHEN length(` + col + `) = length(CAST(` + col + ` AS BLOB)) THEN ` + col +
		` LIKE :like ESCAPE '\' ELSE instr(ah_fold(` + col + `), :q) > 0 END)`
}

// finds is domain.Discoverable for a level, given that every level above it
// admits the caller: the caller is admin, or this level admits the caller
// and the caller owns the project or some level so far shares it.
func finds(ok, owns, shared string) string {
	return `(:admin OR (` + ok + ` AND (` + owns + ` OR ` + shared + `)))`
}

// keyOf is a level's sort key: its path from the first level the caller may
// find, or ” when the caller may not find it.
func keyOf(finds, parent, name string) string {
	return `(CASE WHEN ` + finds + ` THEN ` + parent + ` || ` + name + ` ELSE '' END)`
}

var (
	rootOK      = `(:admin OR ` + admits("n.visibility", "n.team_id", owns) + `)`
	rootShared  = shares("n.visibility", "n.team_id")
	rootFinds   = finds(rootOK, owns, rootShared)
	childOK     = `(:admin OR ` + admits(stepVis, stepTeam, "w.owns") + `)`
	childShared = `(w.shared OR ` + shares(stepVis, stepTeam) + `)`
	childFinds  = finds(childOK, "w.owns", childShared)
)

// searchSQL walks each project the caller might find something in, carrying
// what domain.Discoverable needs: whether the caller owns the project,
// whether every level so far admits the caller (a level that does not ends
// the walk, since nothing under it can), and whether some level shares the
// chain with a team of the caller's. Nodes being deleted end the walk too.
//
// The nodes of a chain the caller may not find are always its top: every
// level admits the caller, ownership is the project's, and sharing only
// turns on going down. A row's key is its path from the first node the
// caller may find, so no path shows a hidden ancestor's name, and ” for a
// node the caller may not find.
//
// The walk's queue is ordered by the result order, (key, rank, id, file).
// Each row the walk adds sorts after the row that added it: a child's key
// extends its parent's, a file follows its artifact, and a hidden node's ”
// sorts first. So rows leave the queue in result order, and the outer query
// stops at the page's end without sorting the whole scope. A subtree whose
// keys all sort before the cursor is not walked. Scope is applied before the
// name, tag, kind, and in filters, and before the page is cut; files are
// filtered before they join the queue.
var searchSQL = `WITH RECURSIVE
mine(team) AS (SELECT value FROM json_each(:teams)),
want(tag) AS (SELECT value FROM json_each(:tags)),
hasq(version) AS MATERIALIZED (SELECT DISTINCT version_id FROM version_files vf WHERE :q <> '' AND ` + matches("vf.path") + `),
roots(id) AS (
  SELECT id FROM nodes WHERE kind = 'project' AND (:admin OR owner_user_id = :user OR owner_team_id IN mine)
  UNION SELECT project_id FROM nodes WHERE visibility = 'team' AND team_id IN mine
  UNION SELECT n.project_id FROM sites s JOIN nodes n ON n.id = s.id WHERE s.visibility = 'team' AND s.team_id IN mine
),
walk(key, rank, id, file, kind, name, finds, owns, ok, shared, below, current, depth) AS (
  SELECT ` + keyOf(rootFinds, "''", "n.name") + `, 0, n.id, '', 'project', n.name, ` + rootFinds + `,
    ` + owns + `, ` + rootOK + `, ` + rootShared + `, 0, 0, 0
  FROM nodes n WHERE n.id IN roots AND n.state = 'live'
    AND (:in = '' OR n.id = (SELECT project_id FROM nodes WHERE id = :in))
  UNION ALL
  SELECT ` + keyOf(childFinds, "CASE WHEN w.key <> '' THEN w.key || '/' ELSE '' END", stepName) + `,
    CASE n.kind WHEN 'folder' THEN 1 ELSE 2 END, n.id, '', n.kind,
    CASE n.kind WHEN 'artifact' THEN s.name ELSE n.name END, ` + childFinds + `,
    w.owns, ` + childOK + `, ` + childShared + `, w.below OR w.id = :in, s.current_version, w.depth + 1
  FROM walk w JOIN nodes n ON n.parent_id = w.id LEFT JOIN sites s ON s.id = n.id
  WHERE w.rank < 2 AND w.ok AND n.state = 'live' AND w.depth < 64
    AND NOT (:after AND w.finds AND w.key || '0' <= :cpath)
  UNION ALL
  SELECT w.key, 3, w.id, vf.path, 'file', '', 1, w.owns, w.ok, w.shared, w.below, 1, w.depth + 1
  FROM walk w CROSS JOIN versions v ON v.id = w.current AND v.state = 'committed' AND v.bytes IS NOT NULL
  CROSS JOIN version_files vf ON vf.version_id = v.id
  WHERE w.rank = 2 AND w.finds AND (:q = '' OR w.current IN hasq) AND NOT (:after AND w.key < :cpath)
    AND (:in = '' OR w.below OR w.id = :in) AND (:kind = '' OR :kind = 'file')
    AND ` + matches("vf.path") + `
    AND (:ntags = 0 OR (w.id, vf.path) IN (SELECT site_id, path FROM file_tags WHERE tag IN want GROUP BY site_id, path HAVING count(*) = :ntags))
  ORDER BY 1, 2, 3, 4
)
SELECT key, rank, id, file, kind, name FROM walk
WHERE finds AND (NOT :after OR (key, rank, id, file) > (:cpath, :crank, :cid, :cfile))
  AND (rank = 3 OR ((:in = '' OR below) AND (:kind = '' OR kind = :kind) AND (kind <> 'artifact' OR current IS NOT NULL)
    AND ` + matches("name") + `
    AND (:ntags = 0 OR id IN (SELECT node_id FROM node_tags WHERE tag IN want GROUP BY node_id HAVING count(*) = :ntags))))
LIMIT :limit`

var likeEscaper = strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`)

// Search returns one page of the nodes and files q.Actor may find (V10),
// with their tags, and the cursor of the next page, nil on the last. It
// checks no access to q.In.
func (m *DB) Search(ctx context.Context, q SearchQuery) ([]SearchItem, *Cursor, error) {
	teams, err := json.Marshal(append([]domain.TeamID{}, q.Actor.Teams...))
	if err != nil {
		return nil, nil, err
	}
	want := slices.Compact(slices.Sorted(slices.Values(q.Tags)))
	tags, err := json.Marshal(append([]domain.Tag{}, want...))
	if err != nil {
		return nil, nil, err
	}
	fold := domain.Fold(q.Q)
	var after Cursor
	if q.After != nil {
		after = *q.After
	}
	items := []SearchItem{}
	var keys []Cursor
	err = eachRow(ctx, m.sql, func(r *sql.Rows) error {
		var k Cursor
		var it SearchItem
		if err := r.Scan(&k.Path, &k.Rank, &k.ID, &k.File, &it.Kind, &it.Name); err != nil {
			return err
		}
		it.ID, it.Path, it.FilePath, it.Tags = k.ID, k.Path, k.File, []domain.Tag{}
		if it.Kind == domain.ItemFile {
			it.Name, it.Path = path.Base(it.FilePath), it.Path+"/"+it.FilePath
		}
		items, keys = append(items, it), append(keys, k)
		return nil
	}, searchSQL,
		sql.Named("teams", string(teams)), sql.Named("tags", string(tags)), sql.Named("ntags", len(want)),
		sql.Named("admin", q.Actor.Admin), sql.Named("user", string(q.Actor.User)),
		sql.Named("in", string(q.In)), sql.Named("kind", string(q.Kind)), sql.Named("q", fold), sql.Named("like", "%"+likeEscaper.Replace(fold)+"%"),
		sql.Named("after", q.After != nil), sql.Named("cpath", after.Path), sql.Named("crank", after.Rank),
		sql.Named("cid", string(after.ID)), sql.Named("cfile", after.File), sql.Named("limit", q.Limit+1))
	if err != nil {
		return nil, nil, err
	}
	var next *Cursor
	if len(items) > q.Limit {
		items = items[:q.Limit]
		next = &keys[q.Limit-1]
	}
	return items, next, m.tagItems(ctx, items)
}

// tagItems fills in each item's tags: a node's own, or a file's.
func (m *DB) tagItems(ctx context.Context, items []SearchItem) error {
	var nodes []domain.NodeID
	var files [][2]string
	at := map[[2]string]*SearchItem{}
	for i := range items {
		it := &items[i]
		at[[2]string{string(it.ID), it.FilePath}] = it
		if it.Kind == domain.ItemFile {
			files = append(files, [2]string{string(it.ID), it.FilePath})
		} else {
			nodes = append(nodes, it.ID)
		}
	}
	nodeList, err := json.Marshal(append([]domain.NodeID{}, nodes...))
	if err != nil {
		return err
	}
	fileList, err := json.Marshal(append([][2]string{}, files...))
	if err != nil {
		return err
	}
	return eachRow(ctx, m.sql, func(r *sql.Rows) error {
		var id, file string
		var tag domain.Tag
		if err := r.Scan(&id, &file, &tag); err != nil {
			return err
		}
		it := at[[2]string{id, file}]
		it.Tags = append(it.Tags, tag)
		return nil
	}, `SELECT node_id, '', tag FROM node_tags WHERE node_id IN (SELECT value FROM json_each(?))
UNION ALL
SELECT site_id, path, tag FROM file_tags
WHERE (site_id, path) IN (SELECT value ->> 0, value ->> 1 FROM json_each(?))
ORDER BY 1, 2, 3`, string(nodeList), string(fileList))
}
