package cli

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/noomz/artifact-host/internal/blob"
	"github.com/noomz/artifact-host/internal/domain"
	"github.com/noomz/artifact-host/internal/httpapi"
	"github.com/noomz/artifact-host/internal/meta"
	"github.com/noomz/artifact-host/internal/sites"
)

func TestTagCommand(t *testing.T) {
	db, err := meta.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	for _, u := range []string{"alice", "bob"} {
		if err := db.CreateUser(ctx, domain.UserID(u), u, httpapi.TokenHash(u+"-token")); err != nil {
			t.Fatal(err)
		}
	}
	server := httpapi.New(sites.New(db, testDataDB(t), blob.NewMemory()), "admin", "")
	ts := httptest.NewServer(server.Handler())
	defer ts.Close()
	t.Setenv("ARTIFACT_HOST_URL", ts.URL)
	t.Setenv("ARTIFACT_HOST_TOKEN", "alice-token")
	dir := t.TempDir()
	const report = "docs/รายงาน:1.html"
	for _, p := range []string{"index.html", report} {
		if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(p)), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, p), []byte("hi"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	out, code := captureStdout(t, func() int { return Main([]string{"publish", dir}) })
	var pub struct{ ID string }
	if code != 0 || json.Unmarshal([]byte(out), &pub) != nil {
		t.Fatalf("publish exit %d: %s", code, out)
	}

	tags := func(args ...string) []domain.Tag {
		t.Helper()
		out, code := captureStdout(t, func() int { return Main(append([]string{"tag"}, args...)) })
		var v struct{ Tags []domain.Tag }
		if code != 0 || json.Unmarshal([]byte(out), &v) != nil {
			t.Fatalf("tag %v exit %d: %s", args, code, out)
		}
		return v.Tags
	}
	if got := tags("add", pub.ID, "Draft", "Q3", "."); !reflect.DeepEqual(got, []domain.Tag{".", "draft", "q3"}) {
		t.Fatalf("node tags %v", got)
	}
	if got := tags("rm", pub.ID, "draft", "."); !reflect.DeepEqual(got, []domain.Tag{"q3"}) {
		t.Fatalf("after rm %v", got)
	}
	if got := tags("add", pub.ID, "--path", report, "Report"); !reflect.DeepEqual(got, []domain.Tag{"report"}) {
		t.Fatalf("file tags %v", got)
	}
	nodes, files, err := db.Tags(ctx, []domain.NodeID{domain.NodeID(pub.ID)})
	if err != nil || !reflect.DeepEqual(nodes[domain.NodeID(pub.ID)], []domain.Tag{"q3"}) || !reflect.DeepEqual(files[domain.SiteID(pub.ID)], map[string][]domain.Tag{report: {"report"}}) {
		t.Fatalf("stored %v %v %v", nodes, files, err)
	}

	for _, tc := range []struct {
		args []string
		want int
	}{
		{[]string{"tag"}, 2},
		{[]string{"tag", "set", pub.ID, "x"}, 2},
		{[]string{"tag", "add", pub.ID}, 2},
		{[]string{"tag", "add", pub.ID, "--path", "missing.html", "x"}, 1},
		{[]string{"tag", "add", pub.ID, "a/b"}, 1},
		{[]string{"tag", "add", pub.ID, "--token", "bob-token", "x"}, 1},
	} {
		if code := Main(tc.args); code != tc.want {
			t.Errorf("%v exit %d, want %d", tc.args, code, tc.want)
		}
	}
}
