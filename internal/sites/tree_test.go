package sites

import (
	"context"
	"errors"
	"testing"

	"github.com/noomz/artifact-host/internal/blob"
	"github.com/noomz/artifact-host/internal/domain"
)

// spyStore counts puts and can fail deletes, so tests can see what a
// rejected publish wrote and resume a delete that stopped partway.
type spyStore struct {
	blob.Store
	puts       int
	failDelete bool
}

func (s *spyStore) Put(ctx context.Context, key string, body []byte, ctype string) error {
	s.puts++
	return s.Store.Put(ctx, key, body, ctype)
}

func (s *spyStore) DeletePrefix(ctx context.Context, prefix string) error {
	if s.failDelete {
		return errors.New("s3 down")
	}
	return s.Store.DeletePrefix(ctx, prefix)
}

func treeSetup(t *testing.T) (*Host, *spyStore, domain.Principal, domain.Principal) {
	t.Helper()
	h, ada := setup(t)
	spy := &spyStore{Store: h.Blob}
	h.Blob = spy
	if err := h.Meta.CreateUser(context.Background(), "user2", "bob", []byte("hash2")); err != nil {
		t.Fatal(err)
	}
	return h, spy, ada, domain.Principal{User: "user2"}
}

func mustProject(t *testing.T, h *Host, actor domain.Principal, name string) domain.Node {
	t.Helper()
	p, err := h.CreateProject(context.Background(), actor, name, "", Sharing{})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func mustFolder(t *testing.T, h *Host, actor domain.Principal, project, parent domain.NodeID, name string) domain.Node {
	t.Helper()
	f, err := h.CreateFolder(context.Background(), actor, project, parent, name, Sharing{})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func parentOf(t *testing.T, h *Host, site domain.SiteID) domain.Node {
	t.Helper()
	up, err := h.Meta.Chain(context.Background(), domain.NodeID(site))
	if err != nil || len(up) < 2 {
		t.Fatalf("chain of %s: %+v %v", site, up, err)
	}
	return up[1]
}

func TestPublishPlacement(t *testing.T) {
	h, spy, ada, bob := treeSetup(t)
	ctx := context.Background()
	work := mustProject(t, h, ada, "Work")
	drafts := mustFolder(t, h, ada, work.ID, "", "Drafts")
	other := mustProject(t, h, ada, "Other")
	bobs := mustProject(t, h, bob, "Bob's")

	plain, err := h.Publish(ctx, ada, PublishIn{Files: html()})
	if err != nil {
		t.Fatal(err)
	}
	if p := parentOf(t, h, plain.Site); p.Kind != domain.KindProject || p.Name != domain.DefaultProject || p.Owner != domain.UserOwner(ada.User) {
		t.Fatalf("new site without headers landed in %+v, want ada's Default", p)
	}
	again, err := h.Publish(ctx, ada, PublishIn{Files: html()})
	if err != nil {
		t.Fatal(err)
	}
	if parentOf(t, h, again.Site).ID != parentOf(t, h, plain.Site).ID {
		t.Fatal("second publish created a second Default project")
	}

	inFolder, err := h.Publish(ctx, ada, PublishIn{Project: work.ID, Folder: drafts.ID, Thumbnails: domain.ThumbsOff, Files: html()})
	if err != nil {
		t.Fatal(err)
	}
	if p := parentOf(t, h, inFolder.Site); p.ID != drafts.ID {
		t.Fatalf("publish into folder landed in %+v", p)
	}
	// V17: a republish without placement headers keeps the folder and the
	// thumbnail setting.
	if _, err := h.Publish(ctx, ada, PublishIn{Site: inFolder.Site, Files: html()}); err != nil {
		t.Fatal(err)
	}
	n, err := h.Meta.Node(ctx, domain.NodeID(inFolder.Site))
	if err != nil || n.Parent != drafts.ID || n.Thumbnails != domain.ThumbsOff {
		t.Fatalf("after republish: %+v %v", n, err)
	}
	if _, err := h.Publish(ctx, ada, PublishIn{Site: inFolder.Site, Project: other.ID, Thumbnails: domain.ThumbsOn, Files: html()}); err != nil {
		t.Fatal(err)
	}
	if n, _ := h.Meta.Node(ctx, domain.NodeID(inFolder.Site)); n.Parent != other.ID || n.Project != other.ID || n.Thumbnails != domain.ThumbsOn {
		t.Fatalf("republish with Project-Id: %+v", n)
	}

	before := spy.puts
	for _, tc := range []struct {
		name string
		in   PublishIn
		want error
	}{
		{"folder outside the named project", PublishIn{Project: other.ID, Folder: drafts.ID}, domain.ErrInvalid},
		{"another user's project", PublishIn{Project: bobs.ID}, domain.ErrNotFound},
		{"unknown project", PublishIn{Project: "nope"}, domain.ErrNotFound},
		{"project id names a folder", PublishIn{Project: drafts.ID}, domain.ErrNotFound},
		{"republish into another user's project", PublishIn{Site: plain.Site, Project: bobs.ID}, domain.ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.in.Files = html()
			if _, err := h.Publish(ctx, ada, tc.in); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
	if spy.puts != before {
		t.Fatalf("rejected publishes wrote %d objects", spy.puts-before)
	}
	// Admin sees every project, so the cross-owner rule is what stops it.
	admin := domain.Principal{Admin: true}
	if _, err := h.Publish(ctx, admin, PublishIn{Site: plain.Site, Project: bobs.ID, Files: html()}); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("admin cross-owner republish: %v", err)
	}
	if spy.puts != before {
		t.Fatal("rejected admin publish wrote objects")
	}
}

func TestMoveRules(t *testing.T) {
	h, _, ada, bob := treeSetup(t)
	ctx := context.Background()
	admin := domain.Principal{Admin: true}
	work := mustProject(t, h, ada, "Work")
	other := mustProject(t, h, ada, "Other")
	bobs := mustProject(t, h, bob, "Bob's")
	a := mustFolder(t, h, ada, work.ID, "", "a")
	b := mustFolder(t, h, ada, work.ID, a.ID, "b")
	site, err := h.Publish(ctx, ada, PublishIn{Folder: b.ID, Files: html()})
	if err != nil {
		t.Fatal(err)
	}
	art := domain.NodeID(site.Site)

	for _, tc := range []struct {
		name   string
		actor  domain.Principal
		id     domain.NodeID
		kind   domain.NodeKind
		parent domain.NodeID
		want   error
	}{
		{"folder into itself", ada, a.ID, domain.KindFolder, a.ID, domain.ErrInvalid},
		{"folder into its child", ada, a.ID, domain.KindFolder, b.ID, domain.ErrInvalid},
		{"folder to another project", ada, b.ID, domain.KindFolder, other.ID, domain.ErrInvalid},
		{"artifact under an artifact", ada, art, domain.KindArtifact, art, domain.ErrInvalid},
		{"artifact to another owner's project", ada, art, domain.KindArtifact, bobs.ID, domain.ErrNotFound},
		{"admin moves artifact across owners", admin, art, domain.KindArtifact, bobs.ID, domain.ErrInvalid},
		{"admin moves folder across owners", admin, b.ID, domain.KindFolder, bobs.ID, domain.ErrInvalid},
		{"stranger moves artifact", bob, art, domain.KindArtifact, bobs.ID, domain.ErrNotFound},
		{"project is not a folder", ada, work.ID, domain.KindFolder, other.ID, domain.ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := h.Move(ctx, tc.actor, tc.id, tc.kind, tc.parent); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
	if n, _ := h.Meta.Node(ctx, art); n.Parent != b.ID {
		t.Fatalf("rejected moves changed the artifact: %+v", n)
	}

	if err := h.Move(ctx, ada, art, domain.KindArtifact, other.ID); err != nil {
		t.Fatal(err)
	}
	if n, _ := h.Meta.Node(ctx, art); n.Parent != other.ID || n.Project != other.ID {
		t.Fatalf("artifact after cross-project move: %+v", n)
	}
	if err := h.Move(ctx, ada, b.ID, domain.KindFolder, work.ID); err != nil {
		t.Fatal(err)
	}
	if n, _ := h.Meta.Node(ctx, b.ID); n.Parent != work.ID {
		t.Fatalf("folder after move: %+v", n)
	}
}

func TestFolderDepth(t *testing.T) {
	h, _, ada, _ := treeSetup(t)
	work := mustProject(t, h, ada, "Work")
	parent := work.ID
	var chain []domain.Node
	for i := 0; i < domain.MaxFolderDepth; i++ {
		f := mustFolder(t, h, ada, work.ID, parent, "f")
		chain = append(chain, f)
		parent = f.ID
	}
	ctx := context.Background()
	if _, err := h.CreateFolder(ctx, ada, work.ID, parent, "too deep", Sharing{}); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("folder 6 deep: %v", err)
	}
	// A two-level folder fits under chain[2] (folders 4 and 5), not under chain[3] (5 and 6).
	top := mustFolder(t, h, ada, work.ID, "", "top")
	mustFolder(t, h, ada, work.ID, top.ID, "child")
	if err := h.Move(context.Background(), ada, top.ID, domain.KindFolder, chain[domain.MaxFolderDepth-2].ID); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("subtree past max depth: %v", err)
	}
	if err := h.Move(context.Background(), ada, top.ID, domain.KindFolder, chain[domain.MaxFolderDepth-3].ID); err != nil {
		t.Fatalf("subtree at max depth: %v", err)
	}
}

func TestProjectsAreOwnerOnly(t *testing.T) {
	h, _, ada, bob := treeSetup(t)
	ctx := context.Background()
	work := mustProject(t, h, ada, "Work")
	f := mustFolder(t, h, ada, work.ID, "", "Docs")
	if _, err := h.CreateFolder(ctx, bob, work.ID, "", "x", Sharing{}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("stranger creates folder: %v", err)
	}
	if _, err := h.Folder(ctx, bob, f.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("stranger reads folder: %v", err)
	}
	if err := h.RenameNode(ctx, bob, work.ID, domain.KindProject, "mine"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("stranger renames project: %v", err)
	}
	if err := h.DeleteNode(ctx, bob, work.ID, domain.KindProject, true); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("stranger deletes project: %v", err)
	}
	nodes, err := h.Projects(ctx, bob)
	if err != nil || len(nodes) != 0 {
		t.Fatalf("stranger lists %+v %v", nodes, err)
	}
	if _, err := h.CreateProject(ctx, domain.Principal{Admin: true}, "x", "", Sharing{}); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("admin creates project: %v", err)
	}
	all, err := h.Projects(ctx, domain.Principal{Admin: true})
	if err != nil || len(all) != 2 {
		t.Fatalf("admin lists %+v %v", all, err)
	}
}

func TestOneLiveDefaultProject(t *testing.T) {
	h, _, ada, bob := treeSetup(t)
	ctx := context.Background()
	if _, err := h.Publish(ctx, ada, PublishIn{Files: html()}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.CreateProject(ctx, ada, "Default", "", Sharing{}); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("second Default: %v", err)
	}
	work := mustProject(t, h, ada, "Work")
	if err := h.RenameNode(ctx, ada, work.ID, domain.KindProject, "Default"); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("rename to Default: %v", err)
	}
	// Each user has their own Default.
	if _, err := h.Publish(ctx, bob, PublishIn{Files: html()}); err != nil {
		t.Fatal(err)
	}
}

func TestDefaultProjectIsPermanent(t *testing.T) {
	h, _, ada, _ := treeSetup(t)
	ctx := context.Background()
	out, err := h.Publish(ctx, ada, PublishIn{Files: html()})
	if err != nil {
		t.Fatal(err)
	}
	def := parentOf(t, h, out.Site)
	if err := h.RenameNode(ctx, ada, def.ID, domain.KindProject, "Mine"); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("rename default: %v", err)
	}
	for _, recursive := range []bool{false, true} {
		if err := h.DeleteNode(ctx, ada, def.ID, domain.KindProject, recursive); !errors.Is(err, domain.ErrConflict) {
			t.Fatalf("delete default recursive=%v: %v", recursive, err)
		}
	}
	if n, err := h.Meta.Node(ctx, def.ID); err != nil || n.Name != "Default" || n.State != domain.StateLive {
		t.Fatalf("default after refused changes: %+v %v", n, err)
	}
}

func TestDeleteTree(t *testing.T) {
	h, spy, ada, _ := treeSetup(t)
	ctx := context.Background()
	work := mustProject(t, h, ada, "Work")
	docs := mustFolder(t, h, ada, work.ID, "", "Docs")
	inner := mustFolder(t, h, ada, work.ID, docs.ID, "Inner")
	s1, err := h.Publish(ctx, ada, PublishIn{Folder: inner.ID, Visibility: domain.VisOwner, Files: html()})
	if err != nil {
		t.Fatal(err)
	}
	s2, err := h.Publish(ctx, ada, PublishIn{Project: work.ID, Files: html()})
	if err != nil {
		t.Fatal(err)
	}
	empty := mustFolder(t, h, ada, work.ID, "", "Empty")

	if err := h.DeleteNode(ctx, ada, docs.ID, domain.KindFolder, false); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("non-recursive delete of non-empty folder: %v", err)
	}
	if err := h.DeleteNode(ctx, ada, empty.ID, domain.KindFolder, false); err != nil {
		t.Fatalf("delete empty folder: %v", err)
	}

	// S3 fails mid-delete: everything stays, marked deleting, and writes stop.
	spy.failDelete = true
	if err := h.DeleteNode(ctx, ada, work.ID, domain.KindProject, true); err == nil {
		t.Fatal("delete succeeded with S3 down")
	}
	if n, err := h.Meta.Node(ctx, domain.NodeID(s1.Site)); err != nil || n.State != domain.StateDeleting {
		t.Fatalf("artifact after failed delete: %+v %v", n, err)
	}
	if _, err := h.Publish(ctx, ada, PublishIn{Site: s1.Site, Files: html()}); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("publish to deleting artifact: %v", err)
	}
	if _, err := h.Publish(ctx, ada, PublishIn{Folder: docs.ID, Files: html()}); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("publish into deleting folder: %v", err)
	}
	if _, err := h.CreateFolder(ctx, ada, work.ID, "", "late", Sharing{}); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("folder in deleting project: %v", err)
	}
	if err := h.SetPassword(ctx, ada, s1.Site, "correct horse battery"); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("password on deleting artifact: %v", err)
	}
	if _, _, err := h.CreateLink(ctx, ada, s1.Site, "x", ""); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("link on deleting artifact: %v", err)
	}

	// A retry without recursive resumes the delete that already started.
	spy.failDelete = false
	if err := h.DeleteNode(ctx, ada, work.ID, domain.KindProject, false); err != nil {
		t.Fatalf("resume: %v", err)
	}
	for _, id := range []domain.NodeID{work.ID, docs.ID, inner.ID, domain.NodeID(s1.Site), domain.NodeID(s2.Site)} {
		if _, err := h.Meta.Node(ctx, id); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("node %s after delete: %v", id, err)
		}
	}
	for _, s := range []PublishOut{s1, s2} {
		if _, err := h.Meta.Site(ctx, s.Site); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("site %s after delete: %v", s.Site, err)
		}
		if _, _, err := h.Blob.Get(ctx, objectKey(s.Site, s.Version, "index.html")); !errors.Is(err, blob.ErrNotFound) {
			t.Fatalf("object of %s after delete: %v", s.Site, err)
		}
	}
}

func TestAdminDeleteSiteLeavesProject(t *testing.T) {
	h, _, ada, _ := treeSetup(t)
	ctx := context.Background()
	out, err := h.Publish(ctx, ada, PublishIn{Files: html()})
	if err != nil {
		t.Fatal(err)
	}
	def := parentOf(t, h, out.Site)
	if err := h.DeleteSite(ctx, out.Site); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Meta.Node(ctx, domain.NodeID(out.Site)); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("artifact node after site delete: %v", err)
	}
	// V8: an empty project other than the default still blocks deleting its owner.
	extra := mustProject(t, h, ada, "Extra")
	if err := h.Meta.DeleteUser(ctx, ada.User); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("delete user owning an empty project: %v", err)
	}
	if err := h.DeleteNode(ctx, ada, extra.ID, domain.KindProject, false); err != nil {
		t.Fatal(err)
	}
	// The empty default project goes with its user.
	if err := h.Meta.DeleteUser(ctx, ada.User); err != nil {
		t.Fatalf("delete user with an empty default project: %v", err)
	}
	if _, err := h.Meta.Node(ctx, def.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("default project after user delete: %v", err)
	}
}

func TestAdminDeleteUserKeepsNonEmptyDefault(t *testing.T) {
	h, _, ada, bob := treeSetup(t)
	ctx := context.Background()
	out, err := h.Publish(ctx, ada, PublishIn{Files: html()})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Meta.DeleteUser(ctx, ada.User); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("delete user with a non-empty default: %v", err)
	}
	if _, err := h.Meta.Node(ctx, parentOf(t, h, out.Site).ID); err != nil {
		t.Fatalf("default project after refused delete: %v", err)
	}
	// An empty default does not excuse another project.
	if _, err := h.Publish(ctx, bob, PublishIn{Files: html()}); err != nil {
		t.Fatal(err)
	}
	mustProject(t, h, bob, "Work")
	if err := h.Meta.DeleteUser(ctx, bob.User); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("delete user with another project: %v", err)
	}
}

// V13: a delete that stopped partway is finished by the reconciler, from
// the top of each subtree left deleting, and nothing live is touched.
func TestReconcileFinishesDeletes(t *testing.T) {
	h, spy, ada, _ := treeSetup(t)
	ctx := context.Background()
	work := mustProject(t, h, ada, "Work")
	docs := mustFolder(t, h, ada, work.ID, "", "Docs")
	inFolder, err := h.Publish(ctx, ada, PublishIn{Folder: docs.ID, Files: html()})
	if err != nil {
		t.Fatal(err)
	}
	alone, err := h.Publish(ctx, ada, PublishIn{Files: html()})
	if err != nil {
		t.Fatal(err)
	}
	kept, err := h.Publish(ctx, ada, PublishIn{Files: html()})
	if err != nil {
		t.Fatal(err)
	}

	spy.failDelete = true
	if err := h.DeleteNode(ctx, ada, work.ID, domain.KindProject, true); err == nil {
		t.Fatal("project delete succeeded with S3 down")
	}
	if err := h.DeleteArtifact(ctx, ada, alone.Site); err == nil {
		t.Fatal("artifact delete succeeded with S3 down")
	}
	if err := h.Reconcile(ctx); err == nil {
		t.Fatal("reconcile reported no error with S3 down")
	}
	spy.failDelete = false
	if err := h.Reconcile(ctx); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	for _, id := range []domain.NodeID{work.ID, docs.ID, domain.NodeID(inFolder.Site), domain.NodeID(alone.Site)} {
		if _, err := h.Meta.Node(ctx, id); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("node %s after reconcile: %v", id, err)
		}
	}
	for _, s := range []PublishOut{inFolder, alone} {
		if _, err := h.Meta.Site(ctx, s.Site); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("site %s after reconcile: %v", s.Site, err)
		}
		if _, _, err := h.Blob.Get(ctx, objectKey(s.Site, s.Version, "index.html")); !errors.Is(err, blob.ErrNotFound) {
			t.Fatalf("object of %s after reconcile: %v", s.Site, err)
		}
	}
	if n, err := h.Meta.Node(ctx, domain.NodeID(kept.Site)); err != nil || n.State != domain.StateLive {
		t.Fatalf("live sibling after reconcile: %+v %v", n, err)
	}
	if _, _, err := h.Blob.Get(ctx, objectKey(kept.Site, kept.Version, "index.html")); err != nil {
		t.Fatalf("live sibling's files: %v", err)
	}
}

// V22, V7: one artifact is deleted by its project's owner, any member of
// the owning team, or admin. Others cannot find it or may not write it.
func TestDeleteArtifactRights(t *testing.T) {
	h, _, ada, bob := treeSetup(t)
	ctx := context.Background()
	for _, u := range []domain.UserID{"carol"} {
		if err := h.Meta.CreateUser(ctx, u, string(u), []byte(u)); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.Meta.CreateTeam(ctx, "t", "t"); err != nil {
		t.Fatal(err)
	}
	if err := h.Meta.CreateTeam(ctx, "s", "s"); err != nil {
		t.Fatal(err)
	}
	ada.Teams = []domain.TeamID{"t"}
	bob.Teams = []domain.TeamID{"t"}
	carol := domain.Principal{User: "carol", Teams: []domain.TeamID{"s"}}
	ops, err := h.CreateProject(ctx, ada, "Ops", "t", Sharing{})
	if err != nil {
		t.Fatal(err)
	}
	publish := func() domain.SiteID {
		out, err := h.Publish(ctx, ada, PublishIn{Project: ops.ID, Visibility: domain.VisTeam, Team: "s", Files: html()})
		if err != nil {
			t.Fatal(err)
		}
		return out.Site
	}
	site := publish()
	stranger := domain.Principal{User: "user2"}
	if err := h.DeleteArtifact(ctx, stranger, site); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("stranger: %v", err)
	}
	if err := h.DeleteArtifact(ctx, carol, site); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("sharing-team member: %v", err)
	}
	if err := h.DeleteArtifact(ctx, ada, "missing"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing site: %v", err)
	}
	for _, who := range []domain.Principal{bob, {Admin: true}} {
		if err := h.DeleteArtifact(ctx, who, site); err != nil {
			t.Fatalf("%+v: %v", who, err)
		}
		if _, err := h.Meta.Site(ctx, site); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("site after delete by %+v: %v", who, err)
		}
		site = publish()
	}
	if err := h.DeleteArtifact(ctx, ada, domain.SiteID(ops.ID)); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("project id as a site: %v", err)
	}
}
