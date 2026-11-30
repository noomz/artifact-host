package httpapi

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/noomz/artifact-host/internal/domain"
	"github.com/noomz/artifact-host/internal/sites"
)

// dataFixture is a password-protected site with data on and one password
// session, cookie.
type dataFixture struct {
	*contentFixture
	site     domain.SiteID
	password domain.PasswordID
	cookie   string
}

func newDataFixture(t *testing.T) *dataFixture {
	t.Helper()
	f := newContentFixture(t)
	d := &dataFixture{contentFixture: f, site: f.site()}
	d.password = f.password(d.site)
	d.dataOn(d.site, true)
	d.cookie = f.session(domain.GrantSession{Site: d.site, Password: d.password})
	return d
}

func (d *dataFixture) dataOn(site domain.SiteID, on bool) {
	d.t.Helper()
	if err := d.db.SetSiteData(context.Background(), site, on); err != nil {
		d.t.Fatal(err)
	}
}

// unlimited lets every request through the rate gate, for tests of other
// rules that make many requests.
func (d *dataFixture) unlimited() {
	var mu sync.Mutex
	at := time.Now()
	d.srv.dataGate.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		at = at.Add(time.Minute)
		return at
	}
}

func origin(site domain.SiteID) string { return "https://" + hostOf(site) }

// dataReq is a data request from a page on site. Headers default to what a
// same-origin fetch sends; a header set to "" is left out.
type dataReq struct {
	method  string
	site    domain.SiteID
	path    string
	cookie  string
	body    string
	headers map[string]string
}

func (d *dataFixture) req(q dataReq) *httptest.ResponseRecorder {
	d.t.Helper()
	if q.method == "" {
		q.method = http.MethodGet
	}
	if q.site == "" {
		q.site = d.site
	}
	r := httptest.NewRequest(q.method, "/__ah/data/"+q.path, strings.NewReader(q.body))
	r.Host = hostOf(q.site)
	if q.cookie != "" {
		r.AddCookie(&http.Cookie{Name: cookieGrant, Value: q.cookie})
	}
	h := map[string]string{"X-AH-Data": "1"}
	if q.method != http.MethodGet && q.method != http.MethodHead {
		h["Origin"] = origin(q.site)
		h["Content-Type"] = "application/json"
	}
	for k, v := range q.headers {
		h[k] = v
	}
	for k, v := range h {
		if v != "" {
			r.Header.Set(k, v)
		}
	}
	w := httptest.NewRecorder()
	d.handler.ServeHTTP(w, r)
	return w
}

// get, put, and del are the owner session's requests on its site.
func (d *dataFixture) get(path string) *httptest.ResponseRecorder {
	return d.req(dataReq{path: path, cookie: d.cookie})
}

func (d *dataFixture) create(path, body string) *httptest.ResponseRecorder {
	return d.req(dataReq{method: http.MethodPut, path: path, cookie: d.cookie, body: body, headers: map[string]string{"If-None-Match": "*"}})
}

func (d *dataFixture) replace(path, rev, body string) *httptest.ResponseRecorder {
	return d.req(dataReq{method: http.MethodPut, path: path, cookie: d.cookie, body: body, headers: map[string]string{"If-Match": `"` + rev + `"`}})
}

func (d *dataFixture) del(path, rev string) *httptest.ResponseRecorder {
	return d.req(dataReq{method: http.MethodDelete, path: path, cookie: d.cookie, headers: map[string]string{"If-Match": `"` + rev + `"`}})
}

type written struct {
	ID  string     `json:"id"`
	Rev string     `json:"rev"`
	Seq domain.Seq `json:"seq"`
}

func decodeData[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatalf("decode %q: %v", w.Body.String(), err)
	}
	return v
}

type feed struct {
	Changes []struct {
		ID      string     `json:"id"`
		Rev     string     `json:"rev"`
		Deleted bool       `json:"deleted"`
		Seq     domain.Seq `json:"seq"`
	} `json:"changes"`
	Seq domain.Seq `json:"seq"`
}

// notFoundBody is what a missing doc answers. Every refusal must match it.
func (d *dataFixture) notFoundBody() string {
	d.t.Helper()
	w := d.get("notes/never-written")
	wantStatus(d.t, w, http.StatusNotFound)
	return w.Body.String()
}

func wantDataHeaders(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	h := w.Header()
	if h.Get("Cache-Control") != "private, no-store" || h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Content-Type") != "application/json" {
		t.Fatalf("headers %v, want private no-store, nosniff, application/json", h)
	}
	for k := range h {
		if strings.HasPrefix(k, "Access-Control-") {
			t.Fatalf("CORS header %s sent", k)
		}
	}
}

// V1, V2, V13: data answers only a live grant session on a site with data on
// that is not effectively public, read from the DB on every request. Every
// refusal is the 404 of a missing doc, and refused data stays stored.
func TestDataAccessMatrix(t *testing.T) {
	ctx := context.Background()
	type setup func(d *dataFixture) (site domain.SiteID, cookie, bearer string)
	cases := map[string]struct {
		setup setup
		want  int
	}{
		"password session": {func(d *dataFixture) (domain.SiteID, string, string) { return d.site, d.cookie, "" }, http.StatusOK},
		"link session": {func(d *dataFixture) (domain.SiteID, string, string) {
			return d.site, d.session(domain.GrantSession{Site: d.site, Link: d.link(d.site)}), ""
		}, http.StatusOK},
		"no session":     {func(d *dataFixture) (domain.SiteID, string, string) { return d.site, "", "" }, http.StatusNotFound},
		"unknown cookie": {func(d *dataFixture) (domain.SiteID, string, string) { return d.site, "not-a-session", "" }, http.StatusNotFound},
		"another site's session": {func(d *dataFixture) (domain.SiteID, string, string) {
			other := d.contentFixture.site()
			d.dataOn(other, true)
			return d.site, d.session(domain.GrantSession{Site: other, Password: d.contentFixture.password(other)}), ""
		}, http.StatusNotFound},
		"session on another site's host": {func(d *dataFixture) (domain.SiteID, string, string) {
			other := d.contentFixture.site()
			d.contentFixture.password(other)
			d.dataOn(other, true)
			return other, d.cookie, ""
		}, http.StatusNotFound},
		"expired session": {func(d *dataFixture) (domain.SiteID, string, string) {
			return d.site, d.session(domain.GrantSession{Site: d.site, Password: d.password, ExpiresAt: time.Now().Add(-time.Minute)}), ""
		}, http.StatusNotFound},
		"expired link": {func(d *dataFixture) (domain.SiteID, string, string) {
			// linkPOST ends a link's session when the link expires.
			now := time.Now()
			l := domain.SiteLink{ID: domain.LinkID(sites.NewID()), Site: d.site, CreatedAt: now.Add(-2 * time.Hour), ExpiresAt: now.Add(-time.Minute)}
			if err := d.db.CreateSiteLink(ctx, l, TokenHash(sites.NewID())); err != nil {
				t.Fatal(err)
			}
			return d.site, d.session(domain.GrantSession{Site: d.site, Link: l.ID, ExpiresAt: l.ExpiresAt}), ""
		}, http.StatusNotFound},
		"password changed": {func(d *dataFixture) (domain.SiteID, string, string) {
			d.contentFixture.password(d.site)
			return d.site, d.cookie, ""
		}, http.StatusNotFound},
		"password cleared": {func(d *dataFixture) (domain.SiteID, string, string) {
			if err := d.db.ClearSitePassword(ctx, d.site); err != nil {
				t.Fatal(err)
			}
			d.link(d.site)
			return d.site, d.cookie, ""
		}, http.StatusNotFound},
		"link revoked": {func(d *dataFixture) (domain.SiteID, string, string) {
			l := d.link(d.site)
			cookie := d.session(domain.GrantSession{Site: d.site, Link: l})
			if err := d.db.RevokeSiteLink(ctx, d.site, l); err != nil {
				t.Fatal(err)
			}
			return d.site, cookie, ""
		}, http.StatusNotFound},
		"data off": {func(d *dataFixture) (domain.SiteID, string, string) {
			d.dataOn(d.site, false)
			return d.site, d.cookie, ""
		}, http.StatusNotFound},
		"owner bearer, no session": {func(d *dataFixture) (domain.SiteID, string, string) { return d.site, "", d.token }, http.StatusNotFound},
		"admin bearer, no session": {func(d *dataFixture) (domain.SiteID, string, string) { return d.site, "", "admintok" }, http.StatusNotFound},
		"site deleted": {func(d *dataFixture) (domain.SiteID, string, string) {
			if err := d.srv.Host.DeleteSite(ctx, d.site); err != nil {
				t.Fatal(err)
			}
			return d.site, d.cookie, ""
		}, http.StatusNotFound},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			d := newDataFixture(t)
			notFound := d.notFoundBody()
			wantStatus(t, d.create("notes/a", `{"n":1}`), http.StatusCreated)
			site, cookie, bearer := c.setup(d)
			reqs := []dataReq{
				{path: "notes"},
				{path: "notes?since=0"},
				{path: "notes/a"},
				{method: http.MethodPut, path: "notes/b", body: "{}", headers: map[string]string{"If-None-Match": "*"}},
				{method: http.MethodPost, path: "notes", body: "{}"},
				{method: http.MethodDelete, path: "notes/a", headers: map[string]string{"If-Match": `"x"`}},
			}
			for _, q := range reqs {
				q.site, q.cookie = site, cookie
				if bearer != "" {
					q.headers = mergeHeaders(q.headers, map[string]string{"Authorization": "Bearer " + bearer})
				}
				w := d.req(q)
				wantDataHeaders(t, w)
				if c.want == http.StatusNotFound {
					wantStatus(t, w, http.StatusNotFound)
					if w.Body.String() != notFound {
						t.Fatalf("%s %s: body %q, want the missing-doc body %q", q.method, q.path, w.Body, notFound)
					}
				} else if w.Code == http.StatusNotFound {
					t.Fatalf("%s %s: 404 for a viewer with access", q.method, q.path)
				}
			}
			if _, err := d.srv.Host.Doc(ctx, d.site, mustCollection(t, "notes"), mustDocID(t, "a")); c.want == http.StatusNotFound && name != "site deleted" && err != nil {
				t.Fatalf("refused data not kept: %v", err)
			}
		})
	}
}

// V1: making the site, or a folder or project above it, public cuts data on
// the next request, and data comes back when it is private again.
func TestDataPublicCutsAccessAndKeepsData(t *testing.T) {
	ctx := context.Background()
	for _, level := range []string{"site", "folder", "project"} {
		t.Run(level, func(t *testing.T) {
			d := newDataFixture(t)
			chain, err := d.db.Chain(ctx, domain.NodeID(d.site))
			if err != nil {
				t.Fatal(err)
			}
			above := chain[len(chain)-1].ID
			if level == "folder" {
				// The site under test sits in an owner-only folder.
				folder, err := d.db.CreateFolder(ctx, above, "f", domain.VisOwner, "")
				if err != nil {
					t.Fatal(err)
				}
				above = folder.ID
				out, err := d.srv.Host.Publish(ctx, d.owner, sites.PublishIn{Folder: folder.ID, Visibility: domain.VisInherit, Files: []domain.File{{Path: "index.html", Body: []byte("x")}}})
				if err != nil {
					t.Fatal(err)
				}
				d.site = out.Site
				d.dataOn(d.site, true)
				d.cookie = d.session(domain.GrantSession{Site: d.site, Password: d.contentFixture.password(d.site)})
			}
			wantStatus(t, d.create("notes/a", `{"keep":true}`), http.StatusCreated)
			if err := d.db.ClearSitePassword(ctx, d.site); err != nil {
				t.Fatal(err)
			}
			if level == "site" {
				d.publish(d.site, domain.VisPublic)
			} else {
				setVis(t, d, domain.NodeID(d.site), domain.VisInherit)
				setVis(t, d, above, domain.VisPublic)
			}
			for _, cookie := range []string{"", d.cookie} {
				wantStatus(t, d.req(dataReq{path: "notes/a", cookie: cookie}), http.StatusNotFound)
				wantStatus(t, d.req(dataReq{path: "notes", cookie: cookie}), http.StatusNotFound)
			}
			if level == "site" {
				d.publish(d.site, domain.VisOwner)
			} else {
				setVis(t, d, above, domain.VisOwner)
			}
			d.cookie = d.session(domain.GrantSession{Site: d.site, Password: d.contentFixture.password(d.site)})
			w := d.get("notes/a")
			wantStatus(t, w, http.StatusOK)
			if w.Body.String() != `{"keep":true}` {
				t.Fatalf("data after private again: %q", w.Body)
			}
		})
	}
}

func setVis(t *testing.T, d *dataFixture, id domain.NodeID, vis domain.Visibility) {
	t.Helper()
	if err := d.db.SetVisibility(context.Background(), id, vis, "", time.Now()); err != nil {
		t.Fatalf("set %s %s: %v", id, vis, err)
	}
}

func mergeHeaders(a, b map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] = v
	}
	return out
}

func mustCollection(t *testing.T, s string) domain.Collection {
	t.Helper()
	c, err := domain.ParseCollection(s)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func mustDocID(t *testing.T, s string) domain.DocID {
	t.Helper()
	id, err := domain.ParseDocID(s)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// V3: a request without X-AH-Data: 1, or a write whose Origin is not the
// site's own content origin, is 403 and writes nothing. No response carries
// a CORS header, so a preflight from another origin fails.
func TestDataCSRF(t *testing.T) {
	d := newDataFixture(t)
	other := d.contentFixture.site()
	put := func(h map[string]string) *httptest.ResponseRecorder {
		return d.req(dataReq{method: http.MethodPut, path: "notes/a", cookie: d.cookie, body: "{}", headers: mergeHeaders(map[string]string{"If-None-Match": "*"}, h)})
	}
	cases := map[string]*httptest.ResponseRecorder{
		"GET without header":         d.req(dataReq{path: "notes", cookie: d.cookie, headers: map[string]string{"X-AH-Data": ""}}),
		"GET with header 0":          d.req(dataReq{path: "notes", cookie: d.cookie, headers: map[string]string{"X-AH-Data": "0"}}),
		"PUT without header":         put(map[string]string{"X-AH-Data": ""}),
		"PUT without Origin":         put(map[string]string{"Origin": ""}),
		"PUT from another origin":    put(map[string]string{"Origin": "https://evil.example"}),
		"PUT from a sibling site":    put(map[string]string{"Origin": origin(other)}),
		"PUT over http":              put(map[string]string{"Origin": "http://" + hostOf(d.site)}),
		"PUT with a port":            put(map[string]string{"Origin": origin(d.site) + ":443"}),
		"PUT with Origin null":       put(map[string]string{"Origin": "null"}),
		"POST from a sibling site":   d.req(dataReq{method: http.MethodPost, path: "notes", cookie: d.cookie, body: "{}", headers: map[string]string{"Origin": origin(other)}}),
		"DELETE from a sibling site": d.req(dataReq{method: http.MethodDelete, path: "notes/a", cookie: d.cookie, headers: map[string]string{"Origin": origin(other), "If-Match": `"x"`}}),
		"preflight": d.req(dataReq{method: http.MethodOptions, path: "notes/a", cookie: d.cookie, headers: map[string]string{
			"X-AH-Data": "", "Origin": origin(other), "Access-Control-Request-Method": "PUT", "Access-Control-Request-Headers": "x-ah-data, content-type",
		}}),
	}
	for name, w := range cases {
		t.Run(name, func(t *testing.T) {
			wantStatus(t, w, http.StatusForbidden)
			wantDataHeaders(t, w)
		})
	}
	if w := d.get("notes?since=0"); decodeData[feed](t, w).Seq != 0 {
		t.Fatalf("a refused write was stored: %s", w.Body)
	}
	w := d.req(dataReq{method: http.MethodOptions, path: "notes/a", cookie: d.cookie})
	wantDataHeaders(t, w)
	wantStatus(t, w, http.StatusMethodNotAllowed)
}

// I.data, V4: create, read, replace, delete with revs, and the 409 on a
// stale rev carries the current doc.
func TestDataDocRoundTrip(t *testing.T) {
	d := newDataFixture(t)
	w := d.create("notes/a", `{"text":"one"}`)
	wantStatus(t, w, http.StatusCreated)
	wantDataHeaders(t, w)
	one := decodeData[written](t, w)
	if one.ID != "a" || one.Rev == "" || one.Seq != 1 {
		t.Fatalf("create: %+v", one)
	}
	w = d.get("notes/a")
	wantStatus(t, w, http.StatusOK)
	wantDataHeaders(t, w)
	if w.Body.String() != `{"text":"one"}` || w.Header().Get("ETag") != `"`+one.Rev+`"` {
		t.Fatalf("get: %q ETag %q", w.Body, w.Header().Get("ETag"))
	}

	w = d.create("notes/a", `{"text":"again"}`)
	wantStatus(t, w, http.StatusConflict)
	type conflict struct {
		Error   string `json:"error"`
		Current struct {
			ID   string          `json:"id"`
			Rev  string          `json:"rev"`
			Body json.RawMessage `json:"body"`
		} `json:"current"`
	}
	if c := decodeData[conflict](t, w); c.Error != "conflict" || c.Current.ID != "a" || c.Current.Rev != one.Rev || string(c.Current.Body) != `{"text":"one"}` {
		t.Fatalf("create over existing: %s", w.Body)
	}

	w = d.replace("notes/a", one.Rev, `{"text":"two"}`)
	wantStatus(t, w, http.StatusOK)
	two := decodeData[written](t, w)
	if two.Rev == one.Rev || two.Seq != 2 {
		t.Fatalf("replace: %+v", two)
	}
	w = d.replace("notes/a", one.Rev, `{"text":"stale"}`)
	wantStatus(t, w, http.StatusConflict)
	if c := decodeData[conflict](t, w); c.Current.Rev != two.Rev || string(c.Current.Body) != `{"text":"two"}` {
		t.Fatalf("stale replace: %s", w.Body)
	}
	wantStatus(t, d.del("notes/a", one.Rev), http.StatusConflict)

	w = d.req(dataReq{method: http.MethodPost, path: "notes", cookie: d.cookie, body: `[1,2]`})
	wantStatus(t, w, http.StatusCreated)
	made := decodeData[written](t, w)
	if made.ID == "" || made.ID == "a" {
		t.Fatalf("post: %+v", made)
	}

	type list struct {
		Items []struct {
			ID    string `json:"id"`
			Rev   string `json:"rev"`
			Bytes int64  `json:"bytes"`
		} `json:"items"`
		NextCursor string `json:"next_cursor"`
	}
	w = d.get("notes")
	wantStatus(t, w, http.StatusOK)
	if l := decodeData[list](t, w); len(l.Items) != 2 || l.NextCursor != "" {
		t.Fatalf("list: %s", w.Body)
	}

	w = d.del("notes/a", two.Rev)
	wantStatus(t, w, http.StatusOK)
	gone := decodeData[written](t, w)
	wantStatus(t, d.get("notes/a"), http.StatusNotFound)
	wantStatus(t, d.replace("notes/a", gone.Rev, "{}"), http.StatusNotFound)
	wantStatus(t, d.del("notes/a", gone.Rev), http.StatusNotFound)
	f := decodeData[feed](t, d.get("notes?since=2"))
	if len(f.Changes) != 2 || f.Changes[0].ID != made.ID || f.Changes[1].ID != "a" || !f.Changes[1].Deleted || f.Seq != gone.Seq {
		t.Fatalf("feed since 2: %+v", f)
	}
	reborn := decodeData[written](t, d.create("notes/a", `{"text":"reborn"}`))
	f = decodeData[feed](t, d.get("notes?since="+itoa(f.Seq)))
	if len(f.Changes) != 1 || f.Changes[0].Deleted || f.Changes[0].Rev != reborn.Rev || f.Seq != reborn.Seq {
		t.Fatalf("feed after re-create: %+v", f)
	}
}

// PLAN D3 result: two viewers of one password site, one by password and one
// by link, each see the other's edits by polling the feed.
func TestDataTwoViewersSeeEachOtherByPolling(t *testing.T) {
	d := newDataFixture(t)
	alice := d.cookie
	bob := d.session(domain.GrantSession{Site: d.site, Link: d.link(d.site)})
	poll := func(cookie string, since domain.Seq) feed {
		return decodeData[feed](t, d.req(dataReq{path: "transcript?since=" + itoa(since), cookie: cookie}))
	}
	aliceAt, bobAt := poll(alice, 0).Seq, poll(bob, 0).Seq

	w := d.req(dataReq{method: http.MethodPut, path: "transcript/line-1", cookie: alice, body: `{"who":"alice","text":"hi"}`, headers: map[string]string{"If-None-Match": "*"}})
	wantStatus(t, w, http.StatusCreated)
	f := poll(bob, bobAt)
	if len(f.Changes) != 1 || f.Changes[0].ID != "line-1" {
		t.Fatalf("bob's poll: %+v", f)
	}
	bobAt = f.Seq
	got := d.req(dataReq{path: "transcript/line-1", cookie: bob})
	if got.Body.String() != `{"who":"alice","text":"hi"}` {
		t.Fatalf("bob reads %q", got.Body)
	}
	w = d.req(dataReq{method: http.MethodPut, path: "transcript/line-1", cookie: bob, body: `{"who":"alice","text":"hi!"}`, headers: map[string]string{"If-Match": got.Header().Get("ETag")}})
	wantStatus(t, w, http.StatusOK)
	if f := poll(alice, aliceAt); len(f.Changes) != 1 || f.Changes[0].Rev != decodeData[written](t, w).Rev {
		t.Fatalf("alice's poll: %+v", f)
	}
	if f := poll(bob, bobAt); len(f.Changes) != 1 {
		t.Fatalf("bob sees his own write: %+v", f)
	}
}

func itoa(s domain.Seq) string { return strconv.FormatInt(int64(s), 10) }

// V6, V7: body and site limits, and the quota, refuse with 413 and store
// nothing; malformed requests get 4xx before any write.
func TestDataLimits(t *testing.T) {
	ctx := context.Background()
	d := newDataFixture(t)
	d.unlimited()
	str := func(n int) string { return `"` + strings.Repeat("x", n-2) + `"` }
	wantStatus(t, d.create("notes/max", str(domain.MaxDocBytes)), http.StatusCreated)
	w := d.create("notes/over", str(domain.MaxDocBytes+1))
	wantStatus(t, w, http.StatusRequestEntityTooLarge)
	if !strings.Contains(w.Body.String(), `"too_large"`) {
		t.Fatalf("over 1 MiB: %s", w.Body)
	}
	// Far past the cap, the read stops at the cap.
	wantStatus(t, d.create("notes/huge", str(8*domain.MaxDocBytes)), http.StatusRequestEntityTooLarge)
	wantStatus(t, d.create("notes/bad", `{"open":`), http.StatusBadRequest)
	wantStatus(t, d.req(dataReq{method: http.MethodPut, path: "notes/text", cookie: d.cookie, body: "{}", headers: map[string]string{"If-None-Match": "*", "Content-Type": "text/plain"}}), http.StatusUnsupportedMediaType)
	wantStatus(t, d.req(dataReq{method: http.MethodPut, path: "notes/charset", cookie: d.cookie, body: "{}", headers: map[string]string{"If-None-Match": "*", "Content-Type": "application/json; charset=utf-8"}}), http.StatusCreated)
	wantStatus(t, d.req(dataReq{method: http.MethodPut, path: "notes/nopre", cookie: d.cookie, body: "{}"}), http.StatusPreconditionRequired)
	wantStatus(t, d.req(dataReq{method: http.MethodDelete, path: "notes/max", cookie: d.cookie}), http.StatusPreconditionRequired)
	wantStatus(t, d.req(dataReq{method: http.MethodPut, path: "notes/weak", cookie: d.cookie, body: "{}", headers: map[string]string{"If-Match": "W/\"x\""}}), http.StatusBadRequest)
	wantStatus(t, d.get("Notes"), http.StatusBadRequest)
	wantStatus(t, d.get("notes/"+strings.Repeat("a", 129)), http.StatusBadRequest)
	wantStatus(t, d.get("notes?since=-1"), http.StatusBadRequest)
	wantStatus(t, d.get("notes/a/b"), http.StatusBadRequest)
	for _, name := range []string{"notes/over", "notes/huge", "notes/bad", "notes/text", "notes/nopre"} {
		wantStatus(t, d.get(name), http.StatusNotFound)
	}

	for i := 1; i < domain.MaxCollections; i++ {
		wantStatus(t, d.create("c"+strconv.Itoa(i)+"/a", "{}"), http.StatusCreated)
	}
	w = d.create("c64/a", "{}")
	wantStatus(t, w, http.StatusRequestEntityTooLarge)
	if !strings.Contains(w.Body.String(), `"data_limit"`) {
		t.Fatalf("collection 65: %s", w.Body)
	}

	usage := quotaOf(t, d)
	limit := usage + 10
	if _, err := d.srv.Host.SetQuota(ctx, domain.Principal{Admin: true}, domain.UserOwner("owner"), &limit); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, d.create("notes/fits", str(10)), http.StatusCreated)
	w = d.create("notes/past", "1")
	wantStatus(t, w, http.StatusRequestEntityTooLarge)
	if qe := decodeData[struct {
		Error string `json:"error"`
		Usage int64  `json:"usage"`
		Limit int64  `json:"limit"`
	}](t, w); qe.Error != "quota_exceeded" || qe.Usage != limit || qe.Limit != limit {
		t.Fatalf("past quota: %s", w.Body)
	}
	wantDataHeaders(t, w)
}

func quotaOf(t *testing.T, d *dataFixture) int64 {
	t.Helper()
	qs, err := d.srv.Host.Quotas(context.Background(), d.owner)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range qs {
		if q.Owner == domain.UserOwner("owner") && q.Usage != nil {
			return *q.Usage
		}
	}
	t.Fatalf("no usage for owner in %+v", qs)
	return 0
}

// V5: a feed asked from before a purged tombstone is 410 resync.
func TestDataResync(t *testing.T) {
	d := newDataFixture(t)
	a := decodeData[written](t, d.create("notes/a", "{}"))
	wantStatus(t, d.del("notes/a", a.Rev), http.StatusOK)
	if _, err := d.srv.Host.Data.PurgeTombstones(context.Background(), time.Now().Add(time.Hour), 10); err != nil {
		t.Fatal(err)
	}
	w := d.get("notes?since=1")
	wantStatus(t, w, http.StatusGone)
	if !strings.Contains(w.Body.String(), `"resync"`) {
		t.Fatalf("resync body %s", w.Body)
	}
	wantStatus(t, d.get("notes?since=0"), http.StatusOK)
}

// V8: reads 10/s burst 30 and writes 2/s burst 20 per session, and 20
// writes/s per site across sessions. Over the limit is 429 with Retry-After.
func TestDataRateLimits(t *testing.T) {
	d := newDataFixture(t)
	now := time.Now()
	d.srv.dataGate.now = func() time.Time { return now }
	for i := 0; i < 30; i++ {
		wantStatus(t, d.get("notes"), http.StatusOK)
	}
	w := d.get("notes")
	wantStatus(t, w, http.StatusTooManyRequests)
	wantDataHeaders(t, w)
	if w.Header().Get("Retry-After") != "1" {
		t.Fatalf("Retry-After %q", w.Header().Get("Retry-After"))
	}
	// Writes have their own budget.
	for i := 0; i < 20; i++ {
		wantStatus(t, d.create("notes/a"+strconv.Itoa(i), "{}"), http.StatusCreated)
	}
	w = d.create("notes/b", "{}")
	wantStatus(t, w, http.StatusTooManyRequests)
	wantStatus(t, d.get("notes/b"), http.StatusTooManyRequests)

	// The site's 20 writes are spent too, so another session waits.
	other := d.session(domain.GrantSession{Site: d.site, Password: d.password})
	put := func(cookie, id string) *httptest.ResponseRecorder {
		return d.req(dataReq{method: http.MethodPut, path: "notes/" + id, cookie: cookie, body: "{}", headers: map[string]string{"If-None-Match": "*"}})
	}
	wantStatus(t, put(other, "o0"), http.StatusTooManyRequests)
	wantStatus(t, d.req(dataReq{path: "notes", cookie: other}), http.StatusOK)
	// Another site has its own budget.
	site2 := d.contentFixture.site()
	d.dataOn(site2, true)
	s2 := d.session(domain.GrantSession{Site: site2, Password: d.contentFixture.password(site2)})
	wantStatus(t, d.req(dataReq{method: http.MethodPut, site: site2, path: "notes/c", cookie: s2, body: "{}", headers: map[string]string{"If-None-Match": "*"}}), http.StatusCreated)

	// One second refills 2 writes per session and 20 per site.
	now = now.Add(time.Second)
	wantStatus(t, d.create("notes/b", "{}"), http.StatusCreated)
	wantStatus(t, d.create("notes/c", "{}"), http.StatusCreated)
	wantStatus(t, d.create("notes/d", "{}"), http.StatusTooManyRequests)
	for i := 0; i < 18; i++ {
		wantStatus(t, put(other, "o"+strconv.Itoa(i)), http.StatusCreated)
	}
	wantStatus(t, put(other, "o18"), http.StatusTooManyRequests)
	if got := d.get("notes?since=0"); got.Code != http.StatusOK {
		t.Fatalf("reads after 1 s: %d", got.Code)
	}
}

// V9: the renderer's origin is not a content host, so it reaches no data
// route whatever it sends.
func TestDataNotOnRendererOrigin(t *testing.T) {
	d := newDataFixture(t)
	wantStatus(t, d.create("notes/a", "{}"), http.StatusCreated)
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		r := httptest.NewRequest(method, "/__ah/data/notes/a", strings.NewReader("{}"))
		r.Host = string(d.site) + ".render.invalid"
		r.AddCookie(&http.Cookie{Name: cookieGrant, Value: d.cookie})
		r.Header.Set("X-AH-Data", "1")
		r.Header.Set("Origin", "https://"+r.Host)
		r.Header.Set("If-None-Match", "*")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		d.handler.ServeHTTP(w, r)
		wantStatus(t, w, http.StatusNotFound)
	}
}

// V10: bodies are never logged. ah logs nothing per request today; this
// guards the data routes' error paths from starting to.
func TestDataBodyNotLogged(t *testing.T) {
	var buf strings.Builder
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	d := newDataFixture(t)
	secret := `{"secret":"s3cr3t-transcript"}`
	d.create("notes/a", secret)
	d.create("notes/a", secret)
	d.create("notes/bad", `{"secret":"s3cr3t-transcript"`)
	if strings.Contains(buf.String(), "s3cr3t") {
		t.Fatalf("body logged: %s", buf.String())
	}
}
