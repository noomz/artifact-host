package sites

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/noomz/artifact-host/internal/blob"
	"github.com/noomz/artifact-host/internal/domain"
)

// countingStore counts puts from any goroutine.
type countingStore struct {
	blob.Store
	puts atomic.Int64
}

func (s *countingStore) Put(ctx context.Context, key string, body []byte, ctype string) error {
	s.puts.Add(1)
	return s.Store.Put(ctx, key, body, ctype)
}

var pageSize = int64(len(html()[0].Body))

func usage(t *testing.T, h *Host, owner domain.ProjectOwner) int64 {
	t.Helper()
	qs, err := h.Meta.Quotas(context.Background(), []domain.ProjectOwner{owner}, h.DefaultQuota)
	if err != nil || qs[0].Usage == nil {
		t.Fatalf("usage of %+v: %+v %v", owner, qs, err)
	}
	return *qs[0].Usage
}

func setQuota(t *testing.T, h *Host, owner domain.ProjectOwner, n int64) {
	t.Helper()
	if _, err := h.SetQuota(context.Background(), domain.Principal{Admin: true}, owner, &n); err != nil {
		t.Fatal(err)
	}
}

func isQuotaErr(err error) bool {
	var qe *domain.QuotaError
	return errors.As(err, &qe)
}

func TestParallelPublishesNeverExceedTheTeamQuota(t *testing.T) {
	h, ada := setup(t)
	ctx := context.Background()
	store := &countingStore{Store: h.Blob}
	h.Blob = store
	if err := h.Meta.CreateTeam(ctx, "T", "team"); err != nil {
		t.Fatal(err)
	}
	if err := h.Meta.AddMember(ctx, "T", ada.User); err != nil {
		t.Fatal(err)
	}
	ada.Teams = []domain.TeamID{"T"}
	var projects []domain.NodeID
	for _, name := range []string{"A", "B", "C"} {
		p, err := h.CreateProject(ctx, ada, name, "T", Sharing{})
		if err != nil {
			t.Fatal(err)
		}
		projects = append(projects, p.ID)
	}
	team := domain.TeamOwner("T")
	const admitted = 5
	setQuota(t, h, team, admitted*pageSize)

	var wg sync.WaitGroup
	var ok, refused atomic.Int64
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := h.Publish(ctx, ada, PublishIn{Files: html(), Project: projects[i%len(projects)]})
			switch {
			case err == nil:
				ok.Add(1)
			case isQuotaErr(err):
				refused.Add(1)
			default:
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != admitted || refused.Load() != 20-admitted {
		t.Fatalf("%d published, %d refused; want %d and %d", ok.Load(), refused.Load(), admitted, 20-admitted)
	}
	if got := usage(t, h, team); got != admitted*pageSize {
		t.Fatalf("usage %d, want %d", got, admitted*pageSize)
	}
	if store.puts.Load() != admitted {
		t.Fatalf("%d puts, want %d: a refused publish wrote to S3", store.puts.Load(), admitted)
	}
	all, err := h.Meta.ListSites(ctx)
	if err != nil || len(all) != admitted {
		t.Fatalf("%d sites, want %d: a refused new artifact was left behind (%v)", len(all), admitted, err)
	}
}

func TestRefusedRepublishWritesNothing(t *testing.T) {
	h, spy, ada, _ := treeSetup(t)
	ctx := context.Background()
	out, err := h.Publish(ctx, ada, PublishIn{Files: html()})
	if err != nil {
		t.Fatal(err)
	}
	me := domain.UserOwner(ada.User)
	setQuota(t, h, me, pageSize)
	puts := spy.puts
	_, err = h.Publish(ctx, ada, PublishIn{Site: out.Site, Files: html()})
	var qe *domain.QuotaError
	if !errors.As(err, &qe) || qe.Usage != pageSize || qe.Limit != pageSize {
		t.Fatalf("republish over quota: %v, want QuotaError usage %d limit %d", err, pageSize, pageSize)
	}
	if spy.puts != puts {
		t.Fatalf("%d puts after refusal, want none", spy.puts-puts)
	}
	vs, err := h.Meta.SiteVersions(ctx, out.Site)
	if err != nil || len(vs) != 1 || vs[0].ID != out.Version {
		t.Fatalf("versions %+v %v, want only %s", vs, err, out.Version)
	}
	if _, err := h.Meta.Site(ctx, out.Site); err != nil {
		t.Fatalf("refused republish removed its site: %v", err)
	}
}

func TestDefaultQuotaAppliesWithoutALimit(t *testing.T) {
	h, ada := setup(t)
	ctx := context.Background()
	def := pageSize
	h.DefaultQuota = &def
	if _, err := h.Publish(ctx, ada, PublishIn{Files: html()}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Publish(ctx, ada, PublishIn{Files: html()}); !isQuotaErr(err) {
		t.Fatalf("second site: %v, want QuotaError from the default", err)
	}
	setQuota(t, h, domain.UserOwner(ada.User), 2*pageSize)
	if _, err := h.Publish(ctx, ada, PublishIn{Files: html()}); err != nil {
		t.Fatalf("after raising the user's own limit: %v", err)
	}
}

func TestPruneBeforeAdmissionFreesQuota(t *testing.T) {
	h, ada := setup(t)
	ctx := context.Background()
	me := domain.UserOwner(ada.User)
	setQuota(t, h, me, 2*pageSize)
	out, err := h.Publish(ctx, ada, PublishIn{Files: html()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Publish(ctx, ada, PublishIn{Site: out.Site, Files: html()}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Publish(ctx, ada, PublishIn{Site: out.Site, Files: html()}); !isQuotaErr(err) {
		t.Fatalf("third version with prune off: %v, want QuotaError", err)
	}
	h.Retention = Retention{Keep: 1, Prune: true}
	if _, err := h.Publish(ctx, ada, PublishIn{Site: out.Site, Files: html()}); err != nil {
		t.Fatalf("with prune on: %v, want the non-current version pruned first", err)
	}
	if got := usage(t, h, me); got != pageSize {
		t.Fatalf("usage %d after prune to 1, want %d", got, pageSize)
	}
}

func TestFailedPruneDeleteKeepsBytesCounted(t *testing.T) {
	h, spy, ada, _ := treeSetup(t)
	ctx := context.Background()
	h.Retention = Retention{Keep: 1, Prune: true}
	me := domain.UserOwner(ada.User)
	setQuota(t, h, me, 2*pageSize)
	out, err := h.Publish(ctx, ada, PublishIn{Files: html()})
	if err != nil {
		t.Fatal(err)
	}
	spy.failDelete = true
	if _, err := h.Publish(ctx, ada, PublishIn{Site: out.Site, Files: html()}); err != nil {
		t.Fatal(err)
	}
	if got := usage(t, h, me); got != 2*pageSize {
		t.Fatalf("usage %d with the old version's delete failed, want %d", got, 2*pageSize)
	}
	if _, err := h.Publish(ctx, ada, PublishIn{Site: out.Site, Files: html()}); !isQuotaErr(err) {
		t.Fatalf("publish while the pruned version's files remain: %v, want QuotaError", err)
	}
	spy.failDelete = false
	if err := h.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if got := usage(t, h, me); got != pageSize {
		t.Fatalf("usage %d after the reconciler deleted the files, want %d", got, pageSize)
	}
	if _, err := h.Publish(ctx, ada, PublishIn{Site: out.Site, Files: html()}); err != nil {
		t.Fatalf("publish after the delete: %v", err)
	}
}

func TestQuotasCoverMeAndMyTeams(t *testing.T) {
	h, ada := setup(t)
	ctx := context.Background()
	for _, id := range []domain.TeamID{"T", "U"} {
		if err := h.Meta.CreateTeam(ctx, id, string(id)); err != nil {
			t.Fatal(err)
		}
	}
	ada.Teams = []domain.TeamID{"T"}
	qs, err := h.Quotas(ctx, ada)
	if err != nil || len(qs) != 2 || qs[0].Owner != domain.UserOwner(ada.User) || qs[1].Owner != domain.TeamOwner("T") {
		t.Fatalf("quotas %+v %v, want ada then T", qs, err)
	}
	all, err := h.Quotas(ctx, domain.Principal{Admin: true})
	if err != nil || len(all) != 3 {
		t.Fatalf("admin quotas %+v %v, want ada, T, U", all, err)
	}
	if _, err := h.Quotas(ctx, domain.Principal{}); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("no user: %v", err)
	}
	if _, err := h.SetQuota(ctx, ada, domain.TeamOwner("T"), nil); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("user sets quota: %v, want ErrForbidden", err)
	}
}

func TestParseDefaultQuota(t *testing.T) {
	for in, want := range map[string]int64{"500MiB": 500 << 20, "1GiB": 1 << 30, "1048576": 1 << 20} {
		if got, err := ParseDefaultQuota(in); err != nil || *got != want {
			t.Errorf("ParseDefaultQuota(%q) = %v, %v; want %d", in, got, err, want)
		}
	}
	if got, err := ParseDefaultQuota(""); got != nil || err != nil {
		t.Errorf("empty: %v, %v; want no limit", got, err)
	}
	if _, err := ParseDefaultQuota("1GB"); err == nil {
		t.Error("1GB accepted")
	}
}
