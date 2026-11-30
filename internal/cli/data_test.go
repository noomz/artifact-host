package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noomz/artifact-host/internal/blob"
	"github.com/noomz/artifact-host/internal/domain"
	"github.com/noomz/artifact-host/internal/httpapi"
	"github.com/noomz/artifact-host/internal/meta"
	"github.com/noomz/artifact-host/internal/sites"
)

// I.cli end to end against a real handler: publish --data on, status,
// export past one page, clear one collection then all, off.
func TestDataCommand(t *testing.T) {
	db, err := meta.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	if err := db.CreateUser(ctx, "ada", "ada", httpapi.TokenHash("ada-token")); err != nil {
		t.Fatal(err)
	}
	h := sites.New(db, testDataDB(t), blob.NewMemory())
	ts := httptest.NewServer(httpapi.New(h, "admin", "").Handler())
	defer ts.Close()
	t.Setenv("ARTIFACT_HOST_URL", ts.URL)
	t.Setenv("ARTIFACT_HOST_TOKEN", "ada-token")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}

	if code := Main([]string{"publish", "--data", "maybe", dir}); code != 2 {
		t.Fatalf("publish --data maybe exit %d", code)
	}
	out, code := captureStdout(t, func() int { return Main([]string{"publish", "--visibility", "owner", "--data", "on", dir}) })
	var pub struct{ ID string }
	if err := json.Unmarshal([]byte(out), &pub); err != nil || code != 0 {
		t.Fatalf("publish: exit %d %q", code, out)
	}
	site := domain.SiteID(pub.ID)
	n := 2*domain.ListPageSize + 1
	for i := range n {
		put(t, h, site, "lines", fmt.Sprintf("l%04d", i), fmt.Sprint(i))
	}
	put(t, h, site, "notes", "a", `{"text":"hello"}`)

	status := func() (s struct {
		Data        string
		Docs        int64
		Collections []struct{ Name string }
	}) {
		t.Helper()
		out, code := captureStdout(t, func() int { return Main([]string{"data", "status", pub.ID}) })
		if err := json.Unmarshal([]byte(out), &s); err != nil || code != 0 {
			t.Fatalf("status: exit %d %q", code, out)
		}
		return s
	}
	if s := status(); s.Data != "on" || s.Docs != int64(n+1) || len(s.Collections) != 2 {
		t.Fatalf("status %+v", s)
	}
	out, code = captureStdout(t, func() int { return Main([]string{"data", "export", pub.ID}) })
	if lines := strings.Split(strings.TrimSpace(out), "\n"); code != 0 || len(lines) != n+1 || !strings.Contains(lines[n], `"body":{"text":"hello"}`) {
		t.Fatalf("export: exit %d, %d lines, last %q", code, len(lines), lines[len(lines)-1])
	}
	out, code = captureStdout(t, func() int { return Main([]string{"data", "export", pub.ID, "--collection", "notes"}) })
	if code != 0 || strings.Count(out, "\n") != 1 || !strings.Contains(out, `"id":"a"`) {
		t.Fatalf("export notes: exit %d %q", code, out)
	}
	if _, code := captureStdout(t, func() int { return Main([]string{"data", "clear", pub.ID, "--collection", "lines"}) }); code != 0 {
		t.Fatalf("clear lines exit %d", code)
	}
	if s := status(); s.Docs != 1 || len(s.Collections) != 1 || s.Collections[0].Name != "notes" {
		t.Fatalf("after clear lines %+v", s)
	}
	if _, code := captureStdout(t, func() int { return Main([]string{"data", "clear", pub.ID}) }); code != 0 {
		t.Fatalf("clear exit %d", code)
	}
	if code := Main([]string{"data", "off", pub.ID}); code != 0 {
		t.Fatalf("off exit %d", code)
	}
	if s := status(); s.Data != "off" || s.Docs != 0 {
		t.Fatalf("after off %+v", s)
	}
	for _, args := range [][]string{{"data"}, {"data", "status"}, {"data", "wipe", pub.ID}, {"data", "on", pub.ID, "--collection", "x"}, {"data", "status", "a", "b"}} {
		if code := Main(args); code != 2 {
			t.Errorf("%v exit %d, want 2", args, code)
		}
	}
	t.Setenv("ARTIFACT_HOST_TOKEN", "nobody")
	if code := Main([]string{"data", "export", pub.ID}); code != 1 {
		t.Fatalf("export with a bad token exit %d, want 1", code)
	}
}

func put(t *testing.T, h *sites.Host, site domain.SiteID, c, id, b string) {
	t.Helper()
	coll, err := domain.ParseCollection(c)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := domain.ParseDocID(id)
	if err != nil {
		t.Fatal(err)
	}
	body, err := domain.ParseDocBody([]byte(b))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.PutDoc(context.Background(), site, coll, doc, domain.ExpectAbsent(), body); err != nil {
		t.Fatal(err)
	}
}

// An export the server cuts off exits 1, after writing what arrived.
func TestDataExportCutOff(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1000")
		w.WriteHeader(http.StatusOK)
		bw := bufio.NewWriter(w)
		fmt.Fprintln(bw, `{"collection":"a","id":"1","rev":"r","body":1}`)
		bw.Flush()
	}))
	defer ts.Close()
	t.Setenv("ARTIFACT_HOST_URL", ts.URL)
	t.Setenv("ARTIFACT_HOST_TOKEN", "t")
	out, code := captureStdout(t, func() int { return Main([]string{"data", "export", "s"}) })
	if code != 1 || !strings.Contains(out, `"id":"1"`) {
		t.Fatalf("cut-off export: exit %d %q", code, out)
	}
}
