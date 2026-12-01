package httpapi

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/noomz/artifact-host/internal/domain"
)

// The dashboard names each site's owner, falls back to the page title or
// "Untitled" for a site with no name, flags both sites of a copy, lists each
// site once however many versions it has, and keeps csrf on every form.
func TestAdminDashboardSites(t *testing.T) {
	s, ts, admin := testServer(t)
	ctx := context.Background()
	if err := s.Host.Meta.CreateUser(ctx, "ada", "Ada Lovelace", TokenHash("ada-token")); err != nil {
		t.Fatal(err)
	}
	ada := apiClient{t, ts.URL, "ada-token"}
	publish := func(files map[string]string) string {
		return decode[map[string]string](t, ada.want(http.StatusCreated, "POST", "/v1/sites", tarBody(t, files), nil))["id"]
	}
	same := map[string]string{"index.html": "<title>Studio &amp; dashboard</title>"}
	first, copy := publish(same), publish(same)
	untitled := publish(map[string]string{"index.html": "<h1>no title</h1>"})
	named := publish(map[string]string{"index.html": "<title>ignored</title>v1"})
	if err := s.Host.Meta.RenameSite(ctx, domain.SiteID(named), "Named site"); err != nil {
		t.Fatal(err)
	}
	ada.want(http.StatusCreated, "POST", "/v1/sites", tarBody(t, map[string]string{"index.html": "v2"}), map[string]string{"Site-Id": named})

	c := jarClient(t)
	adminLogin(t, c, ts.URL, admin)
	res, err := c.Get(ts.URL + "/admin")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	page := string(b)
	for _, want := range []string{
		`<div class="meta">Ada Lovelace · `,
		`<span class="fallback">Studio &amp; dashboard</span> <span class="faint mono">` + first[:8] + "</span>",
		`<span class="fallback">Untitled</span> <span class="faint mono">` + untitled[:8] + "</span>",
		"Same content as " + copy[:8],
		"Same content as " + first[:8],
		"<b>1</b><span>possible duplicate</span>",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("/admin lacks %q", want)
		}
	}
	for _, id := range []string{first, copy, untitled, named} {
		if n := strings.Count(page, `<div class="card site`+map[bool]string{true: " dup", false: ""}[id == first || id == copy]+`" data-id="`+id+`"`); n != 1 {
			t.Errorf("site %s has %d cards, want 1", id, n)
		}
		if n := strings.Count(page, `<template id="panel-`+id+`">`); n != 1 {
			t.Errorf("site %s has %d panels, want 1", id, n)
		}
	}
	if !strings.Contains(page, `<span class="dim">v2 · `) {
		t.Error("the republished site does not list its second version")
	}
	// Only the copied pair is flagged: two chips on cards, two in rows.
	if n := strings.Count(page, "Same content as "); n != 4 {
		t.Errorf("%d same-content chips, want 4", n)
	}
	forms := strings.Count(page, "<form")
	if fields := len(csrfFieldRE.FindAllString(page, -1)); forms == 0 || forms != fields {
		t.Errorf("%d forms, %d csrf fields", forms, fields)
	}
	if !strings.Contains(page, `pattern="`+first[:8]+`"`) {
		t.Error("delete does not ask for the site id prefix")
	}
}
