package meta

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/noomz/artifact-host/internal/domain"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// queryer is a *sql.DB or a *sql.Tx. Inside a transaction pass the tx: the DB
// has one connection, so a query on m.sql would wait for the tx forever.
type queryer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// addNodes creates the project → folder → artifact tree and puts every
// existing site in a Default project owned by its owner. It only adds; the
// sites table and its grants are untouched.
func addNodes(tx *sql.Tx) error {
	if _, err := tx.Exec(`
CREATE TABLE nodes (
  id TEXT PRIMARY KEY,
  kind TEXT NOT NULL CHECK (kind IN ('project', 'folder', 'artifact')),
  parent_id TEXT REFERENCES nodes(id),
  project_id TEXT NOT NULL REFERENCES nodes(id),
  name TEXT NOT NULL DEFAULT '',
  owner_user_id TEXT REFERENCES users(id),
  owner_team_id TEXT REFERENCES teams(id),
  visibility TEXT CHECK (visibility IN ('public', 'team', 'owner', 'inherit')),
  team_id TEXT REFERENCES teams(id),
  thumbnails TEXT NOT NULL DEFAULT 'inherit' CHECK (thumbnails IN ('on', 'off', 'inherit')),
  state TEXT NOT NULL DEFAULT 'live' CHECK (state IN ('live', 'deleting')),
  CHECK ((kind = 'project') = (parent_id IS NULL)),
  CHECK (kind <> 'project' OR project_id = id),
  CHECK (CASE WHEN kind = 'project' THEN (owner_user_id IS NULL) <> (owner_team_id IS NULL)
    ELSE owner_user_id IS NULL AND owner_team_id IS NULL END)
);
CREATE INDEX nodes_parent ON nodes (parent_id);
CREATE INDEX nodes_project ON nodes (project_id);
CREATE INDEX nodes_owner_user ON nodes (owner_user_id);
CREATE INDEX nodes_owner_team ON nodes (owner_team_id);
CREATE UNIQUE INDEX nodes_default_project ON nodes (owner_user_id)
  WHERE kind = 'project' AND name = 'Default' AND state = 'live';
CREATE TRIGGER nodes_drop_artifact AFTER DELETE ON sites BEGIN
  DELETE FROM nodes WHERE id = OLD.id AND kind = 'artifact';
END;
`); err != nil {
		return err
	}
	owners, err := tx.Query(`SELECT DISTINCT owner_id FROM sites ORDER BY owner_id`)
	if err != nil {
		return err
	}
	var ids []domain.UserID
	for owners.Next() {
		var id domain.UserID
		if err := owners.Scan(&id); err != nil {
			owners.Close()
			return err
		}
		ids = append(ids, id)
	}
	owners.Close()
	if err := owners.Err(); err != nil {
		return err
	}
	for _, owner := range ids {
		// Step 11 adds is_default, so this step cannot use insertProject.
		id := newNodeID()
		if _, err := tx.Exec(`INSERT INTO nodes (id, kind, project_id, name, owner_user_id, visibility)
VALUES (?, 'project', ?, ?, ?, 'inherit')`, id, id, domain.DefaultProject, owner); err != nil {
			return err
		}
	}
	_, err = tx.Exec(`INSERT INTO nodes (id, kind, parent_id, project_id)
SELECT s.id, 'artifact', p.id, p.id FROM sites s
JOIN nodes p ON p.kind = 'project' AND p.owner_user_id = s.owner_id AND p.name = 'Default'`)
	return err
}

func newNodeID() domain.NodeID {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return domain.NodeID(hex.EncodeToString(b[:]))
}

// An artifact's name, visibility, and team live in its sites row, which
// publish and rename already write. A missing visibility reads as "", which
// admits no one, so bad data fails closed.
const nodeCols = `n.id, n.kind, COALESCE(n.parent_id, ''), n.project_id,
CASE n.kind WHEN 'artifact' THEN COALESCE(s.name, '') ELSE n.name END,
COALESCE(p.owner_user_id, ''), COALESCE(p.owner_team_id, ''),
COALESCE(CASE n.kind WHEN 'artifact' THEN s.visibility ELSE n.visibility END, ''),
COALESCE(CASE n.kind WHEN 'artifact' THEN s.team_id ELSE n.team_id END, ''),
n.thumbnails, n.state`

const nodeJoins = ` JOIN nodes p ON p.id = n.project_id LEFT JOIN sites s ON s.id = n.id`

const byKindName = ` ORDER BY CASE n.kind WHEN 'project' THEN 0 WHEN 'folder' THEN 1 ELSE 2 END, 5, n.id`

// subtreeIDs is a CTE named down over a node and all its descendants. UNION
// rather than UNION ALL ends the walk even on a corrupt parent cycle.
const subtreeIDs = `WITH RECURSIVE down(id) AS (
  SELECT id FROM nodes WHERE id = ?
  UNION
  SELECT n.id FROM nodes n JOIN down ON n.parent_id = down.id
) `

func scanNode(r interface{ Scan(...any) error }) (domain.Node, error) {
	var n domain.Node
	var user domain.UserID
	var team domain.TeamID
	if err := r.Scan(&n.ID, &n.Kind, &n.Parent, &n.Project, &n.Name, &user, &team, &n.Visibility, &n.Team, &n.Thumbnails, &n.State); err != nil {
		return domain.Node{}, err
	}
	n.Owner = domain.UserOwner(user)
	if team != "" {
		n.Owner = domain.TeamOwner(team)
	}
	return n, nil
}

func queryNodes(ctx context.Context, q queryer, query string, args ...any) ([]domain.Node, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.Node{}
	for rows.Next() {
		n, err := scanNode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func nodeByID(ctx context.Context, q queryer, id domain.NodeID) (domain.Node, error) {
	n, err := scanNode(q.QueryRowContext(ctx, `SELECT `+nodeCols+` FROM nodes n`+nodeJoins+` WHERE n.id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Node{}, domain.ErrNotFound
	}
	return n, err
}

func (m *DB) Node(ctx context.Context, id domain.NodeID) (domain.Node, error) {
	return nodeByID(ctx, m.sql, id)
}

// Chain returns the node and its ancestors, nearest first, ending at its
// project.
func (m *DB) Chain(ctx context.Context, id domain.NodeID) ([]domain.Node, error) {
	return chain(ctx, m.sql, id)
}

func chain(ctx context.Context, q queryer, id domain.NodeID) ([]domain.Node, error) {
	nodes, err := queryNodes(ctx, q, `WITH RECURSIVE up(id, depth) AS (
  SELECT id, 0 FROM nodes WHERE id = ?
  UNION ALL
  SELECT n.parent_id, up.depth + 1 FROM nodes n JOIN up ON n.id = up.id
  WHERE n.parent_id IS NOT NULL AND up.depth < 64
) SELECT `+nodeCols+` FROM up JOIN nodes n ON n.id = up.id`+nodeJoins+` ORDER BY up.depth`, id)
	if err != nil {
		return nil, err
	}
	if len(nodes) == 0 {
		return nil, domain.ErrNotFound
	}
	return nodes, nil
}

// Subtree returns the node and all its descendants, containers first, then
// by name.
func (m *DB) Subtree(ctx context.Context, id domain.NodeID) ([]domain.Node, error) {
	return subtree(ctx, m.sql, id)
}

func subtree(ctx context.Context, q queryer, id domain.NodeID) ([]domain.Node, error) {
	nodes, err := queryNodes(ctx, q, subtreeIDs+`SELECT `+nodeCols+` FROM down JOIN nodes n ON n.id = down.id`+nodeJoins+byKindName, id)
	if err != nil {
		return nil, err
	}
	if len(nodes) == 0 {
		return nil, domain.ErrNotFound
	}
	return nodes, nil
}

// ProjectTrees returns every node of each project where p might find
// something: projects p or a team of p's owns, and projects with a node
// whose team visibility names a team of p's. Admin gets every project. The
// caller narrows the result with domain.Discoverable.
func (m *DB) ProjectTrees(ctx context.Context, p domain.Principal) ([]domain.Node, error) {
	teams, err := json.Marshal(append([]domain.TeamID{}, p.Teams...))
	if err != nil {
		return nil, err
	}
	return queryNodes(ctx, m.sql, `WITH mine(team) AS (SELECT value FROM json_each(?))
SELECT `+nodeCols+` FROM nodes n`+nodeJoins+`
WHERE ? OR n.project_id IN (
  SELECT id FROM nodes WHERE kind = 'project' AND (owner_user_id = ? OR owner_team_id IN mine)
  UNION SELECT project_id FROM nodes WHERE visibility = 'team' AND team_id IN mine
  UNION SELECT n2.project_id FROM sites s2 JOIN nodes n2 ON n2.id = s2.id WHERE s2.visibility = 'team' AND s2.team_id IN mine
)`+byKindName, string(teams), p.Admin, p.User)
}

func insertProject(ctx context.Context, q queryer, owner domain.ProjectOwner, name string, vis domain.Visibility, team domain.TeamID, isDefault bool) (domain.NodeID, error) {
	if name == domain.DefaultProject && owner.User() != "" && !isDefault {
		return "", domain.ErrConflict
	}
	id := newNodeID()
	_, err := q.ExecContext(ctx, `INSERT INTO nodes (id, kind, project_id, name, owner_user_id, owner_team_id, visibility, team_id, is_default)
VALUES (?, 'project', ?, ?, ?, ?, ?, ?, ?)`, id, id, name, nullIfEmpty(string(owner.User())), nullIfEmpty(string(owner.Team())), vis, nullIfEmpty(string(team)), isDefault)
	return id, unknownTeam(uniqueConflict(err))
}

// CreateProject returns ErrConflict when a user creates a project named
// Default, which is reserved for the flagged default project, and ErrInvalid
// for a team that does not exist. The caller checks that vis and team fit a
// project.
func (m *DB) CreateProject(ctx context.Context, owner domain.ProjectOwner, name string, vis domain.Visibility, team domain.TeamID) (domain.Node, error) {
	id, err := insertProject(ctx, m.sql, owner, name, vis, team, false)
	if err != nil {
		return domain.Node{}, err
	}
	return m.Node(ctx, id)
}

// CreateFolder adds a folder under a live project or folder. The caller
// checks that the actor may write the parent and that vis and team fit a
// folder.
func (m *DB) CreateFolder(ctx context.Context, parent domain.NodeID, name string, vis domain.Visibility, team domain.TeamID) (domain.Node, error) {
	tx, err := m.sql.BeginTx(ctx, nil)
	if err != nil {
		return domain.Node{}, err
	}
	defer tx.Rollback()
	up, err := chain(ctx, tx, parent)
	if err != nil {
		return domain.Node{}, err
	}
	p := up[0]
	if p.Kind == domain.KindArtifact {
		return domain.Node{}, domain.ErrInvalid
	}
	if p.State != domain.StateLive {
		return domain.Node{}, domain.ErrConflict
	}
	if folders(up)+1 > domain.MaxFolderDepth {
		return domain.Node{}, domain.ErrInvalid
	}
	id := newNodeID()
	if _, err := tx.ExecContext(ctx, `INSERT INTO nodes (id, kind, parent_id, project_id, name, visibility, team_id) VALUES (?, 'folder', ?, ?, ?, ?, ?)`,
		id, p.ID, p.Project, name, vis, nullIfEmpty(string(team))); err != nil {
		return domain.Node{}, unknownTeam(err)
	}
	n, err := nodeByID(ctx, tx, id)
	if err != nil {
		return domain.Node{}, err
	}
	return n, tx.Commit()
}

func folders(nodes []domain.Node) int {
	n := 0
	for _, node := range nodes {
		if node.Kind == domain.KindFolder {
			n++
		}
	}
	return n
}

// RenameNode renames a live project or folder. It returns ErrConflict for a
// default project and for a user project renamed to Default.
func (m *DB) RenameNode(ctx context.Context, id domain.NodeID, name string) error {
	res, err := m.sql.ExecContext(ctx, `UPDATE nodes SET name = ? WHERE id = ? AND kind <> 'artifact' AND state = 'live' AND is_default = 0
  AND NOT (? = ? AND owner_user_id IS NOT NULL)`, name, id, name, domain.DefaultProject)
	if err != nil {
		return uniqueConflict(err)
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		return err
	}
	if _, err := m.Node(ctx, id); err != nil {
		return err
	}
	return domain.ErrConflict
}

// MoveNode reparents a folder or artifact. It rejects with ErrInvalid a move
// of a project, a move under an artifact, a cycle, a folder leaving its
// project, a move into another owner's project, and a folder depth past
// MaxFolderDepth; with ErrConflict a move of or into a node being deleted;
// and with ErrGrantExposed a move that leaves a granted artifact in the
// moved subtree effectively public (V6). A move can turn thumbnails on for
// the subtree, so it requeues its skipped thumbnail jobs.
func (m *DB) MoveNode(ctx context.Context, id, parent domain.NodeID, now time.Time) error {
	tx, err := m.sql.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := moveNode(ctx, tx, id, parent); err != nil {
		return err
	}
	if err := refuseExposedGrants(ctx, tx, id, now); err != nil {
		return err
	}
	if err := requeueSkippedThumbs(ctx, tx, id, now); err != nil {
		return err
	}
	return tx.Commit()
}

// SetVisibility sets a node's own visibility and sharing team: an
// artifact's on its site row, a project's or folder's on its node. The caller
// checks that vis and team fit the node's kind. It returns ErrConflict on a
// node being deleted, ErrInvalid for a team that does not exist, and
// ErrGrantExposed, changing nothing, when a granted artifact in the subtree
// would end up effectively public (V6).
func (m *DB) SetVisibility(ctx context.Context, id domain.NodeID, vis domain.Visibility, team domain.TeamID, now time.Time) error {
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
	table := "nodes"
	if n.Kind == domain.KindArtifact {
		table = "sites"
	}
	if _, err := tx.ExecContext(ctx, `UPDATE `+table+` SET visibility = ?, team_id = ? WHERE id = ?`, vis, nullIfEmpty(string(team)), id); err != nil {
		return unknownTeam(err)
	}
	if err := refuseExposedGrants(ctx, tx, id, now); err != nil {
		return err
	}
	return tx.Commit()
}

func moveNode(ctx context.Context, q queryer, id, parent domain.NodeID) error {
	n, err := nodeByID(ctx, q, id)
	if err != nil {
		return err
	}
	up, err := chain(ctx, q, parent)
	if err != nil {
		return err
	}
	t := up[0]
	switch {
	case n.Kind == domain.KindProject, t.Kind == domain.KindArtifact:
		return domain.ErrInvalid
	case n.State != domain.StateLive, t.State != domain.StateLive:
		return domain.ErrConflict
	case n.Owner != t.Owner:
		return domain.ErrInvalid
	}
	if n.Kind == domain.KindFolder {
		if t.Project != n.Project {
			return domain.ErrInvalid
		}
		for _, a := range up {
			if a.ID == n.ID {
				return domain.ErrInvalid
			}
		}
		var height int
		if err := q.QueryRowContext(ctx, `WITH RECURSIVE down(id, depth) AS (
  SELECT id, 1 FROM nodes WHERE id = ?
  UNION ALL
  SELECT n.id, down.depth + 1 FROM nodes n JOIN down ON n.parent_id = down.id
  WHERE n.kind = 'folder' AND down.depth <= ?
) SELECT max(depth) FROM down`, n.ID, domain.MaxFolderDepth).Scan(&height); err != nil {
			return err
		}
		if folders(up)+height > domain.MaxFolderDepth {
			return domain.ErrInvalid
		}
	}
	_, err = q.ExecContext(ctx, `UPDATE nodes SET parent_id = ?, project_id = ? WHERE id = ?`, t.ID, t.Project, n.ID)
	return err
}

// InsertArtifact inserts a site and its artifact node in one transaction.
// An empty parent means the creator's Default project, created if missing.
// Empty thumbs means inherit. The caller checks that the creator may write
// parent.
func (m *DB) InsertArtifact(ctx context.Context, s domain.Site, parent domain.NodeID, thumbs domain.Thumbnails) error {
	tx, err := m.sql.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if parent == "" {
		if parent, err = defaultProject(ctx, tx, s.Owner); err != nil {
			return err
		}
	}
	p, err := nodeByID(ctx, tx, parent)
	if err != nil {
		return err
	}
	switch {
	case p.Kind == domain.KindArtifact:
		return domain.ErrInvalid
	case p.State != domain.StateLive:
		return domain.ErrConflict
	}
	if thumbs == "" {
		thumbs = domain.ThumbsInherit
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO sites (id, owner_id, team_id, visibility, current_version, name) VALUES (?, ?, ?, ?, ?, ?)`,
		s.ID, s.Owner, nullIfEmpty(string(s.Team)), s.Visibility, nullVersion(s.Current), s.Name); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO nodes (id, kind, parent_id, project_id, thumbnails) VALUES (?, 'artifact', ?, ?, ?)`,
		s.ID, p.ID, p.Project, thumbs); err != nil {
		return err
	}
	return tx.Commit()
}

func defaultProject(ctx context.Context, q queryer, owner domain.UserID) (domain.NodeID, error) {
	var id domain.NodeID
	err := q.QueryRowContext(ctx, `SELECT id FROM nodes WHERE owner_user_id = ? AND is_default = 1`,
		owner).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return insertProject(ctx, q, domain.UserOwner(owner), domain.DefaultProject, domain.VisInherit, "", true)
	}
	return id, err
}

// BeginDelete marks a node and its subtree deleting and returns the subtree.
// A live node with children needs recursive, else ErrConflict. A default
// project is ErrConflict, recursive or not. A node already deleting is a
// delete that stopped partway, so it resumes.
func (m *DB) BeginDelete(ctx context.Context, id domain.NodeID, recursive bool) ([]domain.Node, error) {
	tx, err := m.sql.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	nodes, err := subtree(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	var isDefault bool
	if err := tx.QueryRowContext(ctx, `SELECT is_default FROM nodes WHERE id = ?`, id).Scan(&isDefault); err != nil {
		return nil, err
	}
	if isDefault {
		return nil, domain.ErrConflict
	}
	if nodes[0].State == domain.StateLive && !recursive && len(nodes) > 1 {
		return nil, domain.ErrConflict
	}
	if _, err := tx.ExecContext(ctx, subtreeIDs+`UPDATE nodes SET state = 'deleting' WHERE id IN (SELECT id FROM down)`, id); err != nil {
		return nil, err
	}
	return nodes, tx.Commit()
}

// DeletingRoots returns each node marked deleting whose parent is not, so
// the reconciler can finish each delete that stopped partway from its top.
func (m *DB) DeletingRoots(ctx context.Context) ([]domain.NodeID, error) {
	rows, err := m.sql.QueryContext(ctx, `SELECT n.id FROM nodes n LEFT JOIN nodes p ON p.id = n.parent_id
WHERE n.state = 'deleting' AND (p.id IS NULL OR p.state <> 'deleting') ORDER BY n.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.NodeID
	for rows.Next() {
		var id domain.NodeID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// DeleteContainers removes the projects and folders of a subtree marked by
// BeginDelete. Its artifacts must be gone first: deleting a site row deletes
// its node.
func (m *DB) DeleteContainers(ctx context.Context, id domain.NodeID) error {
	_, err := m.sql.ExecContext(ctx, subtreeIDs+`DELETE FROM nodes WHERE kind <> 'artifact' AND state = 'deleting' AND id IN (SELECT id FROM down)`, id)
	return err
}

// unknownTeam maps a foreign key failure on a team id to ErrInvalid.
func unknownTeam(err error) error {
	var e *sqlite.Error
	if errors.As(err, &e) && e.Code() == sqlite3.SQLITE_CONSTRAINT_FOREIGNKEY {
		return domain.ErrInvalid
	}
	return err
}

// uniqueConflict maps a unique constraint failure, a second live Default
// project for one owner, to ErrConflict.
func uniqueConflict(err error) error {
	var e *sqlite.Error
	if errors.As(err, &e) && e.Code() == sqlite3.SQLITE_CONSTRAINT_UNIQUE {
		return domain.ErrConflict
	}
	return err
}
