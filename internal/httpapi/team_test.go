package httpapi

import (
	"bytes"
	"context"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/noomz/artifact-host/internal/domain"
)

// teamClients makes users ada and bob in team "t", carol in team "s", and dan
// in no team. The server accepts grants, as if a content domain were set.
func teamClients(t *testing.T) (*Server, map[string]apiClient) {
	t.Helper()
	s, ts, _ := testServer(t)
	s.ContentDomain = contentZone
	ctx := context.Background()
	clients := map[string]apiClient{}
	for _, u := range []string{"ada", "bob", "carol", "dan"} {
		if err := s.Host.Meta.CreateUser(ctx, domain.UserID(u), u, TokenHash(u+"-token")); err != nil {
			t.Fatal(err)
		}
		clients[u] = apiClient{t, ts.URL, u + "-token"}
	}
	for team, members := range map[domain.TeamID][]domain.UserID{"t": {"ada", "bob"}, "s": {"carol"}} {
		if err := s.Host.Meta.CreateTeam(ctx, team, string(team)); err != nil {
			t.Fatal(err)
		}
		for _, m := range members {
			if err := s.Host.Meta.AddMember(ctx, team, m); err != nil {
				t.Fatal(err)
			}
		}
	}
	return s, clients
}

func page(t *testing.T) *bytes.Buffer {
	return tarBody(t, map[string]string{"index.html": "hi"})
}

// V7: any member of the owning team creates and writes in a team project,
// whoever created it; others do not.
func TestTeamProjectHTTP(t *testing.T) {
	_, c := teamClients(t)
	c["dan"].want(http.StatusForbidden, "POST", "/v1/projects", `{"name":"Ops","owner_team_id":"t"}`, nil)
	ops := decode[nodeResult](t, c["bob"].want(http.StatusCreated, "POST", "/v1/projects", `{"name":"Ops","owner_team_id":"t"}`, nil))
	if ops.OwnerTeam != "t" || ops.OwnerUser != "" || ops.Visibility != domain.VisInherit {
		t.Fatalf("team project %+v", ops)
	}
	docs := decode[nodeResult](t, c["ada"].want(http.StatusCreated, "POST", "/v1/projects/"+string(ops.ID)+"/folders", `{"name":"Docs","visibility":"owner"}`, nil))
	site := decode[map[string]string](t, c["ada"].want(http.StatusCreated, "POST", "/v1/sites", page(t), map[string]string{"Folder-Id": string(docs.ID), "Visibility": "owner"}))["id"]
	c["bob"].want(http.StatusOK, "GET", "/s/"+site+"/", nil, nil)
	c["bob"].want(http.StatusNoContent, "PATCH", "/v1/sites/"+site, `{"name":"Bob renamed it"}`, nil)
	c["bob"].want(http.StatusCreated, "POST", "/v1/sites", page(t), map[string]string{"Site-Id": site})
	c["bob"].want(http.StatusCreated, "POST", "/v1/sites/"+site+"/links", `{}`, nil)
	c["bob"].want(http.StatusNoContent, "PATCH", "/v1/projects/"+string(ops.ID), `{"name":"Ops 2"}`, nil)
	for _, outsider := range []string{"carol", "dan"} {
		c[outsider].want(http.StatusNotFound, "GET", "/v1/folders/"+string(docs.ID), nil, nil)
		c[outsider].want(http.StatusNotFound, "PATCH", "/v1/folders/"+string(docs.ID), `{"name":"x"}`, nil)
		c[outsider].want(http.StatusNotFound, "POST", "/v1/projects/"+string(ops.ID)+"/folders", `{"name":"x"}`, nil)
		c[outsider].want(http.StatusForbidden, "GET", "/s/"+site+"/", nil, nil)
		c[outsider].want(http.StatusForbidden, "POST", "/v1/sites", page(t), map[string]string{"Site-Id": site})
		c[outsider].want(http.StatusForbidden, "POST", "/v1/sites/"+site+"/links", `{}`, nil)
		if got := decode[[]*treeNode](t, c[outsider].want(http.StatusOK, "GET", "/v1/projects", nil, nil)); len(got) != 0 {
			t.Fatalf("%s sees %s", outsider, mustJSON(t, got))
		}
	}
}

// I.visibility: PATCH sets visibility and team on any node; omitted fields
// stay; inherit is for containers only; team needs a team that exists.
func TestVisibilityPatchHTTP(t *testing.T) {
	_, c := teamClients(t)
	ada := c["ada"]
	work := decode[nodeResult](t, ada.want(http.StatusCreated, "POST", "/v1/projects", `{"name":"Work"}`, nil))
	project := "/v1/projects/" + string(work.ID)
	ada.want(http.StatusBadRequest, "PATCH", project, `{"visibility":"team"}`, nil)
	ada.want(http.StatusBadRequest, "PATCH", project, `{"visibility":"team","team_id":"nope"}`, nil)
	ada.want(http.StatusBadRequest, "PATCH", project, `{"visibility":"owner","team_id":"s"}`, nil)
	ada.want(http.StatusBadRequest, "PATCH", project, `{"owner_team_id":"t"}`, nil)
	ada.want(http.StatusNoContent, "PATCH", project, `{"visibility":"team","team_id":"s"}`, nil)
	ada.want(http.StatusNoContent, "PATCH", project, `{"name":"Work 2"}`, nil)
	got := decode[[]nodeResult](t, ada.want(http.StatusOK, "GET", "/v1/projects", nil, nil))
	if len(got) != 1 || got[0].Visibility != domain.VisTeam || got[0].Team != "s" || got[0].Name != "Work 2" {
		t.Fatalf("after team %+v", got)
	}
	ada.want(http.StatusNoContent, "PATCH", project, `{"visibility":"owner"}`, nil)
	got = decode[[]nodeResult](t, ada.want(http.StatusOK, "GET", "/v1/projects", nil, nil))
	if got[0].Visibility != domain.VisOwner || got[0].Team != "" {
		t.Fatalf("after owner %+v", got[0])
	}

	site := decode[map[string]string](t, ada.want(http.StatusCreated, "POST", "/v1/sites", page(t), map[string]string{"Project-Id": string(work.ID)}))["id"]
	ada.want(http.StatusBadRequest, "PATCH", "/v1/sites/"+site, `{"visibility":"inherit"}`, nil)
	ada.want(http.StatusNoContent, "PATCH", "/v1/sites/"+site, `{"visibility":"team","team_id":"t"}`, nil)
	c["bob"].want(http.StatusNotFound, "GET", "/s/"+site+"/", nil, nil) // the owner-only project above still hides it
	ada.want(http.StatusNoContent, "PATCH", project, `{"visibility":"inherit"}`, nil)
	c["bob"].want(http.StatusOK, "GET", "/s/"+site+"/", nil, nil)
	c["dan"].want(http.StatusForbidden, "GET", "/s/"+site+"/", nil, nil)
	c["dan"].want(http.StatusNotFound, "PATCH", "/v1/sites/"+site, `{"visibility":"public"}`, nil)
}

// V6 and V7 through HTTP: a link on a public artifact in an owner-only folder
// blocks opening the folder; a sharing-team member reads but cannot write or
// grant; admin cannot grant.
func TestGrantRulesHTTP(t *testing.T) {
	_, c := teamClients(t)
	ada := c["ada"]
	work := decode[nodeResult](t, ada.want(http.StatusCreated, "POST", "/v1/projects", `{"name":"Work"}`, nil))
	closed := decode[nodeResult](t, ada.want(http.StatusCreated, "POST", "/v1/projects/"+string(work.ID)+"/folders", `{"name":"Closed","visibility":"owner"}`, nil))
	shared := decode[nodeResult](t, ada.want(http.StatusCreated, "POST", "/v1/projects/"+string(work.ID)+"/folders", `{"name":"Shared","visibility":"team","team_id":"s"}`, nil))
	inside := decode[map[string]string](t, ada.want(http.StatusCreated, "POST", "/v1/sites", page(t), map[string]string{"Folder-Id": string(closed.ID), "Visibility": "public"}))["id"]
	ada.want(http.StatusCreated, "POST", "/v1/sites/"+inside+"/links", `{}`, nil)
	body := ada.want(http.StatusBadRequest, "PATCH", "/v1/folders/"+string(closed.ID), `{"visibility":"public"}`, nil)
	if !strings.Contains(string(body), "remove password and links") {
		t.Fatalf("refusal says %q", body)
	}
	ada.want(http.StatusBadRequest, "PATCH", "/v1/sites/"+inside, `{"parent_id":"`+string(work.ID)+`"}`, nil)
	ada.want(http.StatusBadRequest, "POST", "/v1/sites", page(t), map[string]string{"Site-Id": inside, "Project-Id": string(work.ID)})

	open := decode[map[string]string](t, ada.want(http.StatusCreated, "POST", "/v1/sites", page(t), map[string]string{"Project-Id": string(work.ID), "Visibility": "public"}))["id"]
	ada.want(http.StatusBadRequest, "POST", "/v1/sites/"+open+"/links", `{}`, nil)

	sharedSite := decode[map[string]string](t, ada.want(http.StatusCreated, "POST", "/v1/sites", page(t), map[string]string{"Folder-Id": string(shared.ID), "Visibility": "public"}))["id"]
	carol := c["carol"]
	carol.want(http.StatusOK, "GET", "/v1/folders/"+string(shared.ID), nil, nil)
	carol.want(http.StatusOK, "GET", "/s/"+sharedSite+"/", nil, nil)
	carol.want(http.StatusForbidden, "PATCH", "/v1/folders/"+string(shared.ID), `{"name":"mine"}`, nil)
	carol.want(http.StatusForbidden, "PATCH", "/v1/sites/"+sharedSite, `{"visibility":"owner"}`, nil)
	carol.want(http.StatusForbidden, "POST", "/v1/sites/"+sharedSite+"/links", `{}`, nil)
	carol.want(http.StatusForbidden, "PUT", "/v1/sites/"+sharedSite+"/password", `{"password":"long enough"}`, nil)
	admin := apiClient{t, ada.base, "admintok"}
	admin.want(http.StatusForbidden, "POST", "/v1/sites/"+sharedSite+"/links", `{}`, nil)
	admin.want(http.StatusForbidden, "PUT", "/v1/sites/"+sharedSite+"/password", `{"password":"long enough"}`, nil)
	admin.want(http.StatusNoContent, "PATCH", "/v1/folders/"+string(shared.ID), `{"name":"Renamed by admin"}`, nil)
}

// listIDs returns the ids GET /v1/sites lists for c with query q.
func listIDs(t *testing.T, c apiClient, q string) []string {
	t.Helper()
	rows := decode[[]siteResult](t, c.want(http.StatusOK, "GET", "/v1/sites"+q, nil, nil))
	ids := []string{}
	for _, r := range rows {
		ids = append(ids, string(r.ID))
	}
	sort.Strings(ids)
	return ids
}

func wantIDs(t *testing.T, who, q string, got []string, want ...string) {
	t.Helper()
	if want == nil {
		want = []string{}
	}
	sort.Strings(want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s /v1/sites%s = %v, want %v", who, q, got, want)
	}
}

// V11: candidates and scope come from project ownership and sharing on the
// chain, never from who created a site; other users' public sites stay out
// (root V3).
func TestSitesListFollowsProjects(t *testing.T) {
	s, c := teamClients(t)
	ada, bob, carol, dan := c["ada"], c["bob"], c["carol"], c["dan"]
	publish := func(cl apiClient, headers map[string]string) string {
		return decode[map[string]string](t, cl.want(http.StatusCreated, "POST", "/v1/sites", page(t), headers))["id"]
	}

	ops := decode[nodeResult](t, bob.want(http.StatusCreated, "POST", "/v1/projects", `{"name":"Ops","owner_team_id":"t"}`, nil))
	byAda := publish(ada, map[string]string{"Project-Id": string(ops.ID), "Visibility": "owner"})
	mine := publish(ada, map[string]string{"Visibility": "owner"})
	work := decode[nodeResult](t, ada.want(http.StatusCreated, "POST", "/v1/projects", `{"name":"Work"}`, nil))
	shared := decode[nodeResult](t, ada.want(http.StatusCreated, "POST", "/v1/projects/"+string(work.ID)+"/folders", `{"name":"Shared","visibility":"team","team_id":"s"}`, nil))
	inherits := publish(ada, map[string]string{"Folder-Id": string(shared.ID), "Visibility": "public"})
	narrowed := publish(ada, map[string]string{"Folder-Id": string(shared.ID), "Visibility": "owner"})
	dansPublic := publish(dan, map[string]string{"Visibility": "public"})

	// bob did not create byAda, but his team owns its project.
	wantIDs(t, "bob", "", listIDs(t, bob, ""), byAda)
	wantIDs(t, "bob", "?scope=team", listIDs(t, bob, "?scope=team"), byAda)
	wantIDs(t, "bob", "?scope=owned", listIDs(t, bob, "?scope=owned"))
	// carol finds the public site shared with team s through its folder,
	// not the one that narrows itself to owner.
	wantIDs(t, "carol", "", listIDs(t, carol, ""), inherits)
	wantIDs(t, "carol", "?scope=team", listIDs(t, carol, "?scope=team"), inherits)
	wantIDs(t, "carol", "?scope=owned", listIDs(t, carol, "?scope=owned"))
	wantIDs(t, "dan", "", listIDs(t, dan, ""), dansPublic)
	wantIDs(t, "ada", "", listIDs(t, ada, ""), byAda, mine, inherits, narrowed)
	wantIDs(t, "ada", "?scope=owned", listIDs(t, ada, "?scope=owned"), mine, inherits, narrowed)
	wantIDs(t, "ada", "?scope=team", listIDs(t, ada, "?scope=team"), byAda)
	wantIDs(t, "ada", "?visibility=public", listIDs(t, ada, "?visibility=public"), inherits)

	// ada leaves team t. Having created byAda gives her nothing.
	if err := s.Host.Meta.RemoveMember(context.Background(), "t", "ada"); err != nil {
		t.Fatal(err)
	}
	ada = apiClient{t, ada.base, ada.token}
	wantIDs(t, "departed ada", "", listIDs(t, ada, ""), mine, inherits, narrowed)
	ada.want(http.StatusForbidden, "GET", "/s/"+byAda+"/", nil, nil)
	ada.want(http.StatusForbidden, "PATCH", "/v1/sites/"+byAda, `{"name":"still mine?"}`, nil)
	ada.want(http.StatusForbidden, "POST", "/v1/sites", page(t), map[string]string{"Site-Id": byAda})
	ada.want(http.StatusForbidden, "POST", "/v1/sites/"+byAda+"/links", `{}`, nil)
	ada.want(http.StatusNotFound, "PATCH", "/v1/sites/"+byAda, `{"visibility":"public"}`, nil)
	wantIDs(t, "bob", "", listIDs(t, bob, ""), byAda)
}

// V22: DELETE /v1/sites/{id} answers 404 to who cannot find the site and 403
// to who finds but may not write it.
func TestDeleteSiteHTTP(t *testing.T) {
	_, c := teamClients(t)
	ada := c["ada"]
	site := decode[map[string]string](t, ada.want(http.StatusCreated, "POST", "/v1/sites", page(t), map[string]string{"Visibility": "team", "Team-Id": "s"}))["id"]
	c["dan"].want(http.StatusNotFound, "DELETE", "/v1/sites/"+site, nil, nil)
	c["carol"].want(http.StatusForbidden, "DELETE", "/v1/sites/"+site, nil, nil)
	apiClient{t, ada.base, ""}.want(http.StatusUnauthorized, "DELETE", "/v1/sites/"+site, nil, nil)
	ada.want(http.StatusNoContent, "DELETE", "/v1/sites/"+site, nil, nil)
	ada.want(http.StatusNotFound, "GET", "/s/"+site+"/", nil, nil)
	ada.want(http.StatusNotFound, "DELETE", "/v1/sites/"+site, nil, nil)
}
