package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/noomz/artifact-host/internal/domain"
)

// V10: search finds only what the caller owns or is shared with through a
// team, shows no name, path, tag, or count from outside that, and a grant
// opens a page without making it findable.
func TestSearchScopeHTTP(t *testing.T) {
	s, c := teamClients(t)
	liftSearchGate(s)
	ada, bob, carol, dan := c["ada"], c["bob"], c["carol"], c["dan"]
	node := func(cl apiClient, path, body string) string {
		t.Helper()
		return string(decode[nodeResult](t, cl.want(http.StatusCreated, "POST", path, body, nil)).ID)
	}
	publish := func(cl apiClient, name, vis string, where map[string]string, files map[string]string) string {
		t.Helper()
		h := map[string]string{"Visibility": vis, "Site-Name": url.QueryEscape(name)}
		for k, v := range where {
			h[k] = v
		}
		return decode[map[string]string](t, cl.want(http.StatusCreated, "POST", "/v1/sites", tarBody(t, files), h))["id"]
	}
	index := map[string]string{"index.html": "hi"}
	work := node(ada, "/v1/projects", `{"name":"Ada Work"}`)
	secret := node(ada, "/v1/projects/"+work+"/folders", `{"name":"Secret Plans","visibility":"owner"}`)
	hidden := publish(ada, "Hidden Report", "owner", map[string]string{"Folder-Id": secret}, map[string]string{"index.html": "x", "docs/q3.html": "y"})
	shared := node(ada, "/v1/projects/"+work+"/folders", `{"name":"Shared With S","visibility":"team","team_id":"s"}`)
	board := publish(ada, "Carol Board", "public", map[string]string{"Folder-Id": shared}, index)
	inner := node(ada, "/v1/projects/"+work+"/folders", `{"name":"Inner","parent_id":"`+shared+`","visibility":"owner"}`)
	publish(ada, "Deep", "public", map[string]string{"Folder-Id": inner}, index)
	linked := publish(ada, "Linked Page", "owner", map[string]string{"Project-Id": work}, index)
	team := node(bob, "/v1/projects", `{"name":"Team T","owner_team_id":"t"}`)
	publish(bob, "Team Page", "owner", map[string]string{"Project-Id": team}, index)
	for _, id := range []string{board, hidden} {
		ada.want(http.StatusOK, "PUT", tagPath(domain.NodeID(id), "Q3"), nil, nil)
	}
	ada.want(http.StatusOK, "PUT", fileTagPath(board, "cover", "index.html"), nil, nil)

	search := func(cl apiClient, q string) []string {
		t.Helper()
		page := decode[searchPage](t, cl.want(http.StatusOK, "GET", "/v1/search"+q, nil, nil))
		if page.NextCursor != "" {
			t.Fatalf("%s: second page on a small tree", q)
		}
		got := []string{}
		for _, it := range page.Items {
			got = append(got, string(it.Kind)+":"+it.Path)
		}
		return got
	}
	want := func(who, q string, got []string, want ...string) {
		t.Helper()
		if want == nil {
			want = []string{}
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s %q:\n got %q\nwant %q", who, q, got, want)
		}
	}
	want("ada", "", search(ada, ""),
		"project:Ada Work",
		"artifact:Ada Work/Linked Page", "file:Ada Work/Linked Page/index.html",
		"folder:Ada Work/Secret Plans",
		"artifact:Ada Work/Secret Plans/Hidden Report", "file:Ada Work/Secret Plans/Hidden Report/docs/q3.html", "file:Ada Work/Secret Plans/Hidden Report/index.html",
		"folder:Ada Work/Shared With S",
		"artifact:Ada Work/Shared With S/Carol Board", "file:Ada Work/Shared With S/Carol Board/index.html",
		"folder:Ada Work/Shared With S/Inner",
		"artifact:Ada Work/Shared With S/Inner/Deep", "file:Ada Work/Shared With S/Inner/Deep/index.html",
		"project:Team T", "artifact:Team T/Team Page", "file:Team T/Team Page/index.html")
	// Carol finds the shared folder by its own name: the project above it is
	// not hers, so no path shows it, and Inner below it stays hidden.
	want("carol", "", search(carol, ""),
		"folder:Shared With S", "artifact:Shared With S/Carol Board", "file:Shared With S/Carol Board/index.html")
	want("bob", "", search(bob, ""), "project:Team T", "artifact:Team T/Team Page", "file:Team T/Team Page/index.html")
	want("dan", "", search(dan, ""))
	body := string(carol.want(http.StatusOK, "GET", "/v1/search", nil, nil))
	for _, leak := range []string{"Ada Work", "Secret", "Hidden", "Inner", "Deep", "Linked", "Team", work, secret, hidden, inner, linked} {
		if strings.Contains(body, leak) {
			t.Fatalf("carol's search shows %q: %s", leak, body)
		}
	}

	want("carol", "tag", search(carol, "?tag=Q3"), "artifact:Shared With S/Carol Board")
	want("carol", "tag twice", search(carol, "?tag=q3&tag=+Q3+"), "artifact:Shared With S/Carol Board")
	want("carol", "file tag", search(carol, "?tag=cover"), "file:Shared With S/Carol Board/index.html")
	want("carol", "two tags", search(carol, "?tag=q3&tag=cover"))
	want("ada", "tag", search(ada, "?tag=q3"), "artifact:Ada Work/Secret Plans/Hidden Report", "artifact:Ada Work/Shared With S/Carol Board")
	want("carol", "name", search(carol, "?q=report"))
	want("ada", "name", search(ada, "?q=REPORT"), "artifact:Ada Work/Secret Plans/Hidden Report")
	want("ada", "file path", search(ada, "?q=Q3."), "file:Ada Work/Secret Plans/Hidden Report/docs/q3.html")
	want("ada", "kind", search(ada, "?kind=folder"), "folder:Ada Work/Secret Plans", "folder:Ada Work/Shared With S", "folder:Ada Work/Shared With S/Inner")
	want("carol", "in folder", search(carol, "?in="+shared), "artifact:Shared With S/Carol Board", "file:Shared With S/Carol Board/index.html")
	want("carol", "in artifact", search(carol, "?in="+board), "file:Shared With S/Carol Board/index.html")
	want("ada", "in", search(ada, "?in="+inner+"&kind=artifact"), "artifact:Ada Work/Shared With S/Inner/Deep")
	for _, id := range []string{work, secret, inner, hidden, linked, team, "missing"} {
		carol.want(http.StatusNotFound, "GET", "/v1/search?in="+id, nil, nil)
	}
	for _, q := range []string{"?kind=site", "?tag=a/b", "?cursor=nope", "?cursor=" + url.QueryEscape("e30")} {
		carol.want(http.StatusBadRequest, "GET", "/v1/search"+q, nil, nil)
	}
	apiClient{t, ada.base, ""}.want(http.StatusUnauthorized, "GET", "/v1/search", nil, nil)

	// Dan opens the linked page with a grant, and still cannot find it.
	_, token, err := s.Host.CreateLink(context.Background(), domain.Principal{User: "ada"}, domain.SiteID(linked), "", "")
	if err != nil {
		t.Fatal(err)
	}
	h := s.Handler()
	r := httptest.NewRequest(http.MethodPost, "/__ah/link/"+token, strings.NewReader(url.Values{"csrf": {testCSRF}}.Encode()))
	r.Host = hostOf(domain.SiteID(linked))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.AddCookie(&http.Cookie{Name: cookieCSRF, Value: testCSRF})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	wantStatus(t, w, http.StatusSeeOther)
	grant := responseCookie(t, w, cookieGrant)
	r = httptest.NewRequest(http.MethodGet, "/", nil)
	r.Host = hostOf(domain.SiteID(linked))
	r.AddCookie(grant)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	wantStatus(t, w, http.StatusOK)
	for _, q := range []string{"", "?q=linked", "?in=" + linked} {
		r = httptest.NewRequest(http.MethodGet, "/v1/search"+q, nil)
		r.Header.Set("Authorization", "Bearer dan-token")
		r.AddCookie(grant)
		w = httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if q == "?in="+linked {
			wantStatus(t, w, http.StatusNotFound)
		} else if wantStatus(t, w, http.StatusOK); strings.Contains(w.Body.String(), "Linked") || strings.Contains(w.Body.String(), linked) {
			t.Fatalf("grant made %q findable: %s", q, w.Body)
		}
	}
}
