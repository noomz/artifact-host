package httpapi

import (
	"context"
	"net/http"
	"testing"

	"github.com/noomz/artifact-host/internal/domain"
)

func TestPatchThumbnailsSetting(t *testing.T) {
	ada, bob, _ := treeClients(t)
	work := decode[treeNode](t, ada.want(http.StatusCreated, "POST", "/v1/projects", `{"name":"Work"}`, nil))
	docs := decode[treeNode](t, ada.want(http.StatusCreated, "POST", "/v1/projects/"+work.ID+"/folders", `{"name":"Docs"}`, nil))
	site := decode[map[string]string](t, ada.want(http.StatusCreated, "POST", "/v1/sites", tarBody(t, map[string]string{"index.html": "hi"}), map[string]string{"Folder-Id": docs.ID}))["id"]

	ada.want(http.StatusNoContent, "PATCH", "/v1/projects/"+work.ID, `{"thumbnails":"off"}`, nil)
	setting := func(id string) string {
		t.Helper()
		for _, p := range decode[[]map[string]any](t, ada.want(http.StatusOK, "GET", "/v1/projects", nil, nil)) {
			if p["id"] == id {
				return p["thumbnails"].(string)
			}
		}
		t.Fatalf("project %s not listed", id)
		return ""
	}
	if got := setting(work.ID); got != "off" {
		t.Fatalf("project thumbnails %q, want off", got)
	}
	ada.want(http.StatusNoContent, "PATCH", "/v1/folders/"+docs.ID, `{"thumbnails":"on"}`, nil)
	ada.want(http.StatusNoContent, "PATCH", "/v1/sites/"+site, `{"thumbnails":"inherit"}`, nil)
	for _, bad := range []string{`{"thumbnails":"maybe"}`, `{"thumbnails":""}`, `{"thumbnails":1}`} {
		ada.want(http.StatusBadRequest, "PATCH", "/v1/sites/"+site, bad, nil)
	}
	bob.want(http.StatusNotFound, "PATCH", "/v1/projects/"+work.ID, `{"thumbnails":"on"}`, nil)
	bob.want(http.StatusNotFound, "PATCH", "/v1/sites/"+site, `{"thumbnails":"on"}`, nil)
	if got := setting(work.ID); got != "off" {
		t.Fatalf("project thumbnails %q after refused PATCH", got)
	}
}

// The nearest explicit setting wins (V18), read through the same chain the
// endpoints use.
func TestThumbnailsSettingNearestWins(t *testing.T) {
	s, ts, _ := testServer(t)
	ctx := context.Background()
	if err := s.Host.Meta.CreateUser(ctx, "ada", "ada", TokenHash("ada-token")); err != nil {
		t.Fatal(err)
	}
	ada := apiClient{t, ts.URL, "ada-token"}
	work := decode[treeNode](t, ada.want(http.StatusCreated, "POST", "/v1/projects", `{"name":"Work"}`, nil))
	docs := decode[treeNode](t, ada.want(http.StatusCreated, "POST", "/v1/projects/"+work.ID+"/folders", `{"name":"Docs"}`, nil))
	site := decode[map[string]string](t, ada.want(http.StatusCreated, "POST", "/v1/sites", tarBody(t, map[string]string{"index.html": "hi"}), map[string]string{"Folder-Id": docs.ID}))["id"]
	on := func() bool {
		chain, err := s.Host.Meta.Chain(ctx, domain.NodeID(site))
		if err != nil {
			t.Fatal(err)
		}
		return domain.ThumbnailsOn(chain)
	}
	steps := []struct {
		path, body string
		want       bool
	}{
		{"/v1/projects/" + work.ID, `{"thumbnails":"off"}`, false},
		{"/v1/folders/" + docs.ID, `{"thumbnails":"on"}`, true},
		{"/v1/sites/" + site, `{"thumbnails":"off"}`, false},
		{"/v1/sites/" + site, `{"thumbnails":"inherit"}`, true},
		{"/v1/folders/" + docs.ID, `{"thumbnails":"inherit"}`, false},
		{"/v1/projects/" + work.ID, `{"thumbnails":"inherit"}`, true},
	}
	for _, st := range steps {
		ada.want(http.StatusNoContent, "PATCH", st.path, st.body, nil)
		if got := on(); got != st.want {
			t.Fatalf("after PATCH %s %s: on=%v, want %v", st.path, st.body, got, st.want)
		}
	}
}
