package sites

import (
	"context"
	"errors"
	"testing"

	"github.com/noomz/artifact-host/internal/domain"
)

// noTrace fails unless the server holds nothing of any site: no site row, no
// artifact node, no listed site, and no object.
func noTrace(t *testing.T, h *Host, actor domain.Principal) {
	t.Helper()
	ctx := context.Background()
	if all, err := h.Meta.ListSites(ctx); err != nil || len(all) != 0 {
		t.Fatalf("site rows after a failed first publish: %+v %v", all, err)
	}
	nodes, err := h.Meta.ProjectTrees(ctx, actor)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range nodes {
		if n.Kind == domain.KindArtifact {
			t.Fatalf("artifact node after a failed first publish: %+v", n)
		}
	}
	if listed, err := h.Sites(ctx, actor); err != nil || len(listed) != 0 {
		t.Fatalf("listed sites after a failed first publish: %+v %v", listed, err)
	}
	if keys := objects(t, h, ""); len(keys) != 0 {
		t.Fatalf("objects after a failed first publish: %v", keys)
	}
}

func TestFailedFirstPublishLeavesNothing(t *testing.T) {
	t.Run("upload error", func(t *testing.T) {
		h, ada := setup(t)
		// The first file lands, the second put fails.
		h.Blob = &failingPut{Store: h.Blob, n: 2}
		if _, err := h.Publish(context.Background(), ada, PublishIn{Files: pages(3)}); err == nil || err.Error() != "s3 down" {
			t.Fatalf("publish with a failing put: %v", err)
		}
		noTrace(t, h, ada)
	})

	t.Run("cancelled request", func(t *testing.T) {
		h, ada := setup(t)
		g := gate(h.Blob)
		h.Blob = g
		ctx, cancel := context.WithCancel(context.Background())
		errc := make(chan error, 1)
		go func() {
			_, err := h.Publish(ctx, ada, PublishIn{Files: pages(3)})
			errc <- err
		}()
		<-g.started
		cancel()
		if err := <-errc; !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled publish: %v", err)
		}
		noTrace(t, h, ada)
	})

	// With S3 down for the cleanup too, the artifact is left deleting, which
	// the reconciler finishes.
	t.Run("upload error with deletes failing", func(t *testing.T) {
		h, spy, ada, _ := treeSetup(t)
		h.Blob = &failingPut{Store: spy, n: 2}
		spy.failDelete = true
		ctx := context.Background()
		if _, err := h.Publish(ctx, ada, PublishIn{Files: pages(3)}); err == nil {
			t.Fatal("publish succeeded with a failing put")
		}
		nodes, err := h.Meta.ProjectTrees(ctx, ada)
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range nodes {
			if n.Kind == domain.KindArtifact && n.State != domain.StateDeleting {
				t.Fatalf("artifact of a failed first publish is %s, want deleting", n.State)
			}
		}
		spy.failDelete = false
		if err := h.Reconcile(ctx); err != nil {
			t.Fatal(err)
		}
		noTrace(t, h, ada)
	})
}

// The artifact node is in its project's tree while the first upload runs, so
// a second publish can reach the site before the first one fails. The first
// one's cleanup must not take a committed version with it.
func TestFailedFirstPublishKeepsASitePublishedMeanwhile(t *testing.T) {
	h, ada := setup(t)
	g := gate(h.Blob)
	h.Blob = g
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() {
		_, err := h.Publish(ctx, ada, PublishIn{Files: html()})
		errc <- err
	}()
	<-g.started
	all, err := h.Meta.ListSites(context.Background())
	if err != nil || len(all) != 1 {
		t.Fatalf("sites during the first upload: %+v %v", all, err)
	}
	out, err := h.Publish(context.Background(), ada, PublishIn{Site: all[0].ID, Files: html()})
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := <-errc; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled publish: %v", err)
	}
	if got := current(t, h, out.Site); got != out.Version {
		t.Fatalf("current %q after the first publish failed, want %s", got, out.Version)
	}
	if keys := objects(t, h, objectKey(out.Site, out.Version, "")); len(keys) != 1 {
		t.Fatalf("files of the committed version: %v, want index.html", keys)
	}
}
