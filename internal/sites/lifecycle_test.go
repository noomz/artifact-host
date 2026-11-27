package sites

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/noomz/artifact-host/internal/blob"
	"github.com/noomz/artifact-host/internal/domain"
	"github.com/noomz/artifact-host/internal/meta"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func withClock(h *Host) *clock {
	c := &clock{t: time.Now()}
	h.now = c.now
	return c
}

// gatedBlob blocks the first Put after arm until release, or until the put's
// context ends, which then writes nothing.
type gatedBlob struct {
	blob.Store
	armed   atomic.Bool
	started chan struct{}
	gate    chan struct{}
}

func gate(store blob.Store) *gatedBlob {
	g := &gatedBlob{Store: store, started: make(chan struct{}), gate: make(chan struct{})}
	g.armed.Store(true)
	return g
}

func (g *gatedBlob) Put(ctx context.Context, key string, body []byte, ctype string) error {
	if g.armed.CompareAndSwap(true, false) {
		close(g.started)
		select {
		case <-g.gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return g.Store.Put(ctx, key, body, ctype)
}

// failingPut fails the nth Put.
type failingPut struct {
	blob.Store
	n     int
	count atomic.Int32
}

func (f *failingPut) Put(ctx context.Context, key string, body []byte, ctype string) error {
	if int(f.count.Add(1)) == f.n {
		return errors.New("s3 down")
	}
	return f.Store.Put(ctx, key, body, ctype)
}

func pages(n int) []domain.File {
	files := html()
	for i := 1; i < n; i++ {
		files = append(files, domain.File{Path: "p" + string(rune('a'+i)) + ".html", Body: []byte("page")})
	}
	return files
}

func objects(t *testing.T, h *Host, prefix string) []string {
	t.Helper()
	objs, err := h.Blob.List(context.Background(), prefix)
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, o := range objs {
		keys = append(keys, o.Key)
	}
	sort.Strings(keys)
	return keys
}

func versions(t *testing.T, h *Host, site domain.SiteID) []meta.Version {
	t.Helper()
	vs, err := h.Meta.SiteVersions(context.Background(), site)
	if err != nil {
		t.Fatal(err)
	}
	return vs
}

func current(t *testing.T, h *Host, site domain.SiteID) domain.VersionID {
	t.Helper()
	s, err := h.Meta.Site(context.Background(), site)
	if err != nil {
		t.Fatal(err)
	}
	return s.Current
}

// committedIDs lists the site's committed versions and checks each has files
// in S3 and no other version prefix holds any.
func committedIDs(t *testing.T, h *Host, site domain.SiteID) []domain.VersionID {
	t.Helper()
	var ids []domain.VersionID
	want := map[string]bool{}
	for _, v := range versions(t, h, site) {
		if v.State != domain.VersionCommitted {
			t.Fatalf("version %s is %s", v.ID, v.State)
		}
		ids = append(ids, v.ID)
		want[string(v.ID)] = true
		if len(objects(t, h, objectKey(site, v.ID, ""))) == 0 {
			t.Fatalf("committed version %s has no files", v.ID)
		}
	}
	for _, k := range objects(t, h, string(site)+"/") {
		ver, _, _ := strings.Cut(strings.TrimPrefix(k, string(site)+"/"), "/")
		if !want[ver] {
			t.Fatalf("object %s belongs to no committed version", k)
		}
	}
	return ids
}

func publishN(t *testing.T, h *Host, actor domain.Principal, site domain.SiteID, n int) (domain.SiteID, domain.VersionID) {
	t.Helper()
	var ver domain.VersionID
	for i := 0; i < n; i++ {
		out, err := h.Publish(context.Background(), actor, PublishIn{Site: site, Visibility: domain.VisPublic, Files: pages(3)})
		if err != nil {
			t.Fatal(err)
		}
		site, ver = out.Site, out.Version
	}
	return site, ver
}

func TestLifecyclePublishRecordsSeqBytesAndFiles(t *testing.T) {
	h, actor := setup(t)
	site, first := publishN(t, h, actor, "", 1)
	_, second := publishN(t, h, actor, site, 1)
	vs := versions(t, h, site)
	if len(vs) != 2 || vs[0].ID != second || vs[1].ID != first || vs[0].Seq != 2 || vs[1].Seq != 1 {
		t.Fatalf("versions %+v", vs)
	}
	files, err := h.Meta.VersionFiles(context.Background(), second)
	if err != nil {
		t.Fatal(err)
	}
	var sum int64
	for _, f := range files {
		sum += f.Size
	}
	if len(files) != 3 || files[0].Path != "index.html" || files[0].ContentType != "text/html; charset=utf-8" {
		t.Fatalf("files %+v", files)
	}
	if vs[0].Bytes == nil || *vs[0].Bytes != sum || sum != int64(len("<h1>hi</h1>")+8) {
		t.Fatalf("bytes %v, files sum %d", vs[0].Bytes, sum)
	}
	if current(t, h, site) != second {
		t.Fatal("second publish not current")
	}
}

func TestLifecycleFailedPutAbandonsAndDeletesFiles(t *testing.T) {
	h, actor := setup(t)
	site, good := publishN(t, h, actor, "", 1)
	h.Blob = &failingPut{Store: h.Blob, n: 2}
	if _, err := h.Publish(context.Background(), actor, PublishIn{Site: site, Files: pages(3)}); err == nil {
		t.Fatal("publish succeeded with a failed put")
	}
	vs := versions(t, h, site)
	if len(vs) != 2 || vs[0].State != domain.VersionAbandoned {
		t.Fatalf("versions %+v", vs)
	}
	if keys := objects(t, h, objectKey(site, vs[0].ID, "")); len(keys) != 0 {
		t.Fatalf("failed version left %v", keys)
	}
	if current(t, h, site) != good {
		t.Fatal("failed publish changed current")
	}
}

// A password set while the upload runs passes Publish's early check, so the
// commit refuses the public visibility and the version must end abandoned.
func TestLifecycleGrantRefusalAbandonsVersion(t *testing.T) {
	h, actor := setup(t)
	ctx := context.Background()
	out, err := h.Publish(ctx, actor, PublishIn{Visibility: domain.VisOwner, Files: html()})
	if err != nil {
		t.Fatal(err)
	}
	g := gate(h.Blob)
	h.Blob = g
	errc := make(chan error, 1)
	go func() {
		_, err := h.Publish(ctx, actor, PublishIn{Site: out.Site, Visibility: domain.VisPublic, Files: html()})
		errc <- err
	}()
	<-g.started
	if err := h.Meta.SetSitePassword(ctx, domain.SitePassword{ID: "p", Site: out.Site, Hash: "$argon2id$x"}); err != nil {
		t.Fatal(err)
	}
	close(g.gate)
	if err := <-errc; !errors.Is(err, errPublicWithGrants) {
		t.Fatalf("public publish with password: %v", err)
	}
	vs := versions(t, h, out.Site)
	if vs[0].State != domain.VersionAbandoned || len(objects(t, h, objectKey(out.Site, vs[0].ID, ""))) != 0 {
		t.Fatalf("refused version %+v kept files", vs[0])
	}
	if s, _ := h.Meta.Site(ctx, out.Site); s.Visibility != domain.VisOwner || s.Current != out.Version {
		t.Fatalf("refused publish changed the site: %+v", s)
	}
}

func TestLifecycleLostLeaseStopsUpload(t *testing.T) {
	h, actor := setup(t)
	ctx := context.Background()
	site, live := publishN(t, h, actor, "", 1)
	h.lease = 30 * time.Millisecond
	g := gate(h.Blob)
	h.Blob = g
	errc := make(chan error, 1)
	go func() {
		_, err := h.Publish(ctx, actor, PublishIn{Site: site, Files: pages(3)})
		errc <- err
	}()
	<-g.started
	var ver domain.VersionID
	for _, v := range versions(t, h, site) {
		if v.State == domain.VersionUploading {
			ver = v.ID
		}
	}
	// The reconciler abandons it, as it would after a stall past the lease.
	if ok, err := h.Meta.AbandonVersion(ctx, ver, time.Now()); err != nil || !ok {
		t.Fatalf("abandon: %v %v", ok, err)
	}
	select {
	case err := <-errc:
		if !errors.Is(err, meta.ErrLeaseLost) {
			t.Fatalf("publish after lost lease: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("upload kept running after its lease was lost")
	}
	if keys := objects(t, h, objectKey(site, ver, "")); len(keys) != 0 {
		t.Fatalf("lost upload left %v", keys)
	}
	if current(t, h, site) != live {
		t.Fatal("lost upload became current")
	}
}

func TestLifecyclePruneKeepsNewestN(t *testing.T) {
	h, actor := setup(t)
	h.Retention = Retention{Keep: 5, Prune: true}
	site, last := publishN(t, h, actor, "", 7)
	ids := committedIDs(t, h, site)
	if len(ids) != 5 || ids[0] != last || current(t, h, site) != last {
		t.Fatalf("kept %v, last %s", ids, last)
	}
	for i, v := range versions(t, h, site) {
		if v.Seq != int64(7-i) {
			t.Fatalf("kept seq %d at %d, want the newest", v.Seq, i)
		}
	}
}

func TestLifecycleKeepVersionsOne(t *testing.T) {
	h, actor := setup(t)
	h.Retention = Retention{Keep: 1, Prune: true}
	site, last := publishN(t, h, actor, "", 3)
	if ids := committedIDs(t, h, site); len(ids) != 1 || ids[0] != last {
		t.Fatalf("kept %v, want only %s", ids, last)
	}
	if _, _, err := h.Open(context.Background(), nil, site, ""); err != nil {
		t.Fatalf("current unreadable after prune: %v", err)
	}
}

// Two publishes of one site whose uploads finish in reverse order: the later
// commit wins current, and prune still leaves N.
func TestLifecycleReverseOrderPublishesEndAtN(t *testing.T) {
	h, actor := setup(t)
	h.Retention = Retention{Keep: 2, Prune: true}
	ctx := context.Background()
	site, _ := publishN(t, h, actor, "", 1)
	g := gate(h.Blob)
	h.Blob = g
	type result struct {
		out PublishOut
		err error
	}
	slow := make(chan result, 1)
	go func() {
		out, err := h.Publish(ctx, actor, PublishIn{Site: site, Files: pages(3)})
		slow <- result{out, err}
	}()
	<-g.started
	_, fast := publishN(t, h, actor, site, 1)
	close(g.gate)
	r := <-slow
	if r.err != nil {
		t.Fatal(r.err)
	}
	ids := committedIDs(t, h, site)
	if len(ids) != 2 || current(t, h, site) != r.out.Version {
		t.Fatalf("kept %v, current %s, slow %s fast %s", ids, current(t, h, site), r.out.Version, fast)
	}
	have := map[domain.VersionID]bool{ids[0]: true, ids[1]: true}
	if !have[fast] || !have[r.out.Version] {
		t.Fatalf("kept %v, want slow %s and fast %s", ids, r.out.Version, fast)
	}
}

func TestLifecycleDeleteStopsUploadInFlight(t *testing.T) {
	h, actor := setup(t)
	ctx := context.Background()
	site, _ := publishN(t, h, actor, "", 1)
	g := gate(h.Blob)
	h.Blob = g
	errc := make(chan error, 1)
	go func() {
		_, err := h.Publish(ctx, actor, PublishIn{Site: site, Files: pages(3)})
		errc <- err
	}()
	<-g.started
	if err := h.DeleteSite(ctx, site); err != nil {
		t.Fatal(err)
	}
	if err := <-errc; err == nil {
		t.Fatal("publish succeeded on a deleted site")
	}
	close(g.gate)
	if keys := objects(t, h, string(site)+"/"); len(keys) != 0 {
		t.Fatalf("deleted site has objects %v", keys)
	}
}

func TestLifecycleRetentionConfig(t *testing.T) {
	for _, tc := range []struct {
		keep, prune string
		want        Retention
		ok          bool
	}{
		{"", "", Retention{Keep: 5}, true},
		{"1", "on", Retention{Keep: 1, Prune: true}, true},
		{"12", "off", Retention{Keep: 12}, true},
		{"0", "", Retention{}, false},
		{"-1", "", Retention{}, false},
		{"five", "", Retention{}, false},
		{"", "yes", Retention{}, false},
	} {
		got, err := ParseRetention(tc.keep, tc.prune)
		if (err == nil) != tc.ok || got != tc.want {
			t.Errorf("ParseRetention(%q, %q) = %+v, %v", tc.keep, tc.prune, got, err)
		}
	}
}
