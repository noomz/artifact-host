package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/noomz/artifact-host/internal/blob"
	"github.com/noomz/artifact-host/internal/domain"
	"github.com/noomz/artifact-host/internal/meta"
	"github.com/noomz/artifact-host/internal/sites"
)

// TestDataWritersVsServeLatency is PLAN D3's perf check: /s/ read latency
// with data writers running against without. Both DBs are files on disk.
// Writers put 1 KiB docs as fast as they can, each on its own site with its
// own grant session, with the rate gate off (the worst case: many sites,
// each writing) and on (V8 caps). Data readers do the same access reads on
// the main DB with no data-DB write, to tell which DB the readers queue on.
// Run with AH_DATA_PERF=1.
func TestDataWritersVsServeLatency(t *testing.T) {
	if os.Getenv("AH_DATA_PERF") == "" {
		t.Skip("set AH_DATA_PERF=1")
	}
	ctx := context.Background()
	dir := t.TempDir()
	db, err := meta.Open(filepath.Join(dir, "ah.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	data, err := meta.OpenData(filepath.Join(dir, "site-data.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer data.Close()
	if err := db.CreateUser(ctx, "owner", "owner", TokenHash("owner-token")); err != nil {
		t.Fatal(err)
	}
	srv := New(sites.New(db, data, blob.NewMemory()), "admintok", "https://artifacts.test")
	srv.ContentDomain = contentZone
	h := srv.Handler()
	owner := domain.Principal{User: "owner"}
	publish := func() domain.SiteID {
		out, err := srv.Host.Publish(ctx, owner, sites.PublishIn{Visibility: domain.VisOwner, Files: []domain.File{{Path: "index.html", Body: []byte(strings.Repeat("p", 4096))}}})
		if err != nil {
			t.Fatal(err)
		}
		return out.Site
	}
	limit := int64(1 << 40)
	if _, err := srv.Host.SetQuota(ctx, domain.Principal{Admin: true}, domain.UserOwner("owner"), &limit); err != nil {
		t.Fatal(err)
	}
	page := publish()
	const writers = 4
	type writer struct {
		site   domain.SiteID
		cookie string
	}
	ws := make([]writer, writers)
	for i := range ws {
		site := publish()
		pw := domain.PasswordID(sites.NewID())
		if err := db.SetSitePassword(ctx, domain.SitePassword{ID: pw, Site: site, Hash: testArgon}); err != nil {
			t.Fatal(err)
		}
		if err := db.SetSiteData(ctx, site, true); err != nil {
			t.Fatal(err)
		}
		raw := sites.NewID()
		if err := db.CreateGrantSession(ctx, domain.GrantSession{Site: site, Password: pw, ExpiresAt: time.Now().Add(time.Hour)}, TokenHash(raw), time.Now()); err != nil {
			t.Fatal(err)
		}
		ws[i] = writer{site, raw}
	}
	body := `"` + strings.Repeat("d", 1022) + `"`

	read := func() time.Duration {
		r := httptest.NewRequest(http.MethodGet, "/s/"+string(page)+"/", nil)
		r.Header.Set("Authorization", "Bearer owner-token")
		w := httptest.NewRecorder()
		start := time.Now()
		h.ServeHTTP(w, r)
		d := time.Since(start)
		if w.Code != http.StatusOK {
			t.Fatalf("/s/ read: %d %s", w.Code, w.Body)
		}
		return d
	}
	round := 0
	run := func(name string, method string, gated bool) {
		writing := method != ""
		round++
		srv.dataGate = newDataGate()
		if !gated {
			var mu sync.Mutex
			at := time.Now()
			srv.dataGate.now = func() time.Time { mu.Lock(); defer mu.Unlock(); at = at.Add(time.Minute); return at }
		}
		stop := make(chan struct{})
		var wg sync.WaitGroup
		var writes, refused atomic.Int64
		if writing {
			for i, wr := range ws {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for n := 0; ; n++ {
						select {
						case <-stop:
							return
						default:
						}
						path := fmt.Sprintf("/__ah/data/notes/r%d-%d-%d", round, i, n)
						if method == http.MethodGet {
							path = "/__ah/data/notes"
						}
						r := httptest.NewRequest(method, path, strings.NewReader(body))
						r.Host = hostOf(wr.site)
						r.AddCookie(&http.Cookie{Name: cookieGrant, Value: wr.cookie})
						r.Header.Set("X-AH-Data", "1")
						r.Header.Set("Origin", "https://"+hostOf(wr.site))
						r.Header.Set("Content-Type", "application/json")
						r.Header.Set("If-None-Match", "*")
						w := httptest.NewRecorder()
						h.ServeHTTP(w, r)
						switch w.Code {
						case http.StatusCreated, http.StatusOK:
							writes.Add(1)
						case http.StatusTooManyRequests:
							refused.Add(1)
							time.Sleep(50 * time.Millisecond)
						default:
							t.Errorf("write: %d %s", w.Code, w.Body)
							return
						}
					}
				}()
			}
			time.Sleep(200 * time.Millisecond)
		}
		var lat []time.Duration
		start := time.Now()
		for time.Since(start) < 3*time.Second {
			lat = append(lat, read())
		}
		elapsed := time.Since(start)
		n := len(lat)
		close(stop)
		wg.Wait()
		slices.Sort(lat)
		q := func(p float64) time.Duration { return lat[int(p*float64(n-1))] }
		t.Logf("%-24s n=%d p50=%v p95=%v p99=%v max=%v; data requests %d (%.0f/s), 429s %d",
			name, n, q(0.50), q(0.95), q(0.99), lat[n-1], writes.Load(), float64(writes.Load())/elapsed.Seconds(), refused.Load())
	}
	read() // warm
	run("no writers", "", false)
	run("4 writers, ungated", http.MethodPut, false)
	run("4 writers, V8 gate", http.MethodPut, true)
	run("4 data readers, ungated", http.MethodGet, false)
	run("no writers again", "", false)
}
