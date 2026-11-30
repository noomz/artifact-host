package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/noomz/artifact-host/internal/blob"
	"github.com/noomz/artifact-host/internal/domain"
	"github.com/noomz/artifact-host/internal/meta"
	"github.com/noomz/artifact-host/internal/sites"
)

// BenchmarkServeChain reads /s/ on an artifact under a project and 8 nested
// folders (the deepest tree allowed), as the owner with a bearer token and as
// an anonymous viewer of a public artifact with no content domain. It reports
// the median request time as p50-ns.
func BenchmarkServeChain(b *testing.B) {
	db, err := meta.Open(filepath.Join(b.TempDir(), "bench.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = db.Close() })
	if err := db.CreateUser(context.Background(), "owner", "owner", TokenHash("owner-token")); err != nil {
		b.Fatal(err)
	}
	h := New(sites.New(db, testDataDB(b), blob.NewMemory()), "admintok", "http://bench").Handler()
	call := func(method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
		var r *http.Request
		if body == "" {
			r = httptest.NewRequest(method, path, nil)
		} else {
			r = httptest.NewRequest(method, path, bytes.NewBufferString(body))
		}
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	auth := map[string]string{"Authorization": "Bearer owner-token"}
	id := func(w *httptest.ResponseRecorder) string {
		var out struct {
			ID string `json:"id"`
		}
		if w.Code/100 != 2 || json.Unmarshal(w.Body.Bytes(), &out) != nil || out.ID == "" {
			b.Fatalf("setup: %d %s", w.Code, w.Body)
		}
		return out.ID
	}
	project := id(call(http.MethodPost, "/v1/projects", `{"name":"bench"}`, auth))
	parent := ""
	for i := 0; i < domain.MaxFolderDepth; i++ {
		body := `{"name":"f"}`
		if parent != "" {
			body = `{"name":"f","parent_id":"` + parent + `"}`
		}
		parent = id(call(http.MethodPost, "/v1/projects/"+project+"/folders", body, auth))
	}
	publish := func(vis string) string {
		r := httptest.NewRequest(http.MethodPost, "/v1/sites", benchTar(b))
		r.Header.Set("Authorization", "Bearer owner-token")
		r.Header.Set("Visibility", vis)
		r.Header.Set("Folder-Id", parent)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return id(w)
	}
	for _, tc := range []struct {
		name    string
		vis     string
		headers map[string]string
	}{
		{"bearer-owner", "owner", auth},
		{"anon-public", "public", nil},
	} {
		site := publish(tc.vis)
		b.Run(tc.name, func(b *testing.B) {
			times := make([]time.Duration, 0, b.N)
			for i := 0; i < b.N; i++ {
				start := time.Now()
				w := call(http.MethodGet, "/s/"+site+"/", "", tc.headers)
				times = append(times, time.Since(start))
				if w.Code != http.StatusOK {
					b.Fatalf("read: %d %s", w.Code, w.Body)
				}
			}
			sort.Slice(times, func(i, j int) bool { return times[i] < times[j] })
			b.ReportMetric(float64(times[len(times)/2].Nanoseconds()), "p50-ns")
		})
	}
}

func benchTar(b *testing.B) *bytes.Buffer {
	t := &testing.T{}
	buf := tarBody(t, map[string]string{"index.html": "<h1>bench</h1>"})
	if t.Failed() {
		b.Fatal("tar")
	}
	return buf
}
