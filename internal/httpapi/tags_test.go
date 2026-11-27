package httpapi

import (
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/noomz/artifact-host/internal/domain"
)

// escapeTag escapes a tag for a URL path, dots included, so "." and ".."
// survive the router's path cleaning.
func escapeTag(tag string) string {
	return strings.ReplaceAll(url.PathEscape(tag), ".", "%2E")
}

func tagPath(id domain.NodeID, tag string) string {
	return "/v1/nodes/" + string(id) + "/tags/" + escapeTag(tag)
}

func fileTagPath(site, tag, path string) string {
	return "/v1/sites/" + site + "/file-tags/" + escapeTag(tag) + "?" + url.Values{"path": {path}}.Encode()
}

func wantTagList(t *testing.T, body []byte, want ...domain.Tag) {
	t.Helper()
	if want == nil {
		want = []domain.Tag{}
	}
	if got := decode[map[string][]domain.Tag](t, body)["tags"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("tags %v, want %v", got, want)
	}
}

// findNode returns the node with id in the trees, or nil.
func findNode(roots []*nodeResult, id domain.NodeID) *nodeResult {
	for _, r := range roots {
		if r.ID == id {
			return r
		}
		if r.Children != nil {
			if n := findNode(*r.Children, id); n != nil {
				return n
			}
		}
	}
	return nil
}

// Ada owns Work/Docs; Docs is shared with team s, so carol reads it but may
// not tag it; dan and bob cannot find it.
func TestTagsHTTP(t *testing.T) {
	s, c := teamClients(t)
	ada, carol := c["ada"], c["carol"]
	admin := apiClient{t, ada.base, s.Admin}
	work := decode[nodeResult](t, ada.want(http.StatusCreated, "POST", "/v1/projects", `{"name":"Work"}`, nil))
	docs := decode[nodeResult](t, ada.want(http.StatusCreated, "POST", "/v1/projects/"+string(work.ID)+"/folders", `{"name":"Docs","visibility":"team","team_id":"s"}`, nil))
	const report = "docs/รายงาน:1.html"
	files := map[string]string{"index.html": "hi", report: "r"}
	site := decode[map[string]string](t, ada.want(http.StatusCreated, "POST", "/v1/sites", tarBody(t, files), map[string]string{"Folder-Id": string(docs.ID)}))["id"]

	wantTagList(t, ada.want(http.StatusOK, "PUT", tagPath(docs.ID, " Q3 รายงาน "), nil, nil), "q3 รายงาน")
	wantTagList(t, ada.want(http.StatusOK, "PUT", tagPath(docs.ID, "Draft"), nil, nil), "draft", "q3 รายงาน")
	wantTagList(t, admin.want(http.StatusOK, "PUT", tagPath(domain.NodeID(site), "checked"), nil, nil), "checked")
	carol.want(http.StatusForbidden, "PUT", tagPath(docs.ID, "mine"), nil, nil)
	carol.want(http.StatusForbidden, "PUT", fileTagPath(site, "mine", "index.html"), nil, nil)
	for _, who := range []string{"bob", "dan"} {
		c[who].want(http.StatusNotFound, "PUT", tagPath(docs.ID, "x"), nil, nil)
		c[who].want(http.StatusNotFound, "DELETE", tagPath(docs.ID, "draft"), nil, nil)
		c[who].want(http.StatusNotFound, "PUT", fileTagPath(site, "x", "index.html"), nil, nil)
	}
	ada.want(http.StatusNotFound, "PUT", tagPath("missing", "x"), nil, nil)
	ada.want(http.StatusNotFound, "PUT", fileTagPath(string(docs.ID), "x", "index.html"), nil, nil)
	ada.want(http.StatusUnauthorized, "PUT", tagPath(docs.ID, "x"), nil, map[string]string{"Authorization": ""})

	for _, bad := range []string{"/v1/nodes/" + string(docs.ID) + "/tags/a%2Fb", tagPath(docs.ID, "a\tb"), tagPath(docs.ID, "   ")} {
		ada.want(http.StatusBadRequest, "PUT", bad, nil, nil)
	}

	// The path is cleaned, so these all name the same file.
	for _, p := range []string{report, "/" + report, "docs/./รายงาน:1.html"} {
		wantTagList(t, ada.want(http.StatusOK, "PUT", fileTagPath(site, "Report", p), nil, nil), "report")
	}
	ada.want(http.StatusOK, "PUT", "/v1/sites/"+site+"/file-tags/home?path=index.html", nil, nil)
	ada.want(http.StatusOK, "PUT", "/v1/sites/"+site+"/file-tags/raw?path=docs%2F%E0%B8%A3%E0%B8%B2%E0%B8%A2%E0%B8%87%E0%B8%B2%E0%B8%99:1.html", nil, nil)
	for _, p := range []string{"missing.html", "docs", "", "../index.html"} {
		ada.want(http.StatusBadRequest, "PUT", fileTagPath(site, "x", p), nil, nil)
	}
	ada.want(http.StatusBadRequest, "PUT", "/v1/sites/"+site+"/file-tags/x", nil, nil)

	listed := func(who apiClient) (*nodeResult, *nodeResult) {
		t.Helper()
		roots := decode[[]*nodeResult](t, who.want(http.StatusOK, "GET", "/v1/projects", nil, nil))
		return findNode(roots, docs.ID), findNode(roots, domain.NodeID(site))
	}
	for _, who := range []apiClient{ada, carol, admin} {
		d, a := listed(who)
		if d == nil || a == nil || !reflect.DeepEqual(d.Tags, []domain.Tag{"draft", "q3 รายงาน"}) || !reflect.DeepEqual(a.Tags, []domain.Tag{"checked"}) {
			t.Fatalf("listing: Docs %+v, site %+v", d, a)
		}
		if want := map[string][]domain.Tag{"index.html": {"home"}, report: {"raw", "report"}}; !reflect.DeepEqual(a.FileTags, want) {
			t.Fatalf("file tags %v, want %v", a.FileTags, want)
		}
	}
	if w, _ := listed(c["dan"]); w != nil {
		t.Fatalf("dan sees Docs: %+v", w)
	}
	folder := decode[nodeResult](t, carol.want(http.StatusOK, "GET", "/v1/folders/"+string(docs.ID), nil, nil))
	if !reflect.DeepEqual(folder.Tags, []domain.Tag{"draft", "q3 รายงาน"}) || len(*folder.Children) != 1 || len((*folder.Children)[0].FileTags) != 2 {
		t.Fatalf("folder %s", mustJSON(t, folder))
	}
	if root := findNode(decode[[]*nodeResult](t, ada.want(http.StatusOK, "GET", "/v1/projects", nil, nil)), work.ID); root == nil || root.Tags == nil || len(root.Tags) != 0 {
		t.Fatalf("untagged project %+v", root)
	}

	// V9: a republish without the file hides its tags; with it they return.
	ada.want(http.StatusCreated, "POST", "/v1/sites", page(t), map[string]string{"Site-Id": site})
	if _, a := listed(ada); !reflect.DeepEqual(a.FileTags, map[string][]domain.Tag{"index.html": {"home"}}) {
		t.Fatalf("after republish without the file: %v", a.FileTags)
	}
	ada.want(http.StatusBadRequest, "PUT", fileTagPath(site, "x", report), nil, nil)
	ada.want(http.StatusCreated, "POST", "/v1/sites", tarBody(t, files), map[string]string{"Site-Id": site})
	if _, a := listed(ada); len(a.FileTags[report]) != 2 {
		t.Fatalf("after the file returns: %v", a.FileTags)
	}

	wantTagList(t, ada.want(http.StatusOK, "DELETE", tagPath(docs.ID, "DRAFT"), nil, nil), "q3 รายงาน")
	wantTagList(t, ada.want(http.StatusOK, "DELETE", fileTagPath(site, "raw", report), nil, nil), "report")
	carol.want(http.StatusForbidden, "DELETE", tagPath(docs.ID, "q3 รายงาน"), nil, nil)
}

func TestTagLimitHTTP(t *testing.T) {
	ada, _, _ := treeClients(t)
	site := domain.NodeID(decode[map[string]string](t, ada.want(http.StatusCreated, "POST", "/v1/sites", tarBody(t, map[string]string{"index.html": "hi"}), nil))["id"])
	for i := 0; i < domain.MaxTags; i++ {
		ada.want(http.StatusOK, "PUT", tagPath(site, string(rune('a'+i))), nil, nil)
	}
	ada.want(http.StatusConflict, "PUT", tagPath(site, "z"), nil, nil)
	ada.want(http.StatusOK, "PUT", tagPath(site, "a"), nil, nil)
}

// A tag of "." or ".." passes V9. Sent bare, the router cleans it out of the
// path and no tag route matches; percent-encoded, it is tagged like any other.
func TestDotTags(t *testing.T) {
	ada, _, _ := treeClients(t)
	site := domain.NodeID(decode[map[string]string](t, ada.want(http.StatusCreated, "POST", "/v1/sites", tarBody(t, map[string]string{"index.html": "hi"}), nil))["id"])
	for _, tag := range []string{".", ".."} {
		ada.want(http.StatusNotFound, "PUT", "/v1/nodes/"+string(site)+"/tags/"+tag, nil, nil)
	}
	ada.want(http.StatusOK, "PUT", tagPath(site, "."), nil, nil)
	wantTagList(t, ada.want(http.StatusOK, "PUT", tagPath(site, ".."), nil, nil), ".", "..")
	wantTagList(t, ada.want(http.StatusOK, "DELETE", tagPath(site, "."), nil, nil), "..")
}
