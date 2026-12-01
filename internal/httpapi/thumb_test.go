package httpapi

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/noomz/artifact-host/internal/domain"
	"github.com/noomz/artifact-host/internal/render"
)

// The renderer fetches exactly the CDN origins the content host's CSP names
// (V19 cites private-sharing V12), so a page renders as viewers see it.
func TestRendererCDNListMatchesSiteCSP(t *testing.T) {
	seen := map[string]bool{}
	for _, o := range regexp.MustCompile(`https://[^ ;]+`).FindAllString(contentCSP, -1) {
		seen[o] = true
	}
	var csp []string
	for o := range seen {
		csp = append(csp, o)
	}
	list := append([]string{}, render.CDNOrigins...)
	sort.Strings(csp)
	sort.Strings(list)
	if len(csp) != len(list) {
		t.Fatalf("CSP origins %v, renderer list %v", csp, list)
	}
	for i := range csp {
		if csp[i] != list[i] {
			t.Fatalf("CSP origins %v, renderer list %v", csp, list)
		}
	}
}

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

// pngRenderer draws every page as the same small PNG.
type pngRenderer struct{}

func (pngRenderer) Render(context.Context, domain.SiteID, render.OpenFunc) ([]byte, render.Report, error) {
	return smallPNG(), render.Report{}, nil
}

func smallPNG() []byte {
	var buf bytes.Buffer
	_ = png.Encode(&buf, image.NewGray(image.Rect(0, 0, 8, 5)))
	return buf.Bytes()
}

// getThumb fetches path with token (none when empty) and cookie.
func getThumb(t *testing.T, c *http.Client, url, token string) (int, http.Header, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, res.Header, b
}

// I.thumb, V21: the endpoints serve the worker's PNG and check access and
// the setting on every request.
func TestThumbnailEndpoints(t *testing.T) {
	s, ts, admin := testServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	for _, u := range []string{"ada", "bob"} {
		if err := s.Host.Meta.CreateUser(ctx, domain.UserID(u), u, TokenHash(u+"-token")); err != nil {
			t.Fatal(err)
		}
	}
	s.Host.Renderer = pngRenderer{}
	go s.Host.RunThumbs(ctx)
	ada := apiClient{t, ts.URL, "ada-token"}
	site := decode[map[string]string](t, ada.want(http.StatusCreated, "POST", "/v1/sites", tarBody(t, map[string]string{"index.html": "hi"}), map[string]string{"Visibility": "public"}))["id"]
	thumb := ts.URL + "/v1/sites/" + site + "/thumbnail"

	deadline := time.Now().Add(10 * time.Second)
	for {
		code, _, _ := getThumb(t, http.DefaultClient, thumb, "ada-token")
		if code == http.StatusOK {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("thumbnail still %d", code)
		}
		time.Sleep(20 * time.Millisecond)
	}
	code, h, body := getThumb(t, http.DefaultClient, thumb, "bob-token")
	if code != http.StatusOK || !bytes.Equal(body, smallPNG()) || h.Get("Content-Type") != "image/png" || h.Get("Cache-Control") != "private, no-store" {
		t.Fatalf("public site to bob: %d %v", code, h)
	}
	if code, h, _ := getThumb(t, http.DefaultClient, thumb, ""); code != http.StatusUnauthorized || h.Get("Cache-Control") != "private, no-store" {
		t.Fatalf("no bearer: %d %v", code, h)
	}
	// Access is read on every request: owner-only now, so bob gets 404.
	ada.want(http.StatusNoContent, "PATCH", "/v1/sites/"+site, `{"visibility":"owner"}`, nil)
	if code, h, _ := getThumb(t, http.DefaultClient, thumb, "bob-token"); code != http.StatusNotFound || h.Get("Cache-Control") != "private, no-store" {
		t.Fatalf("after revoke, bob: %d %v", code, h)
	}
	if code, _, _ := getThumb(t, http.DefaultClient, thumb, "ada-token"); code != http.StatusOK {
		t.Fatalf("owner: %d", code)
	}
	// Off hides it from everyone, admin included.
	ada.want(http.StatusNoContent, "PATCH", "/v1/sites/"+site, `{"thumbnails":"off"}`, nil)
	if code, _, _ := getThumb(t, http.DefaultClient, thumb, "ada-token"); code != http.StatusNotFound {
		t.Fatalf("off, owner: %d", code)
	}
	if code, _, _ := getThumb(t, http.DefaultClient, ts.URL+"/admin/thumbs/"+site, admin); code != http.StatusNotFound {
		t.Fatalf("off, admin: %d", code)
	}
	ada.want(http.StatusNoContent, "PATCH", "/v1/sites/"+site, `{"thumbnails":"inherit"}`, nil)

	// The admin session sees it in the site list and through /admin/thumbs.
	c := jarClient(t)
	if code, _, _ := getThumb(t, c, ts.URL+"/admin/thumbs/"+site, ""); code != http.StatusUnauthorized {
		t.Fatalf("admin thumb without session: %d", code)
	}
	adminLogin(t, c, ts.URL, admin)
	if code, h, body := getThumb(t, c, ts.URL+"/admin/thumbs/"+site, ""); code != http.StatusOK || !bytes.Equal(body, smallPNG()) || h.Get("Cache-Control") != "private, no-store" {
		t.Fatalf("admin thumb: %d %v", code, h)
	}
	if _, _, page := getThumb(t, c, ts.URL+"/admin", ""); !strings.Contains(string(page), `src="/admin/thumbs/`+site+`"`) {
		t.Fatal("/admin site list has no thumbnail")
	}
	if code, _, _ := getThumb(t, http.DefaultClient, ts.URL+"/v1/sites/00000000000000000000000000000000/thumbnail", "ada-token"); code != http.StatusNotFound {
		t.Fatalf("unknown site: %d", code)
	}
}

// V18: with no renderer configured the endpoints answer 404.
func TestThumbnailEndpointWithoutRenderer(t *testing.T) {
	ada, _, admin := treeClients(t)
	site := decode[map[string]string](t, ada.want(http.StatusCreated, "POST", "/v1/sites", tarBody(t, map[string]string{"index.html": "hi"}), nil))["id"]
	ada.want(http.StatusNotFound, "GET", "/v1/sites/"+site+"/thumbnail", nil, nil)
	admin.want(http.StatusNotFound, "GET", "/admin/thumbs/"+site, nil, nil)
}

// T8: list and search items carry thumbnail_url exactly when the thumbnail
// endpoint would serve the artifact's thumbnail now (V18, V21).
func TestThumbnailURLInListAndSearch(t *testing.T) {
	s, ts, _ := testServer(t)
	liftSearchGate(s)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := s.Host.Meta.CreateUser(ctx, "ada", "ada", TokenHash("ada-token")); err != nil {
		t.Fatal(err)
	}
	s.Host.Renderer = pngRenderer{}
	go s.Host.RunThumbs(ctx)
	ada := apiClient{t, ts.URL, "ada-token"}
	work := decode[treeNode](t, ada.want(http.StatusCreated, "POST", "/v1/projects", `{"name":"Work"}`, nil))
	quiet := decode[treeNode](t, ada.want(http.StatusCreated, "POST", "/v1/projects/"+work.ID+"/folders", `{"name":"Quiet"}`, nil))
	ada.want(http.StatusNoContent, "PATCH", "/v1/folders/"+quiet.ID, `{"thumbnails":"off"}`, nil)
	publish := func(name string, h map[string]string) string {
		t.Helper()
		h["Site-Name"] = name
		return decode[map[string]string](t, ada.want(http.StatusCreated, "POST", "/v1/sites", tarBody(t, map[string]string{"index.html": "hi"}), h))["id"]
	}
	shown := publish("shown", map[string]string{"Project-Id": work.ID})
	hidden := publish("hidden", map[string]string{"Folder-Id": quiet.ID})
	forced := publish("forced", map[string]string{"Folder-Id": quiet.ID, "Thumbnails": "on"})
	for _, id := range []string{shown, forced} {
		deadline := time.Now().Add(10 * time.Second)
		for {
			if code, _, _ := getThumb(t, http.DefaultClient, ts.URL+"/v1/sites/"+id+"/thumbnail", "ada-token"); code == http.StatusOK {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("thumbnail of %s never drawn", id)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	urls := func() (list, search map[string]string) {
		t.Helper()
		list, search = map[string]string{}, map[string]string{}
		for _, it := range decode[[]map[string]any](t, ada.want(http.StatusOK, "GET", "/v1/sites", nil, nil)) {
			u, _ := it["thumbnail_url"].(string)
			list[it["id"].(string)] = u
		}
		page := decode[struct{ Items []map[string]any }](t, ada.want(http.StatusOK, "GET", "/v1/search?kind=artifact", nil, nil))
		for _, it := range page.Items {
			u, _ := it["thumbnail_url"].(string)
			search[it["id"].(string)] = u
		}
		return list, search
	}
	want := map[string]string{
		shown:  ts.URL + "/v1/sites/" + shown + "/thumbnail",
		hidden: "",
		forced: ts.URL + "/v1/sites/" + forced + "/thumbnail",
	}
	list, search := urls()
	for id, w := range want {
		if list[id] != w || search[id] != w {
			t.Errorf("%s: list %q, search %q, want %q", id, list[id], search[id], w)
		}
	}
	// Turning the setting off hides it at once; no renderer hides all.
	ada.want(http.StatusNoContent, "PATCH", "/v1/sites/"+shown, `{"thumbnails":"off"}`, nil)
	if list, search := urls(); list[shown] != "" || search[shown] != "" {
		t.Errorf("off: list %q, search %q", list[shown], search[shown])
	}
	s.Host.Renderer = nil
	if list, search := urls(); list[forced] != "" || search[forced] != "" {
		t.Errorf("no renderer: list %q, search %q", list[forced], search[forced])
	}
}

// I.admin: the /admin site list shows each site's project and folder path,
// top first, and its tags, escaped like every other value on the page.
func TestAdminSiteListShowsPathAndTags(t *testing.T) {
	s, ts, admin := testServer(t)
	if err := s.Host.Meta.CreateUser(context.Background(), "ada", "ada", TokenHash("ada-token")); err != nil {
		t.Fatal(err)
	}
	ada := apiClient{t, ts.URL, "ada-token"}
	work := decode[treeNode](t, ada.want(http.StatusCreated, "POST", "/v1/projects", `{"name":"Work"}`, nil))
	docs := decode[treeNode](t, ada.want(http.StatusCreated, "POST", "/v1/projects/"+work.ID+"/folders", `{"name":"<b>x</b>"}`, nil))
	site := decode[map[string]string](t, ada.want(http.StatusCreated, "POST", "/v1/sites", tarBody(t, map[string]string{"index.html": "hi"}), map[string]string{"Folder-Id": docs.ID}))["id"]
	ada.want(http.StatusOK, "PUT", "/v1/nodes/"+site+"/tags/quarterly", nil, nil)
	c := jarClient(t)
	adminLogin(t, c, ts.URL, admin)
	_, _, page := getThumb(t, c, ts.URL+"/admin", "")
	for _, want := range []string{`<td class="dim">Work / &lt;b&gt;x&lt;/b&gt;</td>`, `<span class="tag">quarterly</span>`} {
		if !strings.Contains(string(page), want) {
			t.Errorf("/admin lacks %q", want)
		}
	}
	if strings.Contains(string(page), "<b>x</b>") {
		t.Error("/admin did not escape the folder name")
	}
}
