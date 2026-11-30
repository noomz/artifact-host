package cli

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/noomz/artifact-host/internal/blob"
	"github.com/noomz/artifact-host/internal/domain"
	"github.com/noomz/artifact-host/internal/httpapi"
	"github.com/noomz/artifact-host/internal/meta"
	"github.com/noomz/artifact-host/internal/sites"
)

func TestTreeCommands(t *testing.T) {
	db, err := meta.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	if err := db.CreateUser(ctx, "alice", "Alice", httpapi.TokenHash("token")); err != nil {
		t.Fatal(err)
	}
	server := httpapi.New(sites.New(db, testDataDB(t), blob.NewMemory()), "admin", "")
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()
	server.BaseURL = ts.URL
	t.Setenv("ARTIFACT_HOST_URL", ts.URL)
	t.Setenv("ARTIFACT_HOST_TOKEN", "token")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("hello"), 0600); err != nil {
		t.Fatal(err)
	}
	id := func(args ...string) string {
		t.Helper()
		out, code := captureStdout(t, func() int { return Main(args) })
		if code != 0 {
			t.Fatalf("%v exit %d", args, code)
		}
		var v struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal([]byte(out), &v); err != nil {
			t.Fatalf("%v output %q", args, out)
		}
		return v.ID
	}
	parent := func(node string) domain.NodeID {
		t.Helper()
		n, err := db.Node(ctx, domain.NodeID(node))
		if err != nil {
			t.Fatal(err)
		}
		return n.Parent
	}

	if err := db.CreateTeam(ctx, "t1", "Ops"); err != nil {
		t.Fatal(err)
	}
	if err := db.AddMember(ctx, "t1", "alice"); err != nil {
		t.Fatal(err)
	}
	shared := id("project", "create", "Shared", "--team", "t1", "--visibility", "owner")
	if n, err := db.Node(ctx, domain.NodeID(shared)); err != nil || n.Owner != domain.TeamOwner("t1") || n.Visibility != domain.VisOwner {
		t.Fatalf("team project %+v %v", n, err)
	}
	if code := Main([]string{"project", "create", "Theirs", "--team", "not-mine"}); code != 1 {
		t.Fatalf("project for a team alice is not in: exit %d, want 1", code)
	}
	project := id("project", "create", "Work")
	docs := id("folder", "create", project, "Docs")
	sub := id("folder", "create", project, "Sub", "--parent", docs)
	site := id("publish", "--project", project, "--folder", docs, "--no-thumbnail", dir)
	if p := parent(site); p != domain.NodeID(docs) {
		t.Fatalf("published into %s, want %s", p, docs)
	}
	if n, _ := db.Node(ctx, domain.NodeID(site)); n.Thumbnails != domain.ThumbsOff {
		t.Fatalf("thumbnails %q", n.Thumbnails)
	}
	if code := Main([]string{"publish", "--thumbnail", "--no-thumbnail", dir}); code != 2 {
		t.Fatalf("both thumbnail flags exit %d", code)
	}
	if code := Main([]string{"move", site, "--to", project}); code != 0 {
		t.Fatalf("move site exit %d", code)
	}
	if p := parent(site); p != domain.NodeID(project) {
		t.Fatalf("site moved to %s", p)
	}
	if code := Main([]string{"move", sub, "--to", project}); code != 0 {
		t.Fatalf("move folder exit %d", code)
	}
	if p := parent(sub); p != domain.NodeID(project) {
		t.Fatalf("folder moved to %s", p)
	}
	if code := Main([]string{"move", "nope", "--to", project}); code != 1 {
		t.Fatalf("move unknown exit %d", code)
	}
	if code := Main([]string{"move", site}); code != 2 {
		t.Fatalf("move without --to exit %d", code)
	}
	if code := Main([]string{"project", "rename", project, "Work 2"}); code != 0 {
		t.Fatalf("rename exit %d", code)
	}
	out, code := captureStdout(t, func() int { return Main([]string{"project", "list"}) })
	var trees []struct {
		Name     string            `json:"name"`
		Children []json.RawMessage `json:"children"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &trees) != nil || len(trees) != 2 || trees[0].Name != "Shared" || trees[1].Name != "Work 2" || len(trees[1].Children) != 3 {
		t.Fatalf("project list exit %d: %s", code, out)
	}
	if code := Main([]string{"project", "delete", project}); code != 1 {
		t.Fatalf("delete non-empty exit %d", code)
	}
	if code := Main([]string{"project", "delete", project, "--recursive"}); code != 0 {
		t.Fatalf("delete --recursive exit %d", code)
	}
	if _, err := db.Site(ctx, domain.SiteID(site)); err == nil {
		t.Fatal("site survived recursive project delete")
	}
}
