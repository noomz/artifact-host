package meta

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/noomz/artifact-host/internal/domain"
)

type quotaFixture struct {
	db    *DB
	ctx   context.Context
	now   time.Time
	team  domain.ProjectOwner
	alice domain.ProjectOwner
}

// quotaDB has user alice, team T with two projects holding artifacts t1 and
// t2, and alice's own artifact a1.
func quotaDB(t *testing.T) quotaFixture {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "q.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ctx := context.Background()
	f := quotaFixture{db: db, ctx: ctx, now: time.Now(), team: domain.TeamOwner("T"), alice: domain.UserOwner("alice")}
	must(t, db.CreateUser(ctx, "alice", "Alice", []byte("alice-token")))
	must(t, db.CreateTeam(ctx, "T", "Team"))
	must(t, db.AddMember(ctx, "T", "alice"))
	for site, owner := range map[domain.SiteID]domain.ProjectOwner{"t1": f.team, "t2": f.team, "a1": f.alice} {
		p, err := db.CreateProject(ctx, owner, "p-"+string(site), domain.VisInherit, "")
		must(t, err)
		must(t, db.InsertArtifact(ctx, domain.Site{ID: site, Owner: "alice", Visibility: domain.VisPublic}, p.ID, ""))
	}
	return f
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (f quotaFixture) admit(site domain.SiteID, ver domain.VersionID, size int64, limit *int64) error {
	files := []domain.VersionFile{{Path: "index.html", Size: size, ContentType: "text/html"}}
	owner, err := f.db.SiteOwner(f.ctx, site)
	if err != nil {
		return err
	}
	return f.db.AdmitVersion(f.ctx, site, ver, Content{Files: files}, f.now.Add(time.Minute), f.now, Admission{Owner: owner, DefaultLimit: limit})
}

func (f quotaFixture) quota(t *testing.T, o domain.ProjectOwner, def *int64) domain.Quota {
	t.Helper()
	qs, err := f.db.Quotas(f.ctx, []domain.ProjectOwner{o}, def)
	must(t, err)
	return qs[0]
}

func ptr(n int64) *int64 { return &n }

func TestAdmitCountsEveryProjectOfTheOwner(t *testing.T) {
	f := quotaDB(t)
	must(t, f.admit("t1", "v1", 6, ptr(10)))
	must(t, f.admit("t2", "v2", 4, ptr(10)))
	err := f.admit("t1", "v3", 1, ptr(10))
	var qe *domain.QuotaError
	if !errors.As(err, &qe) || qe.Usage != 10 || qe.Limit != 10 {
		t.Fatalf("over limit: %v, want QuotaError usage 10 limit 10", err)
	}
	if _, err := f.db.Version(f.ctx, "v3"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("refused version row: %v, want none", err)
	}
	// alice's own project is a separate owner.
	must(t, f.admit("a1", "v4", 10, ptr(10)))
	if q := f.quota(t, f.team, ptr(10)); *q.Usage != 10 || *q.Limit != 10 || !q.Enforced || q.Name != "Team" {
		t.Fatalf("team quota %+v", q)
	}
}

func TestUsageCountsVersionsUntilTheirRowsGo(t *testing.T) {
	f := quotaDB(t)
	must(t, f.admit("t1", "up", 1, nil))
	must(t, f.admit("t1", "old", 2, nil))
	must(t, f.db.CommitVersion(f.ctx, "t1", "old", Commit{Visibility: domain.VisPublic}, f.now))
	must(t, f.admit("t1", "cur", 4, nil))
	must(t, f.db.CommitVersion(f.ctx, "t1", "cur", Commit{Visibility: domain.VisPublic}, f.now))
	must(t, f.admit("t1", "gone", 8, nil))
	if _, err := f.db.AbandonVersion(f.ctx, "gone", f.now); err != nil {
		t.Fatal(err)
	}
	if ids, err := f.db.MarkPruning(f.ctx, "t1", 1, f.now); err != nil || len(ids) != 1 {
		t.Fatalf("mark pruning %v %v", ids, err)
	}
	// uploading 1 + pruning 2 + committed 4 + abandoned 8
	if q := f.quota(t, f.team, nil); q.Usage == nil || *q.Usage != 15 || q.Limit != nil || q.Enforced {
		t.Fatalf("quota %+v, want usage 15, no limit, not enforced", q)
	}
	must(t, f.db.DeleteVersion(f.ctx, "old", domain.VersionPruning))
	must(t, f.db.DeleteVersion(f.ctx, "gone", domain.VersionAbandoned))
	if q := f.quota(t, f.team, nil); *q.Usage != 5 {
		t.Fatalf("usage after delete %d, want 5", *q.Usage)
	}
}

func TestPendingInventoryHoldsOffEveryQuota(t *testing.T) {
	f := quotaDB(t)
	must(t, f.admit("a1", "legacy", 0, nil))
	if _, err := f.db.sql.Exec(`UPDATE versions SET bytes = NULL WHERE id = 'legacy'; DELETE FROM version_files WHERE version_id = 'legacy'`); err != nil {
		t.Fatal(err)
	}
	if q := f.quota(t, f.alice, ptr(1)); q.Usage != nil || q.Enforced {
		t.Fatalf("alice with a pending version: %+v, want usage unknown, not enforced", q)
	}
	// The team has no pending version, but the gate is global (V15).
	if q := f.quota(t, f.team, ptr(1)); q.Usage == nil || q.Enforced {
		t.Fatalf("team while another owner is pending: %+v, want usage known, not enforced", q)
	}
	must(t, f.admit("t1", "big", 5, ptr(1)))
	must(t, f.admit("a1", "big2", 5, ptr(1)))
	must(t, f.db.RecordInventory(f.ctx, "legacy", []domain.VersionFile{{Path: "index.html", Size: 3, ContentType: "text/html"}}))
	var qe *domain.QuotaError
	if err := f.admit("t2", "next", 1, ptr(5)); !errors.As(err, &qe) {
		t.Fatalf("after backfill: %v, want QuotaError", err)
	}
	if q := f.quota(t, f.alice, nil); *q.Usage != 8 {
		t.Fatalf("alice usage %d, want 8", *q.Usage)
	}
}

func TestSetQuotaOverridesTheDefault(t *testing.T) {
	f := quotaDB(t)
	must(t, f.db.SetQuota(f.ctx, f.team, ptr(3)))
	if q := f.quota(t, f.team, ptr(100)); *q.Limit != 3 {
		t.Fatalf("limit %d, want the team's 3", *q.Limit)
	}
	var qe *domain.QuotaError
	if err := f.admit("t1", "v", 4, ptr(100)); !errors.As(err, &qe) {
		t.Fatalf("%v, want QuotaError from the team's own limit", err)
	}
	must(t, f.db.SetQuota(f.ctx, f.team, ptr(0)))
	must(t, f.db.SetQuota(f.ctx, f.team, ptr(5)))
	must(t, f.admit("t1", "v", 4, ptr(1)))
	must(t, f.db.SetQuota(f.ctx, f.team, nil))
	if q := f.quota(t, f.team, ptr(100)); *q.Limit != 100 {
		t.Fatalf("limit %d after clearing, want the default 100", *q.Limit)
	}
	if err := f.db.SetQuota(f.ctx, domain.UserOwner("nobody"), ptr(1)); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("unknown user: %v, want ErrNotFound", err)
	}
	must(t, f.db.CreateTeam(f.ctx, "U", "Unused"))
	must(t, f.db.SetQuota(f.ctx, domain.TeamOwner("U"), ptr(1)))
	must(t, f.db.DeleteTeam(f.ctx, "U"))
	var n int
	must(t, f.db.sql.QueryRow(`SELECT count(*) FROM quota_limits`).Scan(&n))
	if n != 0 {
		t.Fatalf("%d quota rows after deleting the team, want 0", n)
	}
}
