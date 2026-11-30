package sites

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/noomz/artifact-host/internal/domain"
)

// hasData reports whether the data DB holds anything of site: its per-site
// row, or any doc or tombstone in notes.
func hasData(t *testing.T, h *Host, site domain.SiteID) bool {
	t.Helper()
	ctx := context.Background()
	ids, err := h.Data.DataSites(ctx, "", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	feed, err := h.DocFeed(ctx, site, notes, 0)
	if err != nil {
		t.Fatal(err)
	}
	return slices.Contains(ids, site) || len(feed.Changes) > 0
}

// crashAfterMainDelete leaves site as a process killed inside DeleteSite
// would: files and main-DB rows gone, data rows not yet.
func crashAfterMainDelete(t *testing.T, h *Host, site domain.SiteID) {
	t.Helper()
	ctx := context.Background()
	if err := h.Blob.DeletePrefix(ctx, string(site)+"/"); err != nil {
		t.Fatal(err)
	}
	if err := h.Meta.DeleteSite(ctx, site); err != nil {
		t.Fatal(err)
	}
}

func withDocs(t *testing.T, h *Host, site domain.SiteID) {
	t.Helper()
	ctx := context.Background()
	gone, err := h.CreateDoc(ctx, site, notes, docBody(t, "1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.DeleteDoc(ctx, site, notes, gone.ID, gone.Rev); err != nil {
		t.Fatal(err)
	}
	if _, err := h.CreateDoc(ctx, site, notes, docBody(t, "2")); err != nil {
		t.Fatal(err)
	}
}

// V11: site delete removes the site's docs and tombstones at once, and no
// other site's.
func TestDataSiteDeleteDropsData(t *testing.T) {
	h, ada := setup(t)
	gone, kept := dataSite(t, h, ada), dataSite(t, h, ada)
	withDocs(t, h, gone)
	withDocs(t, h, kept)
	if err := h.DeleteSite(context.Background(), gone); err != nil {
		t.Fatal(err)
	}
	if hasData(t, h, gone) {
		t.Fatal("deleted site still has data")
	}
	if !hasData(t, h, kept) {
		t.Fatal("other site lost its data")
	}
}

// V11: a kill between the main-DB delete and the data delete converges on
// the next reconcile.
func TestDataKillBetweenDeletesThenReconcile(t *testing.T) {
	h, ada := setup(t)
	site := dataSite(t, h, ada)
	withDocs(t, h, site)
	crashAfterMainDelete(t, h, site)
	if !hasData(t, h, site) {
		t.Fatal("setup: crash left no data to sweep")
	}
	if err := h.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if hasData(t, h, site) {
		t.Fatal("data left after reconcile")
	}
}

// V11: a write whose owner lock is held while the site is deleted lands
// before the data delete, never after it. The test holds the owner lock as
// a writer inside its read-check-write would.
func TestDataWriteHoldingOwnerLockLandsBeforeDrop(t *testing.T) {
	h, ada := setup(t)
	ctx := context.Background()
	site := dataSite(t, h, ada)
	owner, err := h.Meta.SiteOwner(ctx, site)
	if err != nil {
		t.Fatal(err)
	}
	unlock := h.owners.lock(owner)
	deleted := make(chan error, 1)
	go func() { deleted <- h.DeleteSite(ctx, site) }()
	time.Sleep(50 * time.Millisecond)
	if _, err := h.Data.PutDoc(ctx, site, notes, mustParse(domain.ParseDocID("late")), domain.ExpectAbsent(), docBody(t, "1"), domain.NewRev(), h.now(), nil); err != nil {
		t.Fatal(err)
	}
	unlock()
	if err := <-deleted; err != nil {
		t.Fatal(err)
	}
	if hasData(t, h, site) {
		t.Fatal("write racing delete left data")
	}
	if err := h.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if hasData(t, h, site) {
		t.Fatal("data left after reconcile")
	}
}

// V11: writers running through a delete end with ErrNotFound and leave no
// data, before or after reconcile.
func TestDataWritersRacingDeleteLeaveNoData(t *testing.T) {
	h, ada := setup(t)
	ctx := context.Background()
	site := dataSite(t, h, ada)
	var wg sync.WaitGroup
	started := make(chan struct{}, 4)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; ; i++ {
				if i == 1 {
					started <- struct{}{}
				}
				if _, err := h.CreateDoc(ctx, site, notes, docBody(t, "1")); err != nil {
					if !errors.Is(err, domain.ErrNotFound) {
						t.Error(err)
					}
					return
				}
			}
		}()
	}
	for range 4 {
		<-started
	}
	if err := h.DeleteSite(ctx, site); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if hasData(t, h, site) {
		t.Fatal("writers racing delete left data")
	}
	if err := h.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if hasData(t, h, site) {
		t.Fatal("data left after reconcile")
	}
}

// V11: a recursive folder delete removes the data of every site under it,
// at any depth, and keeps the data of sites outside it.
func TestDataRecursiveFolderDelete(t *testing.T) {
	h, _, ada, _ := treeSetup(t)
	ctx := context.Background()
	work := mustProject(t, h, ada, "Work")
	f := mustFolder(t, h, ada, work.ID, "", "f")
	g := mustFolder(t, h, ada, work.ID, f.ID, "g")
	var inside []domain.SiteID
	for _, parent := range []domain.NodeID{f.ID, g.ID} {
		out, err := h.Publish(ctx, ada, PublishIn{Visibility: domain.VisOwner, Folder: parent, Files: html()})
		if err != nil {
			t.Fatal(err)
		}
		withDocs(t, h, out.Site)
		inside = append(inside, out.Site)
	}
	outside, err := h.Publish(ctx, ada, PublishIn{Visibility: domain.VisOwner, Project: work.ID, Files: html()})
	if err != nil {
		t.Fatal(err)
	}
	withDocs(t, h, outside.Site)
	if err := h.DeleteNode(ctx, ada, f.ID, domain.KindFolder, true); err != nil {
		t.Fatal(err)
	}
	for _, s := range inside {
		if hasData(t, h, s) {
			t.Fatalf("site %s under the deleted folder still has data", s)
		}
	}
	if !hasData(t, h, outside.Site) {
		t.Fatal("site outside the folder lost its data")
	}
}

// V11: no path changes a site's owner, so its data never changes owner
// either. Every cross-owner move, admin's included, stays refused for a site
// with data, and the bytes stay counted to the first owner.
func TestDataSiteCannotChangeOwner(t *testing.T) {
	h, _, ada, bob := treeSetup(t)
	ctx := context.Background()
	admin := domain.Principal{Admin: true}
	work := mustProject(t, h, ada, "Work")
	f := mustFolder(t, h, ada, work.ID, "", "f")
	bobs := mustProject(t, h, bob, "Bob's")
	out, err := h.Publish(ctx, ada, PublishIn{Visibility: domain.VisOwner, Folder: f.ID, Files: html()})
	if err != nil {
		t.Fatal(err)
	}
	site := out.Site
	doc, err := h.CreateDoc(ctx, site, notes, docBody(t, `{"text":"hello"}`))
	if err != nil {
		t.Fatal(err)
	}
	usage := func() (int64, int64) {
		t.Helper()
		qs, err := h.quotas(ctx, []domain.ProjectOwner{domain.UserOwner(ada.User), domain.UserOwner(bob.User)})
		if err != nil || len(qs) != 2 || qs[0].Usage == nil || qs[1].Usage == nil {
			t.Fatalf("quotas %+v %v", qs, err)
		}
		return *qs[0].Usage, *qs[1].Usage
	}
	adaBefore, bobBefore := usage()

	if err := h.Move(ctx, admin, domain.NodeID(site), domain.KindArtifact, bobs.ID); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("admin moves artifact across owners: %v", err)
	}
	if err := h.Move(ctx, admin, f.ID, domain.KindFolder, bobs.ID); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("admin moves its folder across owners: %v", err)
	}
	if _, err := h.Publish(ctx, admin, PublishIn{Site: site, Project: bobs.ID, Files: html()}); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("admin republishes it into another owner's project: %v", err)
	}

	if owner, err := h.Meta.SiteOwner(ctx, site); err != nil || owner != domain.UserOwner(ada.User) {
		t.Fatalf("owner after refused moves: %v %v", owner, err)
	}
	if got, err := h.Doc(ctx, site, notes, doc.ID); err != nil || got.Rev != doc.Rev {
		t.Fatalf("doc after refused moves: %+v %v", got, err)
	}
	if a, b := usage(); a != adaBefore || b != bobBefore {
		t.Fatalf("usage ada %d bob %d, want %d %d", a, b, adaBefore, bobBefore)
	}
}
