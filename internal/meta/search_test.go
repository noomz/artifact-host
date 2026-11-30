package meta

import (
	"cmp"
	"context"
	"fmt"
	"math/rand/v2"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/noomz/artifact-host/internal/domain"
)

// TestSearchMatchesDiscoverable checks the search SQL against the resolver
// on random trees: every node and file it returns, and none it leaves out,
// is what domain.Discoverable over meta.Chain admits, for owners, team
// members, sharing-team members, outsiders, and admin, under random filters
// and page sizes.
func TestSearchMatchesDiscoverable(t *testing.T) {
	for seed := uint64(1); seed <= 60; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			r := rand.New(rand.NewPCG(seed, 7))
			m, err := Open(filepath.Join(t.TempDir(), "search.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer m.Close()
			principals := seedRandomTree(t, m, r)
			ctx := context.Background()
			for _, p := range principals {
				all := searchOracle(t, m, p)
				var inside []domain.NodeID
				for _, it := range all {
					if it.Kind != domain.ItemFile {
						inside = append(inside, it.ID)
					}
				}
				for range 8 {
					q := randomQuery(r, p, inside)
					want := filterOracle(t, m, all, q)
					got := []SearchItem{}
					q.Limit = 1 + r.IntN(9)
					for {
						page, next, err := m.Search(ctx, q)
						if err != nil {
							t.Fatal(err)
						}
						if len(page) > q.Limit || (next != nil && len(page) != q.Limit) {
							t.Fatalf("page of %d with limit %d, next %v", len(page), q.Limit, next)
						}
						got = append(got, page...)
						if next == nil {
							break
						}
						q.After = next
					}
					if !reflect.DeepEqual(got, want) {
						t.Fatalf("principal %+v query %+v\ngot  %s\nwant %s", p, q, dumpItems(got), dumpItems(want))
					}
				}
			}
		})
	}
}

var (
	searchNames = []string{"Alpha", "alpha beta", "Ünïcode", "REPORT", "report_2%", "ſecret \xe2\x84\xaaey", "Ωmega", "x", ""}
	searchFiles = []string{"index.html", "docs/Report.html", "img/a_b.png", "Ω/b.txt", "ſ/K.txt"}
	searchTags  = []domain.Tag{"red", "blue", "green"}
)

// seedRandomTree writes a random tree straight into m and returns the
// principals to search as: each user with its teams, an outsider, and admin.
func seedRandomTree(t *testing.T, m *DB, r *rand.Rand) []domain.Principal {
	t.Helper()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := m.sql.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	pick := func(xs ...string) string { return xs[r.IntN(len(xs))] }
	maybe := func(p float64) bool { return r.Float64() < p }
	users := []domain.UserID{"u0", "u1", "u2", "u3"}
	teams := []domain.TeamID{"t0", "t1", "t2"}
	member := map[domain.UserID][]domain.TeamID{}
	for _, u := range users {
		exec(`INSERT INTO users (id, name, token_hash) VALUES (?, ?, ?)`, u, u, []byte(u))
	}
	for _, tm := range teams {
		exec(`INSERT INTO teams (id, name) VALUES (?, ?)`, tm, tm)
		for _, u := range users {
			if maybe(0.4) {
				exec(`INSERT INTO team_members (team_id, user_id) VALUES (?, ?)`, tm, u)
				member[u] = append(member[u], tm)
			}
		}
	}
	team := func(vis string) any {
		if (vis == "team" && maybe(0.85)) || maybe(0.1) {
			return string(teams[r.IntN(len(teams))])
		}
		return nil
	}
	nodeVis := func() any {
		if maybe(0.08) {
			return nil
		}
		return pick("inherit", "inherit", "public", "owner", "team")
	}
	id := 0
	next := func(prefix string) string { id++; return fmt.Sprintf("%s%02d", prefix, id) }
	var containers, all []string
	depth := map[string]int{}
	for range 3 + r.IntN(3) {
		p := next("p")
		user, owner := any(string(users[r.IntN(len(users))])), any(nil)
		if maybe(0.4) {
			user, owner = nil, string(teams[r.IntN(len(teams))])
		}
		vis := nodeVis()
		vs, _ := vis.(string)
		exec(`INSERT INTO nodes (id, kind, project_id, name, owner_user_id, owner_team_id, visibility, team_id) VALUES (?, 'project', ?, ?, ?, ?, ?, ?)`,
			p, p, pick(searchNames[:8]...), user, owner, vis, team(vs))
		mine := []string{p}
		for range 4 + r.IntN(12) {
			parent := mine[r.IntN(len(mine))]
			if maybe(0.4) && depth[parent] < domain.MaxFolderDepth {
				f := next("f")
				vis := nodeVis()
				vs, _ := vis.(string)
				exec(`INSERT INTO nodes (id, kind, parent_id, project_id, name, visibility, team_id) VALUES (?, 'folder', ?, ?, ?, ?, ?)`,
					f, parent, p, pick(searchNames[:8]...), vis, team(vs))
				depth[f] = depth[parent] + 1
				mine = append(mine, f)
				all = append(all, f)
				continue
			}
			a := next("a")
			vis := pick("public", "owner", "team")
			exec(`INSERT INTO sites (id, owner_id, team_id, visibility, name) VALUES (?, 'u0', ?, ?, ?)`, a, team(vis), vis, pick(searchNames...))
			exec(`INSERT INTO nodes (id, kind, parent_id, project_id) VALUES (?, 'artifact', ?, ?)`, a, parent, p)
			all = append(all, a)
			for seq := 1; seq <= 1+r.IntN(2); seq++ {
				v := fmt.Sprintf("%s-v%d", a, seq)
				var bytes any = 10
				if maybe(0.2) {
					bytes = nil
				}
				exec(`INSERT INTO versions (id, site_id, seq, state, bytes) VALUES (?, ?, ?, ?, ?)`, v, a, seq, pick("committed", "committed", "committed", "uploading", "abandoned"), bytes)
				for _, f := range searchFiles {
					if maybe(0.5) {
						exec(`INSERT INTO version_files (version_id, path, size, content_type) VALUES (?, ?, 1, 'text/plain')`, v, f)
					}
				}
				if maybe(0.85) {
					exec(`UPDATE sites SET current_version = ? WHERE id = ?`, v, a)
				}
			}
			for _, f := range searchFiles {
				for _, tag := range searchTags {
					if maybe(0.2) {
						exec(`INSERT INTO file_tags (site_id, path, tag) VALUES (?, ?, ?)`, a, f, tag)
					}
				}
			}
			if maybe(0.2) {
				exec(`INSERT INTO site_links (id, site_id, token_hash, created_at, expires_at) VALUES (?, ?, randomblob(32), 0, 4102444800)`, a+"-link", a)
			}
		}
		containers = append(containers, mine...)
		all = append(all, p)
	}
	for _, n := range all {
		for _, tag := range searchTags {
			if maybe(0.25) {
				exec(`INSERT INTO node_tags (node_id, tag) VALUES (?, ?)`, n, tag)
			}
		}
	}
	if maybe(0.5) {
		exec(subtreeIDs+`UPDATE nodes SET state = 'deleting' WHERE id IN (SELECT id FROM down)`, containers[r.IntN(len(containers))])
	}
	ps := []domain.Principal{{User: "nobody"}, {Admin: true}}
	for _, u := range users {
		ps = append(ps, domain.Principal{User: u, Teams: member[u]})
	}
	return ps
}

// searchOracle is every item p may find, built from meta.Chain and
// domain.Discoverable, in search order, with no filter applied.
func searchOracle(t *testing.T, m *DB, p domain.Principal) []SearchItem {
	t.Helper()
	ctx := context.Background()
	rows, err := m.sql.Query(`SELECT id FROM nodes`)
	if err != nil {
		t.Fatal(err)
	}
	var ids []domain.NodeID
	for rows.Next() {
		var id domain.NodeID
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	type keyed struct {
		key  Cursor
		item SearchItem
	}
	var out []keyed
	for _, id := range ids {
		chain, err := m.Chain(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		live := !slices.ContainsFunc(chain, func(n domain.Node) bool { return n.State != domain.StateLive })
		if !live || !domain.Discoverable(p, chain) {
			continue
		}
		n := chain[0]
		var segs []string
		for i := len(chain) - 1; i >= 0; i-- {
			if !domain.Discoverable(p, chain[i:]) {
				continue
			}
			seg := chain[i].Name
			if chain[i].Kind == domain.KindArtifact && seg == "" {
				seg = string(chain[i].ID)
			}
			segs = append(segs, seg)
		}
		nodePath := strings.Join(segs, "/")
		rank := map[domain.NodeKind]int{domain.KindProject: 0, domain.KindFolder: 1, domain.KindArtifact: 2}[n.Kind]
		var current, state string
		var bytes *int64
		if n.Kind == domain.KindArtifact {
			err := m.sql.QueryRow(`SELECT coalesce(s.current_version, ''), coalesce(v.state, ''), v.bytes FROM sites s LEFT JOIN versions v ON v.id = s.current_version WHERE s.id = ?`, n.ID).Scan(&current, &state, &bytes)
			if err != nil {
				t.Fatal(err)
			}
			if current == "" {
				continue
			}
		}
		out = append(out, keyed{Cursor{nodePath, rank, n.ID, ""}, SearchItem{
			Kind: domain.ItemKind(n.Kind), ID: n.ID, Name: n.Name, Path: nodePath, Tags: oracleTags(t, m, `SELECT tag FROM node_tags WHERE node_id = ?`, n.ID),
		}})
		if n.Kind != domain.KindArtifact || state != "committed" || bytes == nil {
			continue
		}
		files, err := m.sql.Query(`SELECT path FROM version_files WHERE version_id = ?`, current)
		if err != nil {
			t.Fatal(err)
		}
		var paths []string
		for files.Next() {
			var f string
			if err := files.Scan(&f); err != nil {
				t.Fatal(err)
			}
			paths = append(paths, f)
		}
		files.Close()
		for _, f := range paths {
			out = append(out, keyed{Cursor{nodePath, 3, n.ID, f}, SearchItem{
				Kind: domain.ItemFile, ID: n.ID, Name: path.Base(f), Path: nodePath + "/" + f, FilePath: f,
				Tags: oracleTags(t, m, `SELECT tag FROM file_tags WHERE site_id = ? AND path = ?`, n.ID, f),
			}})
		}
	}
	slices.SortFunc(out, func(a, b keyed) int {
		return cmp.Or(strings.Compare(a.key.Path, b.key.Path), cmp.Compare(a.key.Rank, b.key.Rank),
			strings.Compare(string(a.key.ID), string(b.key.ID)), strings.Compare(a.key.File, b.key.File))
	})
	items := make([]SearchItem, len(out))
	for i, k := range out {
		items[i] = k.item
	}
	return items
}

func oracleTags(t *testing.T, m *DB, q string, args ...any) []domain.Tag {
	t.Helper()
	rows, err := m.sql.Query(q+` ORDER BY tag`, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	tags := []domain.Tag{}
	for rows.Next() {
		var tag domain.Tag
		if err := rows.Scan(&tag); err != nil {
			t.Fatal(err)
		}
		tags = append(tags, tag)
	}
	return tags
}

func randomQuery(r *rand.Rand, p domain.Principal, inside []domain.NodeID) SearchQuery {
	q := SearchQuery{Actor: p}
	q.Q = []string{"", "", "a", "RE", "ü", "x", "HTML", "ω", "/", "SE", "k", "_", "%", "t_2", "\\"}[r.IntN(15)]
	for range r.IntN(3) {
		q.Tags = append(q.Tags, searchTags[r.IntN(len(searchTags))])
	}
	q.Kind = []domain.ItemKind{"", "", domain.ItemProject, domain.ItemFolder, domain.ItemArtifact, domain.ItemFile}[r.IntN(6)]
	if len(inside) > 0 && r.IntN(3) == 0 {
		q.In = inside[r.IntN(len(inside))]
	}
	return q
}

// filterOracle applies q's filters to all. Name and path matching is an
// independent case-insensitive substring test, not domain.Fold.
func filterOracle(t *testing.T, m *DB, all []SearchItem, q SearchQuery) []SearchItem {
	t.Helper()
	out := []SearchItem{}
	for _, it := range all {
		text := it.Name
		if it.Kind == domain.ItemFile {
			text = it.FilePath
		}
		if (q.Kind != "" && it.Kind != q.Kind) || !windowFold(text, q.Q) || !hasAll(it.Tags, q.Tags) {
			continue
		}
		if q.In != "" {
			chain, err := m.Chain(context.Background(), it.ID)
			if err != nil {
				t.Fatal(err)
			}
			above := slices.ContainsFunc(chain[1:], func(n domain.Node) bool { return n.ID == q.In })
			if !above && !(it.Kind == domain.ItemFile && it.ID == q.In) {
				continue
			}
		}
		out = append(out, it)
	}
	return out
}

func windowFold(s, sub string) bool {
	a, b := []rune(s), []rune(sub)
	for i := 0; i+len(b) <= len(a); i++ {
		if strings.EqualFold(string(a[i:i+len(b)]), sub) {
			return true
		}
	}
	return false
}

func hasAll(have, want []domain.Tag) bool {
	for _, w := range want {
		if !slices.Contains(have, w) {
			return false
		}
	}
	return true
}

func dumpItems(items []SearchItem) string {
	var b strings.Builder
	for _, it := range items {
		fmt.Fprintf(&b, "\n  %s %s %q %q %v", it.Kind, it.ID, it.Path, it.FilePath, it.Tags)
	}
	return b.String()
}
