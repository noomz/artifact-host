package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/noomz/artifact-host/internal/domain"
)

func TestQuotaHTTP(t *testing.T) {
	s, c := teamClients(t)
	admin := apiClient{t, c["ada"].base, "admintok"}
	anon := apiClient{t, c["ada"].base, ""}
	mine := decode[[]quotaResult](t, c["ada"].want(200, "GET", "/v1/quota", nil, nil))
	if len(mine) != 2 || mine[0].OwnerID != "ada" || mine[0].Usage == nil || *mine[0].Usage != 0 || mine[0].Limit != nil || mine[0].Enforced || mine[1].OwnerType != "team" || mine[1].OwnerID != "t" {
		t.Fatalf("ada's quotas %+v, want ada then team t", mine)
	}
	anon.want(401, "GET", "/v1/quota", nil, nil)
	c["ada"].want(403, "PUT", "/v1/quotas/user/ada", `{"bytes": 1}`, nil)
	anon.want(401, "PUT", "/v1/quotas/user/ada", `{"bytes": 1}`, nil)
	admin.want(404, "PUT", "/v1/quotas/user/nobody", `{"bytes": 1}`, nil)
	admin.want(404, "PUT", "/v1/quotas/group/t", `{"bytes": 1}`, nil)
	for _, bad := range []string{`{}`, `{"bytes": -1}`, `{"bytes": 1.5}`, `{"bytes": "1GB"}`, `nope`} {
		admin.want(400, "PUT", "/v1/quotas/team/t", bad, nil)
	}
	if got := decode[quotaResult](t, admin.want(200, "PUT", "/v1/quotas/team/t", `{"bytes": "1KiB"}`, nil)); *got.Limit != 1024 || !got.Enforced {
		t.Fatalf("team t after PUT 1KiB: %+v", got)
	}

	set := decode[quotaResult](t, admin.want(200, "PUT", "/v1/quotas/user/ada", `{"bytes": 2}`, nil))
	if *set.Limit != 2 || *set.Usage != 0 || !set.Enforced {
		t.Fatalf("after PUT: %+v", set)
	}
	c["ada"].want(201, "POST", "/v1/sites", page(t), nil)
	code, body := c["ada"].do("POST", "/v1/sites", page(t), nil)
	var refused map[string]any
	if err := json.Unmarshal(body, &refused); err != nil || code != http.StatusRequestEntityTooLarge {
		t.Fatalf("over quota: %d %s", code, body)
	}
	if want := map[string]any{"error": "quota_exceeded", "usage": 2.0, "limit": 2.0}; !equalJSON(refused, want) {
		t.Fatalf("413 body %v, want %v", refused, want)
	}
	sites, err := s.Host.Meta.ListSites(context.Background())
	if err != nil || len(sites) != 1 {
		t.Fatalf("%d sites after the refusal, want 1 (%v)", len(sites), err)
	}
	if cleared := decode[quotaResult](t, admin.want(200, "PUT", "/v1/quotas/user/ada", `{"bytes": null}`, nil)); cleared.Limit != nil {
		t.Fatalf("after clearing: %+v", cleared)
	}
	c["ada"].want(201, "POST", "/v1/sites", page(t), nil)
	if all := decode[[]quotaResult](t, admin.want(200, "GET", "/v1/quota", nil, nil)); len(all) != 6 {
		t.Fatalf("admin sees %d quotas, want 4 users and 2 teams", len(all))
	}
}

func equalJSON(a, b map[string]any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

func TestAdminSetsQuota(t *testing.T) {
	s, ts, admin := testServer(t)
	ctx := context.Background()
	if err := s.Host.Meta.CreateUser(ctx, "ada", "Ada", TokenHash("ada-token")); err != nil {
		t.Fatal(err)
	}
	apiClient{t, ts.URL, "ada-token"}.want(201, "POST", "/v1/sites", page(t), nil)
	c := jarClient(t)
	csrf := adminLogin(t, c, ts.URL, admin)
	dash := func() string {
		res, err := c.Get(ts.URL + "/admin")
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return string(b)
	}
	if d := dash(); !strings.Contains(d, `action="/admin/quotas/user/ada"`) || !strings.Contains(d, `<span class="q-usage">2 B</span>`) {
		t.Fatalf("dashboard lacks ada's usage or quota form:\n%s", d)
	}
	post := func(limit string) *http.Response {
		res, err := c.PostForm(ts.URL+"/admin/quotas/user/ada", url.Values{"csrf": {csrf}, "limit": {limit}})
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res
	}
	post("1MiB")
	qs, err := s.Host.Meta.Quotas(ctx, []domain.ProjectOwner{domain.UserOwner("ada")}, nil)
	if err != nil || qs[0].Limit == nil || *qs[0].Limit != 1<<20 {
		t.Fatalf("after the form: %+v %v", qs, err)
	}
	if d := dash(); !strings.Contains(d, `<span class="q-limit">1.0 MiB</span>`) {
		t.Fatalf("dashboard does not show the limit:\n%s", d)
	}
	if res := post("lots"); !strings.HasSuffix(res.Request.URL.String(), "/admin?err=quota_size") {
		t.Fatalf("bad size landed on %s", res.Request.URL)
	}
	post("")
	qs, _ = s.Host.Meta.Quotas(ctx, []domain.ProjectOwner{domain.UserOwner("ada")}, nil)
	if qs[0].Limit != nil {
		t.Fatalf("empty size left limit %d, want the default", *qs[0].Limit)
	}
}
