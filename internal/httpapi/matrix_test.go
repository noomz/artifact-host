package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/noomz/artifact-host/internal/domain"
	"github.com/noomz/artifact-host/internal/sites"
)

// Placements in the matrix. Each is an artifact in project "Matrix" (inherit).
const (
	// open: public, directly in the project. Effectively public.
	open = "open"
	// grantedBehind: public, in an owner-only folder, with a share link.
	grantedBehind = "granted-behind-folder"
	// behind: public, in the same owner-only folder, with no grant.
	behind = "behind-folder"
	// ownGranted: owner-only itself, directly in the project, with a link.
	ownGranted = "owner-with-grant"
)

type matrixSite struct {
	id      domain.SiteID
	session string // a live link session for this site, or ""
}

// matrixFixture builds the four placements. With contentDomain false the
// server runs with ARTIFACT_HOST_CONTENT_DOMAIN empty.
func matrixFixture(t *testing.T, contentDomain bool) (*contentFixture, map[string]matrixSite) {
	t.Helper()
	f := newContentFixture(t)
	if !contentDomain {
		f.srv.ContentDomain = ""
		f.handler = f.srv.Handler()
	}
	ctx := context.Background()
	h := f.srv.Host
	project, err := h.CreateProject(ctx, f.owner, "Matrix", "", sites.Sharing{})
	if err != nil {
		t.Fatal(err)
	}
	closed, err := h.CreateFolder(ctx, f.owner, project.ID, "", "Closed", sites.Sharing{Visibility: domain.VisOwner})
	if err != nil {
		t.Fatal(err)
	}
	publish := func(parent domain.NodeID, vis domain.Visibility, grant bool) matrixSite {
		out, err := h.Publish(ctx, f.owner, sites.PublishIn{Folder: parent, Visibility: vis, Files: []domain.File{{Path: "index.html", Body: []byte("matrix page")}}})
		if parent == project.ID {
			out, err = h.Publish(ctx, f.owner, sites.PublishIn{Project: parent, Visibility: vis, Files: []domain.File{{Path: "index.html", Body: []byte("matrix page")}}})
		}
		if err != nil {
			t.Fatal(err)
		}
		s := matrixSite{id: out.Site}
		if grant {
			s.session = f.session(domain.GrantSession{Site: out.Site, Link: f.link(out.Site)})
		}
		return s
	}
	return f, map[string]matrixSite{
		open:          publish(project.ID, domain.VisPublic, false),
		grantedBehind: publish(closed.ID, domain.VisPublic, true),
		behind:        publish(closed.ID, domain.VisPublic, false),
		ownGranted:    publish(project.ID, domain.VisOwner, true),
	}
}

// V5, private-sharing V5, V13, V20: who reads which placement on which host.
// 302 is the /s/ redirect to the content host, 303 the content host's login
// redirect. A "grant" request carries a live link session cookie: its own
// site's when it has a grant, else another site's, which must not widen.
// HEAD answers with GET's status; the recorder keeps HEAD bodies, which a
// real server drops, so bodies are checked for GET only.
func TestEffectivePublicMatrix(t *testing.T) {
	want := map[bool]map[string]map[string]map[string]int{
		true: {
			"/s/": {
				"bearer": {open: 200, grantedBehind: 200, behind: 200, ownGranted: 200},
				"anon":   {open: 302, grantedBehind: 302, behind: 404, ownGranted: 302},
				"grant":  {open: 302, grantedBehind: 302, behind: 404, ownGranted: 302},
			},
			"content": {
				"bearer": {open: 200, grantedBehind: 200, behind: 404, ownGranted: 200},
				"anon":   {open: 200, grantedBehind: 303, behind: 404, ownGranted: 303},
				"grant":  {open: 200, grantedBehind: 200, behind: 404, ownGranted: 200},
			},
		},
		false: {
			"/s/": {
				"bearer": {open: 200, grantedBehind: 200, behind: 200, ownGranted: 200},
				"anon":   {open: 200, grantedBehind: 404, behind: 404, ownGranted: 401},
				"grant":  {open: 200, grantedBehind: 404, behind: 404, ownGranted: 401},
			},
			"content": {
				"bearer": {open: 404, grantedBehind: 404, behind: 404, ownGranted: 404},
				"anon":   {open: 404, grantedBehind: 404, behind: 404, ownGranted: 404},
				"grant":  {open: 404, grantedBehind: 404, behind: 404, ownGranted: 404},
			},
		},
	}
	cells := 0
	for _, cd := range []bool{true, false} {
		f, placed := matrixFixture(t, cd)
		for host, byWho := range want[cd] {
			for who, byPlace := range byWho {
				for place, code := range byPlace {
					s := placed[place]
					for _, method := range []string{http.MethodGet, http.MethodHead} {
						name := fmt.Sprintf("content-domain=%v %s %s %s %s", cd, host, method, who, place)
						q := contentReq{method: method, host: "artifacts.test", path: "/s/" + string(s.id) + "/"}
						if host == "content" {
							q.host, q.path = hostOf(s.id), "/"
						}
						switch who {
						case "bearer":
							q.bearer = f.token
						case "grant":
							q.cookie = s.session
							if q.cookie == "" {
								q.cookie = placed[grantedBehind].session
							}
						}
						w := f.do(q)
						cells++
						if w.Code != code {
							t.Errorf("%s: %d, want %d", name, w.Code, code)
							continue
						}
						switch {
						case code == 200 && method == http.MethodGet && w.Body.String() != "matrix page":
							t.Errorf("%s: body %q", name, w.Body)
						case code == 302 && !strings.HasPrefix(w.Header().Get("Location"), "https://"+hostOf(s.id)+"/"):
							t.Errorf("%s: Location %q", name, w.Header().Get("Location"))
						case code == 303 && !strings.HasPrefix(w.Header().Get("Location"), "/__ah/login?next="):
							t.Errorf("%s: Location %q", name, w.Header().Get("Location"))
						}
						if host == "content" && code == 200 {
							robots := w.Header().Get("X-Robots-Tag")
							public := place == open
							if public == (robots != "") || w.Header().Get("Cache-Control") == "" {
								t.Errorf("%s: public %v but X-Robots-Tag %q, Cache-Control %q", name, public, robots, w.Header().Get("Cache-Control"))
							}
						}
					}
				}
			}
		}
	}
	if cells != 2*2*3*4*2 {
		t.Fatalf("%d cells", cells)
	}
}
