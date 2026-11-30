package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/noomz/artifact-host/internal/blob"
	"github.com/noomz/artifact-host/internal/domain"
	"github.com/noomz/artifact-host/internal/meta"
	"github.com/noomz/artifact-host/internal/sites"
)

// Seed sizes for the search benchmark (PLAN P5 perf box).
const (
	seedProjects  = 100
	seedFolders   = 19 // per project, nested in chains of up to 5
	seedArtifacts = 80 // per project
	seedFiles     = 50000
)

// seedTree writes 10,000 nodes and 50,000 files straight into the DB at path,
// which meta.Open has already migrated. ada owns 80 projects, team t1 (ada and
// bob) owns 10, and bob owns 10, one in five of his artifacts shared with t1.
// One artifact in ten carries node tag hot, one file in ten file tag fig.
func seedTree(tb testing.TB, path string) {
	tb.Helper()
	db, err := sql.Open("sqlite", path+"?_pragma=foreign_keys(1)")
	if err != nil {
		tb.Fatal(err)
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		tb.Fatal(err)
	}
	defer tx.Rollback()
	exec := func(q string, args ...any) {
		if _, err := tx.Exec(q, args...); err != nil {
			tb.Fatalf("%s: %v", q, err)
		}
	}
	exec(`INSERT INTO teams (id, name) VALUES ('t1', 'T1')`)
	exec(`INSERT INTO team_members (team_id, user_id) VALUES ('t1', 'ada'), ('t1', 'bob')`)
	visibilities := []string{"public", "owner", "team"}
	files := 0
	for p := 0; p < seedProjects; p++ {
		project := fmt.Sprintf("p%03d", p)
		owner, ownerUser, ownerTeam := "ada", any("ada"), any(nil)
		switch {
		case p >= 90:
			owner, ownerUser = "bob", "bob"
		case p >= 80:
			ownerUser, ownerTeam = nil, "t1"
		}
		exec(`INSERT INTO nodes (id, kind, project_id, name, owner_user_id, owner_team_id, visibility) VALUES (?, 'project', ?, ?, ?, ?, 'inherit')`,
			project, project, "proj-"+project, ownerUser, ownerTeam)
		folders := []string{}
		for f := 0; f < seedFolders; f++ {
			id := fmt.Sprintf("%s-f%02d", project, f)
			parent := project
			if f%5 != 0 {
				parent = folders[f-1]
			}
			exec(`INSERT INTO nodes (id, kind, parent_id, project_id, name, visibility) VALUES (?, 'folder', ?, ?, ?, 'inherit')`,
				id, parent, project, "folder-"+id)
			folders = append(folders, id)
		}
		for a := 0; a < seedArtifacts; a++ {
			n := p*seedArtifacts + a
			id := fmt.Sprintf("%s-a%02d", project, a)
			parent := project
			if a%4 != 0 {
				parent = folders[a%seedFolders]
			}
			vis, team := visibilities[n%3], any(nil)
			if vis == "team" {
				team = "t1"
			}
			if owner == "bob" && a%5 != 0 {
				vis, team = "owner", nil
			}
			ver := id + "-v1"
			exec(`INSERT INTO sites (id, owner_id, team_id, visibility, current_version, name) VALUES (?, ?, ?, ?, ?, ?)`,
				id, owner, team, vis, ver, fmt.Sprintf("artifact-%d", n))
			exec(`INSERT INTO nodes (id, kind, parent_id, project_id) VALUES (?, 'artifact', ?, ?)`, id, parent, project)
			exec(`INSERT INTO versions (id, site_id, seq, state, bytes) VALUES (?, ?, 1, 'committed', 1000)`, ver, id)
			exec(`INSERT INTO version_seq (site_id, last) VALUES (?, 1)`, id)
			if n%10 == 0 {
				exec(`INSERT INTO node_tags (node_id, tag) VALUES (?, 'hot')`, id)
			}
			count := seedFiles / (seedProjects * seedArtifacts)
			if n < seedFiles%(seedProjects*seedArtifacts) {
				count++
			}
			for i := 0; i < count; i++ {
				file := fmt.Sprintf("pages/page-%d.html", i)
				exec(`INSERT INTO version_files (version_id, path, size, content_type) VALUES (?, ?, 100, 'text/html')`, ver, file)
				if files%10 == 0 {
					exec(`INSERT INTO file_tags (site_id, path, tag) VALUES (?, ?, 'fig')`, id, file)
				}
				files++
			}
		}
	}
	if files != seedFiles {
		tb.Fatalf("seeded %d files", files)
	}
	if err := tx.Commit(); err != nil {
		tb.Fatal(err)
	}
}

// seededServer is a handler over a freshly seeded DB with users ada and bob.
func seededServer(tb testing.TB) http.Handler {
	tb.Helper()
	path := filepath.Join(tb.TempDir(), "seed.db")
	db, err := meta.Open(path)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = db.Close() })
	for _, u := range []domain.UserID{"ada", "bob"} {
		if err := db.CreateUser(context.Background(), u, string(u), TokenHash(string(u)+"-token")); err != nil {
			tb.Fatal(err)
		}
	}
	seedTree(tb, path)
	s := New(sites.New(db, testDataDB(tb), blob.NewMemory()), "admintok", "http://bench")
	liftSearchGate(s)
	return s.Handler()
}

// timeGets sends b.N GETs of path with headers, checks each with ok, and
// reports the median and 95th percentile request times in milliseconds.
func timeGets(b *testing.B, h http.Handler, path string, headers map[string]string, ok func(*httptest.ResponseRecorder) error) {
	times := make([]time.Duration, 0, b.N)
	for i := 0; i < b.N; i++ {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		start := time.Now()
		h.ServeHTTP(w, r)
		times = append(times, time.Since(start))
		if err := ok(w); err != nil {
			b.Fatalf("GET %s: %v", path, err)
		}
	}
	sort.Slice(times, func(i, j int) bool { return times[i] < times[j] })
	ms := func(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
	b.ReportMetric(ms(times[len(times)/2]), "p50-ms")
	b.ReportMetric(ms(times[len(times)*95/100]), "p95-ms")
	b.ReportMetric(0, "ns/op")
}

// BenchmarkSearchSeed times reads over the seed as ada, who can find nearly
// all of it. GET /v1/sites is the trunk baseline the search budget is set
// against.
func BenchmarkSearchSeed(b *testing.B) {
	h := seededServer(b)
	ada := map[string]string{"Authorization": "Bearer ada-token"}
	b.Run("sites", func(b *testing.B) {
		timeGets(b, h, "/v1/sites", ada, func(w *httptest.ResponseRecorder) error {
			var got []siteResult
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				return fmt.Errorf("%d %s: %w", w.Code, w.Body, err)
			}
			if len(got) < 7000 {
				return fmt.Errorf("%d sites", len(got))
			}
			return nil
		})
	})
	// One page of search, each a filter the budget must hold for. "deep"
	// starts 100 pages in, so the walk and sort cannot stop early.
	deep := "/v1/search"
	for range 100 {
		r := httptest.NewRequest(http.MethodGet, deep, nil)
		r.Header.Set("Authorization", ada["Authorization"])
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		var page searchPage
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || page.NextCursor == "" {
			b.Fatalf("paging to deep: %d %v", w.Code, err)
		}
		deep = "/v1/search?cursor=" + page.NextCursor
	}
	bob := map[string]string{"Authorization": "Bearer bob-token"}
	for _, c := range []struct {
		name, path string
		as         map[string]string
		min        int
	}{
		{"search-first", "/v1/search", ada, 200},
		{"search-deep", deep, ada, 200},
		{"search-file-q", "/v1/search?q=PAGE-3", ada, 200},
		{"search-tag", "/v1/search?tag=fig", ada, 200},
		{"search-kind-file", "/v1/search?kind=file", ada, 200},
		{"search-in", "/v1/search?in=p001-f00", ada, 1},
		{"search-bob", "/v1/search", bob, 200},
		{"search-no-match", "/v1/search?q=zzz", ada, 0},
		{"search-no-match-file", "/v1/search?kind=file&q=zzz", ada, 0},
		{"search-kind-project", "/v1/search?kind=project", ada, 90},
		{"search-tag-sparse", "/v1/search?tag=hot&kind=artifact", ada, 200},
	} {
		b.Run(c.name, func(b *testing.B) {
			timeGets(b, h, c.path, c.as, func(w *httptest.ResponseRecorder) error {
				var page searchPage
				if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
					return fmt.Errorf("%d %s: %w", w.Code, w.Body, err)
				}
				if len(page.Items) < c.min {
					return fmt.Errorf("%d items", len(page.Items))
				}
				return nil
			})
		})
	}
}
