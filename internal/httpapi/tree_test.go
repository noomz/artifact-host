package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"sort"
	"testing"

	"github.com/noomz/artifact-host/internal/domain"
)

type treeNode struct {
	ID       string      `json:"id"`
	Kind     string      `json:"kind"`
	Name     string      `json:"name"`
	Parent   string      `json:"parent_id"`
	URL      string      `json:"url"`
	Children []*treeNode `json:"children"`
}

type apiClient struct {
	t     *testing.T
	base  string
	token string
}

// do sends a request and returns the status and body. A string body is sent
// as is, a *bytes.Buffer as a tar upload.
func (c apiClient) do(method, path string, body any, headers map[string]string) (int, []byte) {
	c.t.Helper()
	var r io.Reader
	switch b := body.(type) {
	case string:
		r = bytes.NewBufferString(b)
	case *bytes.Buffer:
		r = b
	}
	req, err := http.NewRequest(method, c.base+path, r)
	if err != nil {
		c.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer res.Body.Close()
	out, _ := io.ReadAll(res.Body)
	return res.StatusCode, out
}

func (c apiClient) want(code int, method, path string, body any, headers map[string]string) []byte {
	c.t.Helper()
	got, out := c.do(method, path, body, headers)
	if got != code {
		c.t.Fatalf("%s %s: %d %s, want %d", method, path, got, out, code)
	}
	return out
}

func decode[T any](t *testing.T, b []byte) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("%s: %v", b, err)
	}
	return v
}

func treeClients(t *testing.T) (apiClient, apiClient, apiClient) {
	t.Helper()
	s, ts, admin := testServer(t)
	ctx := context.Background()
	for _, u := range []string{"ada", "bob"} {
		if err := s.Host.Meta.CreateUser(ctx, domain.UserID(u), u, TokenHash(u+"-token")); err != nil {
			t.Fatal(err)
		}
	}
	return apiClient{t, ts.URL, "ada-token"}, apiClient{t, ts.URL, "bob-token"}, apiClient{t, ts.URL, admin}
}

func TestTreeHTTP(t *testing.T) {
	ada, bob, admin := treeClients(t)
	page := func() *bytes.Buffer { return tarBody(t, map[string]string{"index.html": "hi"}) }

	for _, body := range []string{`{"name":"x","team_id":"t"}`, `{"name":"x","visibility":"everyone"}`, `{"name":"x","visibility":"team"}`, `{"name":"x","extra":1}`, `{"name":"  "}`, `{}`} {
		ada.want(http.StatusBadRequest, "POST", "/v1/projects", body, nil)
	}
	admin.want(http.StatusForbidden, "POST", "/v1/projects", `{"name":"x"}`, nil)
	work := decode[treeNode](t, ada.want(http.StatusCreated, "POST", "/v1/projects", `{"name":"Work"}`, nil))
	if work.Kind != "project" || work.Name != "Work" || work.Children == nil {
		t.Fatalf("created %+v", work)
	}
	docs := decode[treeNode](t, ada.want(http.StatusCreated, "POST", "/v1/projects/"+work.ID+"/folders", `{"name":"Docs"}`, nil))
	inner := decode[treeNode](t, ada.want(http.StatusCreated, "POST", "/v1/projects/"+work.ID+"/folders", `{"name":"Inner","parent_id":"`+docs.ID+`"}`, nil))
	bob.want(http.StatusNotFound, "POST", "/v1/projects/"+work.ID+"/folders", `{"name":"x"}`, nil)

	ada.want(http.StatusBadRequest, "POST", "/v1/sites", page(), map[string]string{"Folder-Id": docs.ID, "Thumbnails": "maybe"})
	pub := decode[map[string]string](t, ada.want(http.StatusCreated, "POST", "/v1/sites", page(), map[string]string{"Project-Id": work.ID, "Folder-Id": docs.ID, "Thumbnails": "off"}))
	site := pub["id"]

	trees := decode[[]*treeNode](t, ada.want(http.StatusOK, "GET", "/v1/projects", nil, nil))
	if len(trees) != 1 || len(trees[0].Children) != 1 {
		t.Fatalf("projects %s", mustJSON(t, trees))
	}
	gotDocs := trees[0].Children[0]
	if gotDocs.ID != docs.ID || len(gotDocs.Children) != 2 || gotDocs.Children[0].ID != inner.ID || gotDocs.Children[1].ID != site || gotDocs.Children[1].URL == "" {
		t.Fatalf("Docs %s", mustJSON(t, gotDocs))
	}
	if b := decode[[]*treeNode](t, bob.want(http.StatusOK, "GET", "/v1/projects", nil, nil)); len(b) != 0 {
		t.Fatalf("bob sees %s", mustJSON(t, b))
	}
	if all := decode[[]*treeNode](t, admin.want(http.StatusOK, "GET", "/v1/projects", nil, nil)); len(all) != 1 {
		t.Fatalf("admin sees %s", mustJSON(t, all))
	}
	bob.want(http.StatusNotFound, "GET", "/v1/folders/"+docs.ID, nil, nil)
	ada.want(http.StatusNotFound, "GET", "/v1/folders/"+work.ID, nil, nil)

	ada.want(http.StatusBadRequest, "PATCH", "/v1/folders/"+docs.ID, `{"parent_id":"`+inner.ID+`"}`, nil)
	ada.want(http.StatusBadRequest, "PATCH", "/v1/folders/"+docs.ID, `{}`, nil)
	ada.want(http.StatusNoContent, "PATCH", "/v1/folders/"+inner.ID, `{"parent_id":"`+work.ID+`","name":"Top"}`, nil)
	ada.want(http.StatusNoContent, "PATCH", "/v1/sites/"+site, `{"parent_id":"`+work.ID+`"}`, nil)
	bob.want(http.StatusNotFound, "PATCH", "/v1/sites/"+site, `{"parent_id":"`+docs.ID+`"}`, nil)
	// The body old clients send to rename still works.
	ada.want(http.StatusNoContent, "PATCH", "/v1/sites/"+site, `{"name":"Renamed"}`, nil)
	ada.want(http.StatusNoContent, "PATCH", "/v1/projects/"+work.ID, `{"name":"Work 2"}`, nil)
	got := decode[treeNode](t, ada.want(http.StatusOK, "GET", "/v1/folders/"+docs.ID, nil, nil))
	if len(got.Children) != 0 {
		t.Fatalf("Docs after moves %s", mustJSON(t, got))
	}
	trees = decode[[]*treeNode](t, ada.want(http.StatusOK, "GET", "/v1/projects", nil, nil))
	var names []string
	for _, c := range trees[0].Children {
		names = append(names, c.Kind+":"+c.Name)
	}
	if want := []string{"folder:Docs", "folder:Top", "artifact:Renamed"}; trees[0].Name != "Work 2" || !reflect.DeepEqual(names, want) {
		t.Fatalf("project %q children %v, want %v", trees[0].Name, names, want)
	}

	ada.want(http.StatusConflict, "DELETE", "/v1/projects/"+work.ID, nil, nil)
	ada.want(http.StatusNoContent, "DELETE", "/v1/folders/"+docs.ID, nil, nil)
	bob.want(http.StatusNotFound, "DELETE", "/v1/projects/"+work.ID+"?recursive=true", nil, nil)
	ada.want(http.StatusNoContent, "DELETE", "/v1/projects/"+work.ID+"?recursive=true", nil, nil)
	if b := decode[[]*treeNode](t, ada.want(http.StatusOK, "GET", "/v1/projects", nil, nil)); len(b) != 0 {
		t.Fatalf("after delete %s", mustJSON(t, b))
	}
	ada.want(http.StatusNotFound, "GET", "/s/"+site+"/", nil, nil)
}

// A client that knows nothing of projects publishes, republishes, and lists
// as before; its sites land in its Default project.
func TestOldClientRequests(t *testing.T) {
	ada, _, _ := treeClients(t)
	page := func() *bytes.Buffer { return tarBody(t, map[string]string{"index.html": "hi"}) }
	pub := decode[map[string]string](t, ada.want(http.StatusCreated, "POST", "/v1/sites", page(), map[string]string{"Visibility": "owner", "Site-Name": "Old"}))
	ada.want(http.StatusCreated, "POST", "/v1/sites", page(), map[string]string{"Site-Id": pub["id"]})
	list := decode[[]map[string]any](t, ada.want(http.StatusOK, "GET", "/v1/sites", nil, nil))
	if len(list) != 1 {
		t.Fatalf("list %v", list)
	}
	var keys []string
	for k := range list[0] {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if want := []string{"id", "name", "owner_id", "url", "version", "visibility"}; !reflect.DeepEqual(keys, want) {
		t.Fatalf("list fields %v, want %v", keys, want)
	}
	trees := decode[[]*treeNode](t, ada.want(http.StatusOK, "GET", "/v1/projects", nil, nil))
	if len(trees) != 1 || trees[0].Name != "Default" || len(trees[0].Children) != 1 || trees[0].Children[0].ID != pub["id"] {
		t.Fatalf("projects %s", mustJSON(t, trees))
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
