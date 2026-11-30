package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/noomz/artifact-host/internal/blob"
	"github.com/noomz/artifact-host/internal/domain"
	"github.com/noomz/artifact-host/internal/httpapi"
	"github.com/noomz/artifact-host/internal/meta"
	"github.com/noomz/artifact-host/internal/sites"
)

// ah search follows cursors to the end and ah list stays one full array,
// both past 200 results; every item shows once.
func TestSearchAndListPastOnePage(t *testing.T) {
	db, err := meta.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	if err := db.CreateUser(ctx, "alice", "alice", httpapi.TokenHash("alice-token")); err != nil {
		t.Fatal(err)
	}
	host := sites.New(db, testDataDB(t), blob.NewMemory())
	const n = 205
	for i := range n {
		name := fmt.Sprintf("page %03d", i)
		_, err := host.Publish(ctx, domain.Principal{User: "alice"}, sites.PublishIn{
			Name: &name, Visibility: domain.VisOwner,
			Files: []domain.File{{Path: "index.html", Body: []byte("a")}, {Path: "b.css", Body: []byte("b")}},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	ts := httptest.NewServer(httpapi.New(host, "admin", "").Handler())
	defer ts.Close()
	t.Setenv("ARTIFACT_HOST_URL", ts.URL)
	t.Setenv("ARTIFACT_HOST_TOKEN", "alice-token")

	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/search", nil)
	req.Header.Set("Authorization", "Bearer alice-token")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var first struct {
		Items      []json.RawMessage
		NextCursor string `json:"next_cursor"`
	}
	err = json.NewDecoder(res.Body).Decode(&first)
	res.Body.Close()
	if err != nil || len(first.Items) != sites.SearchPage || first.NextCursor == "" {
		t.Fatalf("first page %d items, cursor %q, %v", len(first.Items), first.NextCursor, err)
	}

	count := func(args ...string) map[string]int {
		t.Helper()
		out, code := captureStdout(t, func() int { return Main(args) })
		var rows []struct {
			ID       string
			FilePath string `json:"file_path"`
		}
		if code != 0 || json.Unmarshal([]byte(out), &rows) != nil {
			t.Fatalf("%v exit %d: %.300s", args, code, out)
		}
		seen := map[string]int{}
		for _, r := range rows {
			seen[r.ID+" "+r.FilePath]++
		}
		for k, v := range seen {
			if v != 1 {
				t.Fatalf("%v shows %q %d times", args, k, v)
			}
		}
		seen["total"] = len(rows)
		return seen
	}
	if got := count("search")["total"]; got != 1+n*3 {
		t.Fatalf("ah search printed %d items, want %d", got, 1+n*3)
	}
	if got := count("search", "--kind", "file", "CSS")["total"]; got != n {
		t.Fatalf("ah search --kind file CSS printed %d, want %d", got, n)
	}
	if got := count("list")["total"]; got != n {
		t.Fatalf("ah list printed %d sites, want %d", got, n)
	}
	if code := Main([]string{"search", "a", "b"}); code != 2 {
		t.Fatalf("two texts exit %d", code)
	}
	if code := Main([]string{"search", "--kind", "site"}); code != 1 {
		t.Fatalf("bad kind exit %d", code)
	}
}

// ah search waits out a 429 between pages for Retry-After and keeps every
// item once.
func TestSearchWaitsOutRateLimit(t *testing.T) {
	calls := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		switch calls {
		case 1:
			fmt.Fprint(w, `{"items":[{"id":"a"}],"next_cursor":"c1"}`)
		case 2:
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(http.StatusTooManyRequests)
		case 3:
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			if r.URL.Query().Get("cursor") != "c1" {
				t.Errorf("retry lost the cursor: %s", r.URL.RawQuery)
			}
			fmt.Fprint(w, `{"items":[{"id":"b"}]}`)
		}
	}))
	defer ts.Close()
	var waits []time.Duration
	old := searchWait
	searchWait = func(d time.Duration) { waits = append(waits, d) }
	defer func() { searchWait = old }()
	t.Setenv("ARTIFACT_HOST_URL", ts.URL)
	t.Setenv("ARTIFACT_HOST_TOKEN", "tok")
	out, code := captureStdout(t, func() int { return cmdSearch(nil) })
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	if out != `[{"id":"a"},{"id":"b"}]`+"\n" {
		t.Fatalf("output %q", out)
	}
	if fmt.Sprint(waits) != "[2s 1s]" {
		t.Fatalf("waits %v, want [2s 1s]", waits)
	}
}
