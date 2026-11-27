package meta

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/noomz/artifact-host/internal/domain"
)

// A transaction holds SQLite's write lock from BEGIN, before it writes, so a
// check it reads cannot go stale before its write (V6).
func TestTransactionsBeginImmediate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	other, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(0)")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	tx, err := db.sql.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Exec(`INSERT INTO teams (id, name) VALUES ('t', 'T')`); err == nil {
		t.Fatal("another connection wrote while a transaction that had only begun was open")
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if _, err := other.Exec(`INSERT INTO teams (id, name) VALUES ('t', 'T')`); err != nil {
		t.Fatalf("write after rollback: %v", err)
	}
}

// v6Tree is a Default project holding folder "closed" (owner) with public
// artifact "inside", and folder "open" (inherit). Only "closed" keeps
// "inside" from being effectively public.
type v6Tree struct {
	db                    *DB
	project, closed, open domain.NodeID
}

func newV6Tree(t *testing.T) v6Tree {
	t.Helper()
	db, _ := openGrants(t)
	ctx := context.Background()
	n, err := db.Node(ctx, domain.NodeID(siteA))
	if err != nil {
		t.Fatal(err)
	}
	tr := v6Tree{db: db, project: n.Project}
	tr.closed = tr.folder(t, "closed", domain.VisOwner)
	tr.open = tr.folder(t, "open", domain.VisInherit)
	return tr
}

func (tr v6Tree) folder(t *testing.T, name string, vis domain.Visibility) domain.NodeID {
	t.Helper()
	ctx := context.Background()
	f, err := tr.db.CreateFolder(ctx, tr.project, name)
	if err != nil {
		t.Fatal(err)
	}
	if err := tr.db.SetVisibility(ctx, f.ID, vis, "", now); err != nil {
		t.Fatal(err)
	}
	return f.ID
}

// artifact adds a public artifact under parent.
func (tr v6Tree) artifact(t *testing.T, id domain.SiteID, parent domain.NodeID) {
	t.Helper()
	if err := tr.db.InsertArtifact(context.Background(), domain.Site{ID: id, Owner: "u", Visibility: domain.VisPublic}, parent, ""); err != nil {
		t.Fatal(err)
	}
}

// exposed reports whether site has an active grant and is effectively public,
// the state V6 forbids.
func (tr v6Tree) exposed(t *testing.T, site domain.SiteID) bool {
	t.Helper()
	ctx := context.Background()
	active, err := tr.db.HasActiveGrant(ctx, site, now)
	if err != nil {
		t.Fatal(err)
	}
	c, err := tr.db.Chain(ctx, domain.NodeID(site))
	if err != nil {
		t.Fatal(err)
	}
	return active && domain.EffectivePublic(c)
}

func (tr v6Tree) parent(t *testing.T, id domain.NodeID) domain.NodeID {
	t.Helper()
	n, err := tr.db.Node(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return n.Parent
}

// V6: with a link on a public artifact inside an owner-only folder, each
// change that would make the artifact effectively public is refused and
// changes nothing; a grant on an effectively public artifact is refused.
func TestGrantedArtifactNeverBecomesEffectivelyPublic(t *testing.T) {
	tr := newV6Tree(t)
	ctx := context.Background()
	const inside = domain.SiteID("inside")
	tr.artifact(t, inside, tr.closed)
	addLink(t, tr.db, inside, "l", 1, future)

	nested := tr.folder(t, "nested", domain.VisInherit)
	if err := tr.db.MoveNode(ctx, nested, tr.closed, now); err != nil {
		t.Fatal(err)
	}
	const deep = domain.SiteID("deep")
	tr.artifact(t, deep, nested)
	addLink(t, tr.db, deep, "d", 2, future)

	ver := domain.VersionID("v1")
	if err := tr.db.BeginVersion(ctx, inside, ver, nil, future, now); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		change func() error
	}{
		{"folder to public", func() error { return tr.db.SetVisibility(ctx, tr.closed, domain.VisPublic, "", now) }},
		{"folder to inherit", func() error { return tr.db.SetVisibility(ctx, tr.closed, domain.VisInherit, "", now) }},
		{"artifact out to an open folder", func() error { return tr.db.MoveNode(ctx, domain.NodeID(inside), tr.open, now) }},
		{"folder holding a granted artifact out to the project", func() error { return tr.db.MoveNode(ctx, nested, tr.project, now) }},
		{"publish into the project", func() error {
			return tr.db.CommitVersion(ctx, inside, ver, Commit{Visibility: domain.VisPublic, Parent: tr.project}, now)
		}},
	} {
		if err := tc.change(); !errors.Is(err, ErrGrantExposed) || !errors.Is(err, domain.ErrInvalid) {
			t.Errorf("%s: %v, want ErrGrantExposed", tc.name, err)
		}
	}
	if tr.exposed(t, inside) || tr.exposed(t, deep) {
		t.Fatal("a refused change left a granted artifact effectively public")
	}
	if p := tr.parent(t, domain.NodeID(inside)); p != tr.closed {
		t.Fatalf("refused publish moved the artifact to %s", p)
	}
	if s, err := tr.db.Site(ctx, inside); err != nil || s.Current != "" {
		t.Fatalf("refused publish went live: %+v %v", s, err)
	}

	// A republish that keeps the artifact restricted goes through.
	if err := tr.db.CommitVersion(ctx, inside, ver, Commit{Visibility: domain.VisPublic}, now); err != nil {
		t.Fatalf("republish in place: %v", err)
	}

	// Once the grants are gone the folder may open, and then no new grant
	// may land on what it holds.
	if err := tr.db.RevokeSiteLink(ctx, inside, "l"); err != nil {
		t.Fatal(err)
	}
	if err := tr.db.RevokeSiteLink(ctx, deep, "d"); err != nil {
		t.Fatal(err)
	}
	if err := tr.db.SetVisibility(ctx, tr.closed, domain.VisPublic, "", now); err != nil {
		t.Fatalf("open folder with no grants below: %v", err)
	}
	l := domain.SiteLink{ID: "again", Site: inside, CreatedAt: now, ExpiresAt: future}
	if err := tr.db.CreateSiteLink(ctx, l, hash(3)); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("link on effectively public artifact: %v", err)
	}
	if err := tr.db.SetSitePassword(ctx, domain.SitePassword{ID: "p", Site: deep, Hash: argon}); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("password on effectively public artifact: %v", err)
	}
}

// V6 races: a grant and a change that would expose it run at once, many
// times over. Exactly one wins each round, and no round ends with a granted
// artifact effectively public.
func TestGrantRacesExposingChange(t *testing.T) {
	tr := newV6Tree(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	changes := map[string]func(round int, site domain.SiteID, folder domain.NodeID) func() error{
		"folder visibility": func(_ int, _ domain.SiteID, folder domain.NodeID) func() error {
			return func() error { return tr.db.SetVisibility(ctx, folder, domain.VisPublic, "", now) }
		},
		"move": func(_ int, site domain.SiteID, _ domain.NodeID) func() error {
			return func() error { return tr.db.MoveNode(ctx, domain.NodeID(site), tr.open, now) }
		},
		"publish": func(round int, site domain.SiteID, _ domain.NodeID) func() error {
			ver := domain.VersionID(fmt.Sprintf("v-%s", site))
			if err := tr.db.BeginVersion(ctx, site, ver, nil, future, now); err != nil {
				t.Fatal(err)
			}
			return func() error {
				return tr.db.CommitVersion(ctx, site, ver, Commit{Visibility: domain.VisPublic, Parent: tr.project}, now)
			}
		},
	}
	kind := 0
	for name, change := range changes {
		kind++
		for round := 0; round < 40; round++ {
			token := hash(byte(kind*40 + round))
			folder := tr.folder(t, fmt.Sprintf("%s-%d", name, round), domain.VisOwner)
			site := domain.SiteID(fmt.Sprintf("%s-%d", name, round))
			tr.artifact(t, site, folder)
			expose := change(round, site, folder)
			grant := func() error {
				l := domain.SiteLink{ID: domain.LinkID(site), Site: site, CreatedAt: now, ExpiresAt: future}
				return tr.db.CreateSiteLink(ctx, l, token)
			}
			// Both wait on start, and the launch order flips each round, so
			// each side gets to run first.
			var wg sync.WaitGroup
			start := make(chan struct{})
			errs := make([]error, 2)
			fns := []func() error{grant, expose}
			for k := range fns {
				i := (k + round) % 2
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					errs[i] = fns[i]()
				}()
			}
			close(start)
			wg.Wait()
			if ctx.Err() != nil {
				t.Fatalf("%s round %d: deadline: %v", name, round, errs)
			}
			won := 0
			for _, err := range errs {
				switch {
				case err == nil:
					won++
				case !errors.Is(err, domain.ErrInvalid):
					t.Fatalf("%s round %d: %v", name, round, err)
				}
			}
			if won != 1 {
				t.Fatalf("%s round %d: %d winners (%v)", name, round, won, errs)
			}
			if tr.exposed(t, site) {
				t.Fatalf("%s round %d: granted artifact effectively public", name, round)
			}
		}
	}
}
