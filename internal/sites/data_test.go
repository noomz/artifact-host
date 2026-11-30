package sites

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/noomz/artifact-host/internal/domain"
)

var notes = mustParse(domain.ParseCollection("notes"))

func mustParse[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func docBody(t testing.TB, s string) domain.DocBody {
	t.Helper()
	b, err := domain.ParseDocBody([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func dataSite(t testing.TB, h *Host, actor domain.Principal) domain.SiteID {
	t.Helper()
	out, err := h.Publish(context.Background(), actor, PublishIn{Visibility: domain.VisOwner, Files: html()})
	if err != nil {
		t.Fatal(err)
	}
	return out.Site
}

func TestDataCompareAndSet(t *testing.T) {
	h, ada := setup(t)
	ctx := context.Background()
	site := dataSite(t, h, ada)
	id := mustParse(domain.ParseDocID("a"))
	first, err := h.PutDoc(ctx, site, notes, id, domain.ExpectAbsent(), docBody(t, `{"v":1}`))
	if err != nil || !first.Created || first.Seq != 1 {
		t.Fatalf("create: %+v %v", first, err)
	}
	var ce *domain.ConflictError
	if _, err := h.PutDoc(ctx, site, notes, id, domain.ExpectAbsent(), docBody(t, `{}`)); !errors.As(err, &ce) ||
		ce.Current.Rev != first.Rev || string(ce.Current.Body.Bytes()) != `{"v":1}` {
		t.Fatalf("create over a live doc: %v, want a conflict holding it", err)
	}
	ghost := mustParse(domain.ParseDocID("ghost"))
	if _, err := h.PutDoc(ctx, site, notes, ghost, domain.ExpectRev(first.Rev), docBody(t, `{}`)); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("replace of no doc: %v, want ErrNotFound", err)
	}
	second, err := h.PutDoc(ctx, site, notes, id, domain.ExpectRev(first.Rev), docBody(t, `{"v":2}`))
	if err != nil || second.Created || second.Rev == first.Rev || second.Seq != 2 {
		t.Fatalf("replace: %+v %v", second, err)
	}
	if _, err := h.DeleteDoc(ctx, site, notes, id, first.Rev); !errors.As(err, &ce) || ce.Current.Rev != second.Rev {
		t.Fatalf("delete at a stale rev: %v, want a conflict", err)
	}
	if _, err := h.DeleteDoc(ctx, site, notes, id, second.Rev); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Doc(ctx, site, notes, id); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("read after delete: %v", err)
	}
	if _, err := h.DeleteDoc(ctx, site, notes, id, second.Rev); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("delete of a tombstone: %v, want ErrNotFound", err)
	}
	again, err := h.PutDoc(ctx, site, notes, id, domain.ExpectAbsent(), docBody(t, `{"v":3}`))
	if err != nil || !again.Created {
		t.Fatalf("create over a tombstone: %+v %v", again, err)
	}
	made, err := h.CreateDoc(ctx, site, notes, docBody(t, `[]`))
	if err != nil {
		t.Fatal(err)
	}
	got, err := h.Doc(ctx, site, notes, made.ID)
	if err != nil || got.Rev != made.Rev || string(got.Body.Bytes()) != `[]` {
		t.Fatalf("read server-id doc: %+v %v", got, err)
	}
}

// A zero rev matches no stored doc: it never turns a replace into a create
// or a delete of nothing into a tombstone.
func TestDataZeroRevMatchesNothing(t *testing.T) {
	h, ada := setup(t)
	ctx := context.Background()
	site := dataSite(t, h, ada)
	ghost := mustParse(domain.ParseDocID("ghost"))
	if _, err := h.PutDoc(ctx, site, notes, ghost, domain.ExpectRev(domain.Rev{}), docBody(t, "1")); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("replace at zero rev: %v, want ErrNotFound", err)
	}
	if _, err := h.PutDoc(ctx, site, notes, ghost, domain.Expect{}, docBody(t, "1")); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("zero Expect: %v, want ErrNotFound", err)
	}
	if _, err := h.DeleteDoc(ctx, site, notes, ghost, domain.Rev{}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("delete at zero rev: %v, want ErrNotFound", err)
	}
	live, err := h.CreateDoc(ctx, site, notes, docBody(t, "1"))
	if err != nil {
		t.Fatal(err)
	}
	var ce *domain.ConflictError
	if _, err := h.DeleteDoc(ctx, site, notes, live.ID, domain.Rev{}); !errors.As(err, &ce) {
		t.Fatalf("delete of a live doc at zero rev: %v, want a conflict", err)
	}
	if page, err := h.DocFeed(ctx, site, notes, 0); err != nil || len(page.Changes) != 1 {
		t.Fatalf("feed %+v %v, want only the one create", page, err)
	}
}

// V4: writers racing on one rev get exactly one success; every other gets a
// conflict that names the winner's rev and body.
func TestDataSameRevWritersGetOneConflictEach(t *testing.T) {
	h, ada := setup(t)
	ctx := context.Background()
	site := dataSite(t, h, ada)
	id := mustParse(domain.ParseDocID("a"))
	base, err := h.PutDoc(ctx, site, notes, id, domain.ExpectAbsent(), docBody(t, `0`))
	if err != nil {
		t.Fatal(err)
	}
	const writers = 16
	var wg sync.WaitGroup
	var mu sync.Mutex
	var won []domain.Written
	var lost []*domain.ConflictError
	for i := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w, err := h.PutDoc(ctx, site, notes, id, domain.ExpectRev(base.Rev), docBody(t, fmt.Sprint(i+1)))
			mu.Lock()
			defer mu.Unlock()
			var ce *domain.ConflictError
			switch {
			case err == nil:
				won = append(won, w)
			case errors.As(err, &ce):
				lost = append(lost, ce)
			default:
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if len(won) != 1 || len(lost) != writers-1 {
		t.Fatalf("%d won, %d conflicts; want 1 and %d", len(won), len(lost), writers-1)
	}
	cur, err := h.Doc(ctx, site, notes, id)
	if err != nil || cur.Rev != won[0].Rev {
		t.Fatalf("stored %+v %v, want the winner's rev", cur, err)
	}
	for _, ce := range lost {
		if ce.Current.Rev != won[0].Rev || string(ce.Current.Body.Bytes()) != string(cur.Body.Bytes()) {
			t.Fatalf("conflict holds %+v, want the winner %+v", ce.Current, cur)
		}
	}
}

// V4: a poller that keeps the feed's seq sees the latest rev of every doc,
// in seq order, while writers on this and another collection race it.
func TestDataFeedMissesNothingUnderConcurrentWrites(t *testing.T) {
	h, ada := setup(t)
	ctx := context.Background()
	site := dataSite(t, h, ada)
	other := mustParse(domain.ParseCollection("other"))
	const writers, docs, rounds = 4, 6, 5
	done := make(chan struct{})
	var wg sync.WaitGroup
	for w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for d := range docs {
				id := mustParse(domain.ParseDocID(fmt.Sprintf("w%d-d%d", w, d)))
				rev := domain.ExpectAbsent()
				for r := range rounds {
					out, err := h.PutDoc(ctx, site, notes, id, rev, docBody(t, fmt.Sprint(r)))
					if err != nil {
						t.Error(err)
						return
					}
					rev = domain.ExpectRev(out.Rev)
					if _, err := h.CreateDoc(ctx, site, other, docBody(t, "0")); err != nil {
						t.Error(err)
						return
					}
				}
				if d%2 == 0 {
					cur, _ := rev.Rev()
					if _, err := h.DeleteDoc(ctx, site, notes, id, cur); err != nil {
						t.Error(err)
					}
				}
			}
		}()
	}
	go func() { wg.Wait(); close(done) }()

	seen := map[domain.DocID]domain.Change{}
	var since domain.Seq
	poll := func() {
		page, err := h.DocFeed(ctx, site, notes, since)
		if err != nil {
			t.Fatal(err)
		}
		last := since
		for _, c := range page.Changes {
			if c.Seq <= last {
				t.Fatalf("seq %d after %d", c.Seq, last)
			}
			last = c.Seq
			seen[c.ID] = c
		}
		if page.Seq < last {
			t.Fatalf("page seq %d below its last change %d", page.Seq, last)
		}
		since = page.Seq
	}
	for running := true; running; {
		select {
		case <-done:
			running = false
		default:
		}
		poll()
	}
	poll()

	live, err := h.ListDocs(ctx, site, notes, domain.DocID{})
	if err != nil {
		t.Fatal(err)
	}
	if len(live.Items) != writers*docs/2 {
		t.Fatalf("%d live docs, want %d", len(live.Items), writers*docs/2)
	}
	for _, d := range live.Items {
		if c := seen[d.ID]; c.Rev != d.Rev || c.Deleted {
			t.Fatalf("feed has %+v for live %+v", c, d)
		}
	}
	deleted := 0
	for _, c := range seen {
		if c.Deleted {
			deleted++
		}
	}
	if len(seen) != writers*docs || deleted != writers*docs/2 {
		t.Fatalf("feed saw %d docs, %d deleted; want %d and %d", len(seen), deleted, writers*docs, writers*docs/2)
	}
}

func TestDataListPages(t *testing.T) {
	h, ada := setup(t)
	ctx := context.Background()
	site := dataSite(t, h, ada)
	const n = domain.ListPageSize + 5
	for i := range n {
		id := mustParse(domain.ParseDocID(fmt.Sprintf("d%03d", i)))
		if _, err := h.PutDoc(ctx, site, notes, id, domain.ExpectAbsent(), docBody(t, "1")); err != nil {
			t.Fatal(err)
		}
	}
	first, err := h.ListDocs(ctx, site, notes, domain.DocID{})
	if err != nil || len(first.Items) != domain.ListPageSize || first.Next.String() != "d199" {
		t.Fatalf("first page: %d items, next %q, %v", len(first.Items), first.Next, err)
	}
	second, err := h.ListDocs(ctx, site, notes, first.Next)
	if err != nil || len(second.Items) != 5 || second.Items[0].ID.String() != "d200" || !second.Next.IsZero() {
		t.Fatalf("second page: %+v %v", second, err)
	}
}

// V7: data bytes count toward the owner's quota with the main DB's, a write
// that would pass the limit stores nothing, and a delete frees its bytes.
func TestDataQuotaAtBoundary(t *testing.T) {
	h, ada := setup(t)
	ctx := context.Background()
	site := dataSite(t, h, ada)
	me := domain.UserOwner(ada.User)
	const room = 100
	setQuota(t, h, me, pageSize+room)
	fill := func(n int) domain.DocBody { return docBody(t, `"`+strings.Repeat("x", n-2)+`"`) }
	a := mustParse(domain.ParseDocID("a"))
	w, err := h.PutDoc(ctx, site, notes, a, domain.ExpectAbsent(), fill(room))
	if err != nil {
		t.Fatalf("write to exactly the limit: %v", err)
	}
	if got := quotaUsage(t, h, ada); got != pageSize+room {
		t.Fatalf("usage %d, want versions %d + data %d", got, pageSize, room)
	}
	b := mustParse(domain.ParseDocID("b"))
	var qe *domain.QuotaError
	if _, err := h.PutDoc(ctx, site, notes, b, domain.ExpectAbsent(), fill(2)); !errors.As(err, &qe) || qe.Usage != pageSize+room {
		t.Fatalf("one doc past the limit: %v, want QuotaError at usage %d", err, pageSize+room)
	}
	if _, err := h.Doc(ctx, site, notes, b); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("refused doc stored: %v", err)
	}
	// Replacing counts only the difference.
	if w, err = h.PutDoc(ctx, site, notes, a, domain.ExpectRev(w.Rev), fill(room)); err != nil {
		t.Fatalf("same-size replace at the limit: %v", err)
	}
	if _, err := h.Publish(ctx, ada, PublishIn{Site: site, Files: html()}); !isQuotaErr(err) {
		t.Fatalf("publish with data filling the quota: %v, want QuotaError", err)
	}
	// An owner over the limit can still shrink a doc, but not grow it.
	setQuota(t, h, me, pageSize+room/8)
	if w, err = h.PutDoc(ctx, site, notes, a, domain.ExpectRev(w.Rev), fill(room/4)); err != nil {
		t.Fatalf("shrink while over the limit: %v", err)
	}
	if _, err := h.PutDoc(ctx, site, notes, a, domain.ExpectRev(w.Rev), fill(room)); !errors.As(err, &qe) {
		t.Fatalf("grow past the limit: %v, want QuotaError", err)
	}
	setQuota(t, h, me, pageSize+room)
	if _, err := h.DeleteDoc(ctx, site, notes, a, w.Rev); err != nil {
		t.Fatal(err)
	}
	if got := quotaUsage(t, h, ada); got != pageSize {
		t.Fatalf("usage %d after delete, want %d", got, pageSize)
	}
	if _, err := h.PutDoc(ctx, site, notes, b, domain.ExpectAbsent(), fill(room)); err != nil {
		t.Fatalf("write after delete freed the bytes: %v", err)
	}
}

func quotaUsage(t *testing.T, h *Host, actor domain.Principal) int64 {
	t.Helper()
	qs, err := h.Quotas(context.Background(), actor)
	if err != nil || qs[0].Usage == nil {
		t.Fatalf("quotas %+v %v", qs, err)
	}
	return *qs[0].Usage
}

// V7: publishes and data writes race for the last room, each fitting alone;
// exactly as many land as the room holds and usage never passes the limit.
// The race window is small, so it runs many rounds.
func TestDataWritesAndPublishesRaceForTheLastRoom(t *testing.T) {
	for i := range 30 {
		t.Run(fmt.Sprint(i), raceForTheLastRoom)
	}
}

func raceForTheLastRoom(t *testing.T) {
	h, ada := setup(t)
	ctx := context.Background()
	site := dataSite(t, h, ada)
	const room, each = 4, 8
	setQuota(t, h, domain.UserOwner(ada.User), (1+room)*pageSize)
	doc := docBody(t, `"`+strings.Repeat("x", int(pageSize)-2)+`"`)
	var wg sync.WaitGroup
	var mu sync.Mutex
	landed := 0
	done := func(err error) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case err == nil:
			landed++
		case !isQuotaErr(err):
			t.Error(err)
		}
	}
	for i := range each {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, err := h.Publish(ctx, ada, PublishIn{Site: site, Files: html()})
			done(err)
		}()
		go func() {
			defer wg.Done()
			_, err := h.PutDoc(ctx, site, notes, mustParse(domain.ParseDocID(fmt.Sprint("d", i))), domain.ExpectAbsent(), doc)
			done(err)
		}()
	}
	wg.Wait()
	if got := quotaUsage(t, h, ada); landed != room || got != (1+room)*pageSize {
		t.Fatalf("%d landed, usage %d; want %d and %d", landed, got, room, (1+room)*pageSize)
	}
}

// V5: tombstones older than 30 days go, and a feed from before the purge must
// resync. A fresh feed from 0 still works.
func TestDataPurgeThenOldSinceResyncs(t *testing.T) {
	h, ada := setup(t)
	clk := withClock(h)
	ctx := context.Background()
	site := dataSite(t, h, ada)
	a := mustParse(domain.ParseDocID("a"))
	w, err := h.PutDoc(ctx, site, notes, a, domain.ExpectAbsent(), docBody(t, "1"))
	if err != nil {
		t.Fatal(err)
	}
	tomb, err := h.DeleteDoc(ctx, site, notes, a, w.Rev)
	if err != nil {
		t.Fatal(err)
	}
	b, err := h.CreateDoc(ctx, site, notes, docBody(t, "2"))
	if err != nil {
		t.Fatal(err)
	}
	clk.advance(domain.TombstoneTTL - time.Minute)
	if err := h.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if page, err := h.DocFeed(ctx, site, notes, w.Seq); err != nil || len(page.Changes) != 2 || !page.Changes[0].Deleted {
		t.Fatalf("before 30 days: %+v %v, want the tombstone kept", page, err)
	}
	clk.advance(2 * time.Minute)
	for range 2 {
		if err := h.Reconcile(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.DocFeed(ctx, site, notes, w.Seq); !errors.Is(err, domain.ErrResync) {
		t.Fatalf("since before the purged tombstone: %v, want ErrResync", err)
	}
	for _, since := range []domain.Seq{0, tomb.Seq} {
		page, err := h.DocFeed(ctx, site, notes, since)
		if err != nil || len(page.Changes) != 1 || page.Changes[0].ID != b.ID || page.Seq != b.Seq {
			t.Fatalf("since %d: %+v %v, want only %s", since, page, err, b.ID)
		}
	}
}

// V11: the reconciler removes data of sites gone from the main DB, and only
// theirs, at most sweepDrops sites per pass.
func TestDataOrphanSweep(t *testing.T) {
	h, ada := setup(t)
	ctx := context.Background()
	kept := dataSite(t, h, ada)
	if _, err := h.CreateDoc(ctx, kept, notes, docBody(t, "1")); err != nil {
		t.Fatal(err)
	}
	var gone []domain.SiteID
	for range sweepDrops + 2 {
		s := dataSite(t, h, ada)
		if _, err := h.CreateDoc(ctx, s, notes, docBody(t, "1")); err != nil {
			t.Fatal(err)
		}
		crashAfterMainDelete(t, h, s)
		gone = append(gone, s)
	}
	withData := func() int {
		left := 0
		for _, s := range append([]domain.SiteID{kept}, gone...) {
			page, err := h.ListDocs(ctx, s, notes, domain.DocID{})
			if err != nil {
				t.Fatal(err)
			}
			left += len(page.Items)
		}
		return left
	}
	if err := h.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if got := withData(); got != 3 {
		t.Fatalf("%d sites with data after one pass, want kept + 2 left over the cap", got)
	}
	for range 2 {
		if err := h.Reconcile(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if got := withData(); got != 1 {
		t.Fatalf("%d sites with data after more passes, want only the kept one", got)
	}
	if page, err := h.ListDocs(ctx, kept, notes, domain.DocID{}); err != nil || len(page.Items) != 1 {
		t.Fatalf("kept site: %+v %v", page, err)
	}
	if feed, err := h.DocFeed(ctx, gone[0], notes, 0); err != nil || len(feed.Changes) != 0 || feed.Seq != 0 {
		t.Fatalf("swept site feed %+v %v, want empty from seq 0", feed, err)
	}
}

// A move between two owners takes both locks (site-data V7, V11). Callers
// naming them in either order, or one owner twice, never deadlock, and no
// slot outlives its holders.
func TestOwnerLocksTakeOwnersInOneOrder(t *testing.T) {
	var l ownerLocks
	a, b := domain.UserOwner("a"), domain.TeamOwner("b")
	orders := [][]domain.ProjectOwner{{a, b}, {b, a}, {a, a}, {b}}
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 500 {
				l.lock(orders[i%len(orders)]...)()
			}
		}()
	}
	finished := make(chan struct{})
	go func() { wg.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-time.After(10 * time.Second):
		t.Fatal("deadlock taking two owners' locks")
	}
	if len(l.owners) != 0 {
		t.Fatalf("%d owner slots left after every unlock", len(l.owners))
	}
}

// The publish switch changes with the version that goes live, in the same
// commit, so concurrent publishes leave the switch of the last one to commit.
func TestPublishSetsDataSwitchWithTheVersion(t *testing.T) {
	h, ada := setup(t)
	ctx := context.Background()
	on, off := true, false
	out, err := h.Publish(ctx, ada, PublishIn{Visibility: domain.VisOwner, Files: html(), Data: &on})
	if err != nil {
		t.Fatal(err)
	}
	want := func(step string, data bool) {
		t.Helper()
		s, err := h.Meta.Site(ctx, out.Site)
		if err != nil || s.Data != data {
			t.Fatalf("%s: data %v %v, want %v", step, s.Data, err, data)
		}
	}
	want("first publish with data on", true)
	if _, err := h.Publish(ctx, ada, PublishIn{Site: out.Site, Visibility: domain.VisOwner, Files: html()}); err != nil {
		t.Fatal(err)
	}
	want("republish without the switch", true)
	if _, err := h.Publish(ctx, ada, PublishIn{Site: out.Site, Visibility: domain.VisOwner, Files: html(), Data: &off}); err != nil {
		t.Fatal(err)
	}
	want("republish with data off", false)
}
