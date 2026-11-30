package httpapi

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/noomz/artifact-host/internal/domain"
)

// ownerDataSites gives teamClients two team-visible sites with data on and a
// doc each: "personal" in ada's own project, and "shared" in a project owned
// by team t. Both are shared with team s, so carol reads both.
func ownerDataSites(t *testing.T) (*Server, map[string]apiClient, map[string]string) {
	t.Helper()
	s, c := teamClients(t)
	s.dataGate.now = unlimitedClock()
	work := decode[nodeResult](t, c["ada"].want(http.StatusCreated, "POST", "/v1/projects", `{"name":"Work","visibility":"inherit"}`, nil))
	ops := decode[nodeResult](t, c["bob"].want(http.StatusCreated, "POST", "/v1/projects", `{"name":"Ops","owner_team_id":"t","visibility":"inherit"}`, nil))
	ids := map[string]string{}
	for name, p := range map[string]domain.NodeID{"personal": work.ID, "shared": ops.ID} {
		ids[name] = decode[map[string]string](t, c["ada"].want(http.StatusCreated, "POST", "/v1/sites", page(t),
			map[string]string{"Project-Id": string(p), "Visibility": "team", "Team-Id": "s", "Site-Data": "on"}))["id"]
		putDoc(t, s, ids[name], "notes", "seed", `{"n":0}`)
	}
	return s, c, ids
}

// unlimitedClock moves a minute on every read, so a rate gate on it never
// runs dry.
func unlimitedClock() func() time.Time {
	var mu sync.Mutex
	at := time.Now()
	return func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		at = at.Add(time.Minute)
		return at
	}
}

func putDoc(t *testing.T, s *Server, site, c, id, body string) domain.Written {
	t.Helper()
	b, err := domain.ParseDocBody([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	out, err := s.Host.PutDoc(context.Background(), domain.SiteID(site), mustCollection(t, c), mustDocID(t, id), domain.ExpectAbsent(), b)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// I.dataowner, V1, V2: on every owner route, the project's owner and a
// member of the owning team may do everything; a member of the sharing team
// reads docs but changes nothing (403); an outsider gets the one 404.
func TestOwnerDataRoles(t *testing.T) {
	_, c, ids := ownerDataSites(t)
	const (
		writer = "writer"
		reader = "reader"
		out    = "outsider"
	)
	cases := []struct {
		site string
		who  map[string]string
	}{
		{"personal", map[string]string{"ada": writer, "carol": reader, "dan": out, "bob": out}},
		{"shared", map[string]string{"bob": writer, "ada": writer, "carol": reader, "dan": out}},
	}
	for _, tc := range cases {
		base := "/v1/sites/" + ids[tc.site]
		for user, role := range tc.who {
			cl := c[user]
			want := func(byRole map[string]int, method, path string, body any, h map[string]string) {
				t.Helper()
				code, b := cl.do(method, base+path, body, h)
				if code != byRole[role] {
					t.Fatalf("%s %s (%s) %s %s: %d %s, want %d", tc.site, user, role, method, path, code, b, byRole[role])
				}
			}
			manage := map[string]int{writer: 200, reader: 403, out: 404}
			patch := map[string]int{writer: 204, reader: 403, out: 404}
			read := map[string]int{writer: 200, reader: 200, out: 404}
			created := map[string]int{writer: 201, reader: 403, out: 404}
			json := map[string]string{"Content-Type": "application/json"}
			want(patch, "PATCH", "", `{"data":"on"}`, json)
			want(manage, "GET", "/data", nil, nil)
			want(manage, "GET", "/data/export", nil, nil)
			want(read, "GET", "/data/notes", nil, nil)
			want(read, "GET", "/data/notes/seed", nil, nil)
			want(read, "GET", "/data/notes?since=0", nil, nil)
			want(created, "PUT", "/data/notes/"+user, `{}`, map[string]string{"Content-Type": "application/json", "If-None-Match": "*"})
			want(created, "POST", "/data/notes", `{}`, json)
			want(map[string]int{writer: 409, reader: 403, out: 404}, "DELETE", "/data/notes/seed", nil, map[string]string{"If-Match": `"stale"`})
			want(map[string]int{writer: 200, reader: 403, out: 404}, "DELETE", "/data?collection=other", nil, nil)
		}
	}
	// Anonymous is 401 everywhere.
	anon := apiClient{t, c["ada"].base, ""}
	for _, p := range []string{"/data", "/data/export", "/data/notes"} {
		if code, _ := anon.do("GET", "/v1/sites/"+ids["personal"]+p, nil, nil); code != http.StatusUnauthorized {
			t.Fatalf("anonymous %s: %d", p, code)
		}
	}
}

// V1 on the bearer doc routes: data off or an effectively public site is the
// one 404, while status, export, and clear still answer the owner.
func TestOwnerDataSwitchAndPublic(t *testing.T) {
	s, c, ids := ownerDataSites(t)
	ada, site := c["ada"], "/v1/sites/"+ids["personal"]
	notFound := ada.want(http.StatusNotFound, "GET", site+"/data/notes/nope", nil, nil)
	json := map[string]string{"Content-Type": "application/json"}
	ada.want(http.StatusBadRequest, "PATCH", site, `{"data":"maybe","name":"renamed"}`, json)
	ada.want(http.StatusNoContent, "PATCH", site, `{"data":"off"}`, json)
	if got, err := s.Host.Meta.Site(context.Background(), domain.SiteID(ids["personal"])); err != nil || got.Data || got.Name == "renamed" {
		t.Fatalf("after off: %+v %v", got, err)
	}
	check := func(state string) {
		t.Helper()
		for _, p := range []string{"/data/notes", "/data/notes/seed"} {
			if b := ada.want(http.StatusNotFound, "GET", site+p, nil, nil); !bytes.Equal(b, notFound) {
				t.Fatalf("%s %s: %s", state, p, b)
			}
		}
		st := decode[dataStatusJSON](t, ada.want(http.StatusOK, "GET", site+"/data", nil, nil))
		if st.Docs != 1 {
			t.Fatalf("%s status %+v", state, st)
		}
		if n := len(exportLines(t, ada.want(http.StatusOK, "GET", site+"/data/export", nil, nil))); n != 1 {
			t.Fatalf("%s export %d lines", state, n)
		}
	}
	check("off")
	ada.want(http.StatusNoContent, "PATCH", site, `{"data":"on","visibility":"public"}`, json)
	check("public")
	if st := decode[dataStatusJSON](t, ada.want(http.StatusOK, "DELETE", site+"/data", nil, nil)); st.Docs != 0 {
		t.Fatalf("clear while public %+v", st)
	}
	ada.want(http.StatusNoContent, "PATCH", site, `{"visibility":"owner"}`, json)
	ada.want(http.StatusNotFound, "GET", site+"/data/notes/seed", nil, nil)
}

func exportLines(t *testing.T, b []byte) []exportLineJSON {
	t.Helper()
	var out []exportLineJSON
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(nil, 4<<20)
	for sc.Scan() {
		out = append(out, decode[exportLineJSON](t, sc.Bytes()))
	}
	return out
}

// Export streams every live doc of every collection, past one list page,
// by collection then id, and ?collection= narrows it.
func TestOwnerDataExportPastOnePage(t *testing.T) {
	s, c, ids := ownerDataSites(t)
	site := ids["personal"]
	n := 2*domain.ListPageSize + 50
	for i := range n {
		putDoc(t, s, site, "lines", fmt.Sprintf("l%04d", i), strconv.Itoa(i))
	}
	gone := putDoc(t, s, site, "lines", "zgone", `"x"`)
	if _, err := s.Host.DeleteDoc(context.Background(), domain.SiteID(site), mustCollection(t, "lines"), mustDocID(t, "zgone"), gone.Rev); err != nil {
		t.Fatal(err)
	}
	res, err := http.NewRequest("GET", c["ada"].base+"/v1/sites/"+site+"/data/export", nil)
	if err != nil {
		t.Fatal(err)
	}
	res.Header.Set("Authorization", "Bearer ada-token")
	r, err := http.DefaultClient.Do(res)
	if err != nil {
		t.Fatal(err)
	}
	if ct := r.Header.Get("Content-Type"); ct != "application/x-ndjson" || r.Header.Get("Cache-Control") != "private, no-store" {
		t.Fatalf("headers %v", r.Header)
	}
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r.Body)
	r.Body.Close()
	lines := exportLines(t, buf.Bytes())
	if len(lines) != n+1 {
		t.Fatalf("export %d lines, want %d", len(lines), n+1)
	}
	for i, l := range lines[:n] {
		if l.Collection != "lines" || l.ID != fmt.Sprintf("l%04d", i) || string(l.Body) != strconv.Itoa(i) || l.Rev == "" {
			t.Fatalf("line %d: %+v", i, l)
		}
	}
	if last := lines[n]; last.Collection != "notes" || last.ID != "seed" || string(last.Body) != `{"n":0}` {
		t.Fatalf("last line %+v", last)
	}
	one := exportLines(t, c["ada"].want(http.StatusOK, "GET", "/v1/sites/"+site+"/data/export?collection=notes", nil, nil))
	if len(one) != 1 || one[0].ID != "seed" {
		t.Fatalf("collection export %+v", one)
	}
	c["ada"].want(http.StatusBadRequest, "GET", "/v1/sites/"+site+"/data/export?collection=Bad", nil, nil)
	if b := c["ada"].want(http.StatusOK, "GET", "/v1/sites/"+site+"/data/export?collection=empty", nil, nil); len(b) != 0 {
		t.Fatalf("empty collection export %q", b)
	}
}

// Clear frees the owner's quota at once, keeps seq rising, and sends every
// poller of the site to 410 so it reloads; a collection clear leaves the
// other collections alone.
func TestOwnerDataClear(t *testing.T) {
	s, c, ids := ownerDataSites(t)
	ctx := context.Background()
	ada, site := c["ada"], ids["personal"]
	base := "/v1/sites/" + site
	putDoc(t, s, site, "keep", "k", `"kept"`)
	big := strings.Repeat("x", 1000)
	for i := range 5 {
		putDoc(t, s, site, "notes", "big"+strconv.Itoa(i), `"`+big+`"`)
	}
	before := decode[dataStatusJSON](t, ada.want(http.StatusOK, "GET", base+"/data", nil, nil))
	if before.Data != "on" || before.Docs != 7 || len(before.Collections) != 2 || before.Collections[0].Name != "keep" || before.Collections[1].Docs != 6 {
		t.Fatalf("before %+v", before)
	}
	usage := ownerUsage(t, s, "ada")
	limit := usage + 10
	if _, err := s.Host.SetQuota(ctx, domain.Principal{Admin: true}, domain.UserOwner("ada"), &limit); err != nil {
		t.Fatal(err)
	}
	create := map[string]string{"Content-Type": "application/json", "If-None-Match": "*"}
	ada.want(http.StatusRequestEntityTooLarge, "PUT", base+"/data/notes/after", `"`+big+`"`, create)
	feed := decode[struct {
		Seq domain.Seq `json:"seq"`
	}](t, ada.want(http.StatusOK, "GET", base+"/data/notes?since=0", nil, nil))
	ada.want(http.StatusOK, "GET", base+"/data/keep?since="+itoa(feed.Seq), nil, nil)

	after := decode[dataStatusJSON](t, ada.want(http.StatusOK, "DELETE", base+"/data?collection=notes", nil, nil))
	if after.Docs != 1 || after.Bytes != int64(len(`"kept"`)) || len(after.Collections) != 1 || after.Collections[0].Name != "keep" {
		t.Fatalf("after clear %+v", after)
	}
	if got := ownerUsage(t, s, "ada"); got != usage-before.Bytes+after.Bytes {
		t.Fatalf("usage %d after clear, want %d", got, usage-before.Bytes+after.Bytes)
	}
	for _, coll := range []string{"notes", "keep"} {
		ada.want(http.StatusGone, "GET", base+"/data/"+coll+"?since="+itoa(feed.Seq), nil, nil)
	}
	reload := decode[struct {
		Changes []changeJSON `json:"changes"`
		Seq     domain.Seq   `json:"seq"`
	}](t, ada.want(http.StatusOK, "GET", base+"/data/notes?since=0", nil, nil))
	if len(reload.Changes) != 0 || reload.Seq <= feed.Seq {
		t.Fatalf("reload after clear %+v (seq before %d)", reload, feed.Seq)
	}
	w := decode[writtenJSON](t, ada.want(http.StatusCreated, "PUT", base+"/data/notes/after", `"`+big+`"`, create))
	if w.Seq <= reload.Seq {
		t.Fatalf("seq went back: %d after %d", w.Seq, reload.Seq)
	}
	next := decode[struct {
		Changes []changeJSON `json:"changes"`
	}](t, ada.want(http.StatusOK, "GET", base+"/data/notes?since="+itoa(reload.Seq), nil, nil))
	if len(next.Changes) != 1 || next.Changes[0].ID != "after" {
		t.Fatalf("poll after clear %+v", next)
	}

	all := decode[dataStatusJSON](t, ada.want(http.StatusOK, "DELETE", base+"/data", nil, nil))
	if all.Docs != 0 || all.Bytes != 0 || len(all.Collections) != 0 {
		t.Fatalf("after full clear %+v", all)
	}
	ada.want(http.StatusBadRequest, "DELETE", base+"/data?collection=Bad", nil, nil)
}

func ownerUsage(t *testing.T, s *Server, user domain.UserID) int64 {
	t.Helper()
	qs, err := s.Host.Quotas(context.Background(), domain.Principal{User: user})
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range qs {
		if q.Owner == domain.UserOwner(user) && q.Usage != nil {
			return *q.Usage
		}
	}
	t.Fatalf("no usage for %s in %+v", user, qs)
	return 0
}

// Publish's Site-Data header is checked before the upload: a bad value
// publishes nothing.
func TestPublishSiteDataHeader(t *testing.T) {
	s, c := teamClients(t)
	c["ada"].want(http.StatusBadRequest, "POST", "/v1/sites", page(t), map[string]string{"Site-Data": "yes"})
	if all, err := s.Host.Meta.ListSites(context.Background()); err != nil || len(all) != 0 {
		t.Fatalf("bad header published %v %v", all, err)
	}
	id := decode[map[string]string](t, c["ada"].want(http.StatusCreated, "POST", "/v1/sites", page(t), map[string]string{"Site-Data": "on"}))["id"]
	c["ada"].want(http.StatusCreated, "POST", "/v1/sites", page(t), map[string]string{"Site-Id": id})
	if got, _ := s.Host.Meta.Site(context.Background(), domain.SiteID(id)); !got.Data {
		t.Fatal("republish without Site-Data turned data off")
	}
	c["ada"].want(http.StatusCreated, "POST", "/v1/sites", page(t), map[string]string{"Site-Id": id, "Site-Data": "off"})
	if got, _ := s.Host.Meta.Site(context.Background(), domain.SiteID(id)); got.Data {
		t.Fatal("Site-Data: off left data on")
	}
	c["dan"].want(http.StatusForbidden, "POST", "/v1/sites", page(t), map[string]string{"Site-Id": id, "Site-Data": "on"})
}

// I.admin: the dashboard shows data on and its size, and clearing needs a
// session and the CSRF token (TestAdminPOSTRoutesRequireCSRF covers refusals).
func TestAdminClearData(t *testing.T) {
	s, ts, admin := testServer(t)
	adminFixture(t, s, ts.URL, admin)
	all, err := s.Host.Meta.ListSites(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	site := all[0].ID
	c := jarClient(t)
	csrf := adminLogin(t, c, ts.URL, admin)
	res, err := c.Get(ts.URL + "/admin")
	if err != nil {
		t.Fatal(err)
	}
	var page bytes.Buffer
	_, _ = page.ReadFrom(res.Body)
	res.Body.Close()
	if !strings.Contains(page.String(), "on · 12 B") || !strings.Contains(page.String(), "/admin/sites/"+string(site)+"/data/clear") {
		t.Fatalf("dashboard has no data cell: %s", page.String())
	}
	if res := postOrigin(t, c, ts.URL+"/admin/sites/"+string(site)+"/data/clear", ts.URL, url.Values{"csrf": {csrf}}); res.StatusCode != http.StatusOK {
		t.Fatalf("clear: %d", res.StatusCode)
	}
	if u, err := s.Host.Data.Usage(context.Background(), site); err != nil || u.Bytes != 0 || u.Docs != 0 {
		t.Fatalf("after admin clear %+v %v", u, err)
	}
}
