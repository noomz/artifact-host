package meta

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/noomz/artifact-host/internal/domain"

	_ "modernc.org/sqlite"
)

type DB struct {
	sql *sql.DB
}

func Open(path string) (*DB, error) {
	db, err := openSQLite(path, migrations)
	if err != nil {
		return nil, err
	}
	return &DB{sql: db}, nil
}

// openSQLite opens one SQLite file with one connection and applies steps.
func openSQLite(path string, steps []migration) (*sql.DB, error) {
	// The pragma is per connection, so it goes in the DSN to reach any
	// connection database/sql opens later. Grant cleanup depends on cascades.
	// Every transaction begins IMMEDIATE, taking the write lock up front, so
	// what one reads cannot change before it writes (V6).
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	db, err := sql.Open("sqlite", path+sep+"_pragma=foreign_keys(1)&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := migrate(db, steps); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

func (m *DB) Close() error { return m.sql.Close() }

func (m *DB) CreateUser(ctx context.Context, id domain.UserID, name string, tokenHash []byte) error {
	_, err := m.sql.ExecContext(ctx, `INSERT INTO users (id, name, token_hash) VALUES (?, ?, ?)`, id, name, tokenHash)
	return err
}

func (m *DB) UserByTokenHash(ctx context.Context, tokenHash []byte) (domain.User, error) {
	var u domain.User
	err := m.sql.QueryRowContext(ctx, `SELECT id, name FROM users WHERE token_hash = ?`, tokenHash).Scan(&u.ID, &u.Name)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.User{}, domain.ErrUnauthorized
	}
	return u, err
}

func (m *DB) User(ctx context.Context, id domain.UserID) (domain.User, error) {
	var u domain.User
	err := m.sql.QueryRowContext(ctx, `SELECT id, name FROM users WHERE id = ?`, id).Scan(&u.ID, &u.Name)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.User{}, domain.ErrNotFound
	}
	return u, err
}

func (m *DB) CreateTeam(ctx context.Context, id domain.TeamID, name string) error {
	_, err := m.sql.ExecContext(ctx, `INSERT INTO teams (id, name) VALUES (?, ?)`, id, name)
	return err
}

func (m *DB) AddMember(ctx context.Context, team domain.TeamID, user domain.UserID) error {
	_, err := m.sql.ExecContext(ctx, `INSERT OR IGNORE INTO team_members (team_id, user_id) VALUES (?, ?)`, team, user)
	return err
}

func (m *DB) TeamsForUser(ctx context.Context, user domain.UserID) ([]domain.TeamID, error) {
	rows, err := m.sql.QueryContext(ctx, `SELECT team_id FROM team_members WHERE user_id = ?`, user)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.TeamID
	for rows.Next() {
		var id domain.TeamID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// InsertSite inserts a site into its owner's Default project.
func (m *DB) InsertSite(ctx context.Context, s domain.Site) error {
	return m.InsertArtifact(ctx, s, "", "")
}

// SetSiteData turns the owner's data switch for a site on or off
// (site-data §C).
func (m *DB) SetSiteData(ctx context.Context, id domain.SiteID, on bool) error {
	res, err := m.sql.ExecContext(ctx, `UPDATE sites SET data = ? WHERE id = ?`, on, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		err = domain.ErrNotFound
	}
	return err
}

func (m *DB) Site(ctx context.Context, id domain.SiteID) (domain.Site, error) {
	var s domain.Site
	var team sql.NullString
	var cur sql.NullString
	err := m.sql.QueryRowContext(ctx, `SELECT id, owner_id, team_id, visibility, current_version, name, data FROM sites WHERE id = ?`, id).
		Scan(&s.ID, &s.Owner, &team, &s.Visibility, &cur, &s.Name, &s.Data)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Site{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Site{}, err
	}
	if team.Valid {
		s.Team = domain.TeamID(team.String)
	}
	if cur.Valid {
		s.Current = domain.VersionID(cur.String)
	}
	return s, nil
}

func nullVersion(v domain.VersionID) any {
	if v == "" {
		return nil
	}
	return string(v)
}

func (m *DB) ListUsers(ctx context.Context) ([]domain.User, error) {
	rows, err := m.sql.QueryContext(ctx, `SELECT id, name FROM users ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.User
	for rows.Next() {
		var u domain.User
		if err := rows.Scan(&u.ID, &u.Name); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (m *DB) SetUserTokenHash(ctx context.Context, id domain.UserID, tokenHash []byte) error {
	res, err := m.sql.ExecContext(ctx, `UPDATE users SET token_hash = ? WHERE id = ?`, tokenHash, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return domain.ErrNotFound
	}
	return nil
}

// DeleteUser removes the user's default project when it is empty. It returns
// ErrConflict while the user owns any other project, empty ones included, a
// default project with content, or created any site.
func (m *DB) DeleteUser(ctx context.Context, id domain.UserID) error {
	tx, err := m.sql.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM nodes WHERE owner_user_id = ? AND is_default = 1
AND NOT EXISTS (SELECT 1 FROM nodes c WHERE c.parent_id = nodes.id)`, id); err != nil {
		return err
	}
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM sites WHERE owner_id = ?) + (SELECT COUNT(*) FROM nodes WHERE owner_user_id = ?)`, id, id).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return domain.ErrConflict
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM users WHERE id = ?`, id)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return domain.ErrNotFound
	}
	return tx.Commit()
}

func (m *DB) ListTeams(ctx context.Context) ([]domain.Team, error) {
	rows, err := m.sql.QueryContext(ctx, `SELECT id, name FROM teams ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Team
	for rows.Next() {
		var t domain.Team
		if err := rows.Scan(&t.ID, &t.Name); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (m *DB) Team(ctx context.Context, id domain.TeamID) (domain.Team, error) {
	var t domain.Team
	err := m.sql.QueryRowContext(ctx, `SELECT id, name FROM teams WHERE id = ?`, id).Scan(&t.ID, &t.Name)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Team{}, domain.ErrNotFound
	}
	return t, err
}

func (m *DB) Members(ctx context.Context, team domain.TeamID) ([]domain.User, error) {
	rows, err := m.sql.QueryContext(ctx, `SELECT u.id, u.name FROM team_members m JOIN users u ON u.id = m.user_id WHERE m.team_id = ? ORDER BY u.name`, team)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.User
	for rows.Next() {
		var u domain.User
		if err := rows.Scan(&u.ID, &u.Name); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (m *DB) RemoveMember(ctx context.Context, team domain.TeamID, user domain.UserID) error {
	_, err := m.sql.ExecContext(ctx, `DELETE FROM team_members WHERE team_id = ? AND user_id = ?`, team, user)
	return err
}

// DeleteTeam returns ErrConflict while the team owns any project or is the
// team of any node or site.
func (m *DB) DeleteTeam(ctx context.Context, id domain.TeamID) error {
	var n int
	if err := m.sql.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM sites WHERE team_id = ?) + (SELECT COUNT(*) FROM nodes WHERE owner_team_id = ? OR team_id = ?)`, id, id, id).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return domain.ErrConflict
	}
	res, err := m.sql.ExecContext(ctx, `DELETE FROM teams WHERE id = ?`, id)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return domain.ErrNotFound
	}
	return nil
}

func (m *DB) ListSites(ctx context.Context) ([]domain.Site, error) {
	rows, err := m.sql.QueryContext(ctx, `SELECT id, owner_id, team_id, visibility, current_version, name, data FROM sites ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Site
	for rows.Next() {
		var s domain.Site
		var team, cur sql.NullString
		if err := rows.Scan(&s.ID, &s.Owner, &team, &s.Visibility, &cur, &s.Name, &s.Data); err != nil {
			return nil, err
		}
		if team.Valid {
			s.Team = domain.TeamID(team.String)
		}
		if cur.Valid {
			s.Current = domain.VersionID(cur.String)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// LiveSites returns the sites among ids that have a current version, by
// name, then id.
func (m *DB) LiveSites(ctx context.Context, ids []domain.SiteID) ([]domain.Site, error) {
	list, err := json.Marshal(append([]domain.SiteID{}, ids...))
	if err != nil {
		return nil, err
	}
	rows, err := m.sql.QueryContext(ctx, `SELECT id, name, owner_id, visibility, COALESCE(team_id, ''), COALESCE(current_version, ''), data FROM sites
WHERE current_version IS NOT NULL AND id IN (SELECT value FROM json_each(?)) ORDER BY name, id`, string(list))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.Site{}
	for rows.Next() {
		var site domain.Site
		if err := rows.Scan(&site.ID, &site.Name, &site.Owner, &site.Visibility, &site.Team, &site.Current, &site.Data); err != nil {
			return nil, err
		}
		out = append(out, site)
	}
	return out, rows.Err()
}

// RenameSite sets a site's name. The caller checks that the actor may write
// the site.
func (m *DB) RenameSite(ctx context.Context, id domain.SiteID, name string) error {
	res, err := m.sql.ExecContext(ctx, `UPDATE sites SET name = ? WHERE id = ?`, name, id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		return err
	}
	return domain.ErrNotFound
}

func (m *DB) DeleteSite(ctx context.Context, id domain.SiteID) error {
	res, err := m.sql.ExecContext(ctx, `DELETE FROM sites WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return domain.ErrNotFound
	}
	return nil
}

func (m *DB) Ping(ctx context.Context) error {
	if err := m.sql.PingContext(ctx); err != nil {
		return fmt.Errorf("sqlite: %w", err)
	}
	return nil
}
