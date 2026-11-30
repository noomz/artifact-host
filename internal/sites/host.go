package sites

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"log"
	"mime"
	"path"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/noomz/artifact-host/internal/blob"
	"github.com/noomz/artifact-host/internal/domain"
	"github.com/noomz/artifact-host/internal/meta"
)

// ReservedDir holds the server's own routes on content hosts, so a published
// file there could never be served.
const ReservedDir = "__ah"

type Host struct {
	Meta *meta.DB
	// Data is site-data.db, the documents of site data.
	Data      *meta.DataDB
	Blob      blob.Store
	Retention Retention
	// DefaultQuota is the limit of an owner with none of its own; nil is none.
	DefaultQuota *int64
	// Renderer draws thumbnails; nil turns them off.
	Renderer Renderer

	locks  siteLocks
	owners ownerLocks
	// sweepAfter is where the next data sweep starts (see sweepData).
	sweepMu    sync.Mutex
	sweepAfter domain.SiteID
	thumbs     thumbWorker
	now        func() time.Time
	lease      time.Duration
	// thumbCommit bounds how long a thumbnail commit holds the site lock.
	thumbCommit time.Duration
}

func New(m *meta.DB, d *meta.DataDB, b blob.Store) *Host {
	return &Host{Meta: m, Data: d, Blob: b, Retention: DefaultRetention, now: time.Now, lease: leaseTTL, thumbCommit: thumbCommitTTL}
}

type PublishIn struct {
	Name       *string
	Site       domain.SiteID
	Visibility domain.Visibility
	Team       domain.TeamID
	Files      []domain.File
	// Project and Folder place the artifact; both empty keeps an existing
	// artifact's place. Empty Thumbnails keeps the setting.
	Project    domain.NodeID
	Folder     domain.NodeID
	Thumbnails domain.Thumbnails
	// Data turns the site's data switch on or off once the version is
	// live; nil keeps it.
	Data *bool
}

type PublishOut struct {
	Site    domain.SiteID
	Version domain.VersionID
}

func (h *Host) Publish(ctx context.Context, actor domain.Principal, in PublishIn) (PublishOut, error) {
	if in.Name != nil {
		name, err := domain.NormalizeName(*in.Name)
		if err != nil {
			return PublishOut{}, err
		}
		in.Name = &name
	}
	files, err := NormalizeFiles(in.Files)
	if err != nil {
		return PublishOut{}, err
	}

	var existing *domain.Site
	var chain []domain.Node
	if in.Site != "" {
		s, err := h.Meta.Site(ctx, in.Site)
		if err != nil {
			return PublishOut{}, err
		}
		existing = &s
		if chain, err = h.Meta.Chain(ctx, domain.NodeID(s.ID)); err != nil {
			return PublishOut{}, err
		}
	}
	switch {
	case actor.User == "" && !actor.Admin:
		return PublishOut{}, domain.ErrUnauthorized
	case existing != nil && !domain.CanWrite(actor, chain):
		return PublishOut{}, domain.ErrForbidden
	}

	vis, team := in.Visibility, in.Team
	if vis == "" && team == "" {
		vis = domain.VisPublic
		if existing != nil {
			vis, team = existing.Visibility, existing.Team
		}
	}
	if err := vis.Check(team); err != nil {
		return PublishOut{}, err
	}
	place, err := h.placeArtifact(ctx, actor, chain, in)
	if err != nil {
		return PublishOut{}, err
	}

	commit := meta.Commit{Visibility: vis, Team: team, Name: in.Name, Data: in.Data}
	siteID := in.Site
	if existing != nil {
		// CommitVersion enforces V6 too. Checking here refuses before any
		// upload.
		exposed, err := h.exposesGrant(ctx, chain, vis, team, place.parent)
		if err != nil {
			return PublishOut{}, err
		}
		if exposed {
			return PublishOut{}, errPublicWithGrants
		}
		commit.Parent, commit.Thumbnails = place.parent, place.thumbs
	} else {
		if actor.User == "" {
			return PublishOut{}, domain.ErrUnauthorized
		}
		siteID = domain.SiteID(NewID())
		if err := h.Meta.InsertArtifact(ctx, domain.Site{
			ID:         siteID,
			Owner:      actor.User,
			Team:       team,
			Visibility: vis,
		}, place.parent, place.thumbs); err != nil {
			return PublishOut{}, err
		}
	}

	ver, err := h.publishVersion(ctx, siteID, files, commit)
	if err != nil {
		if existing == nil {
			h.forgetUnpublished(ctx, siteID)
		}
		return PublishOut{}, err
	}
	return PublishOut{Site: siteID, Version: ver}, nil
}

// exposesGrant reports whether republishing the artifact at the head of chain
// with vis and team, under parent unless it is "", would leave it with an
// active grant while effectively public (V6).
func (h *Host) exposesGrant(ctx context.Context, chain []domain.Node, vis domain.Visibility, team domain.TeamID, parent domain.NodeID) (bool, error) {
	active, err := h.Meta.HasActiveGrant(ctx, domain.SiteID(chain[0].ID), h.now())
	if err != nil || !active {
		return false, err
	}
	above := chain[1:]
	if parent != "" {
		if above, err = h.Meta.Chain(ctx, parent); err != nil {
			return false, err
		}
	}
	head := chain[0]
	head.Visibility, head.Team = vis, team
	return domain.EffectivePublic(append([]domain.Node{head}, above...)), nil
}

func (h *Host) Open(ctx context.Context, actor *domain.Principal, siteID domain.SiteID, filePath string) (io.ReadCloser, string, error) {
	s, err := h.Meta.Site(ctx, siteID)
	if err != nil {
		return nil, "", err
	}
	chain, err := h.Meta.Chain(ctx, domain.NodeID(s.ID))
	if err != nil {
		return nil, "", err
	}
	if err := readErr(actor, chain); err != nil {
		return nil, "", err
	}
	return h.OpenCurrent(ctx, s, filePath)
}

// readErr is why actor may not read the artifact at the head of chain, or
// nil. When only an ancestor denies, it is ErrNotFound, as for a node outside
// the actor's reach. When the artifact's own visibility denies, the answer is
// what it was before folders: ErrUnauthorized when anonymous, else
// ErrForbidden.
func readErr(actor *domain.Principal, chain []domain.Node) error {
	switch {
	case domain.Access(actor, chain, domain.NoGrant):
		return nil
	case domain.Access(actor, chain[:1], domain.NoGrant):
		return domain.ErrNotFound
	case actor == nil:
		return domain.ErrUnauthorized
	default:
		return domain.ErrForbidden
	}
}

// artifact loads a site's chain, or ErrNotFound when id names no site.
func (h *Host) artifact(ctx context.Context, id domain.SiteID) ([]domain.Node, error) {
	chain, err := h.Meta.Chain(ctx, domain.NodeID(id))
	if err != nil {
		return nil, err
	}
	if chain[0].Kind != domain.KindArtifact {
		return nil, domain.ErrNotFound
	}
	return chain, nil
}

// RenameSite sets or, with "", clears a site's name (V7: project owner or
// admin).
func (h *Host) RenameSite(ctx context.Context, actor domain.Principal, id domain.SiteID, name string) error {
	name, err := domain.NormalizeName(name)
	if err != nil {
		return err
	}
	chain, err := h.artifact(ctx, id)
	if err != nil {
		return err
	}
	if !domain.CanWrite(actor, chain) {
		return domain.ErrForbidden
	}
	return h.Meta.RenameSite(ctx, id, name)
}

// OpenCurrent reads a file from the site's live version. It checks no ACL: the
// caller must have authorized the read.
func (h *Host) OpenCurrent(ctx context.Context, s domain.Site, filePath string) (io.ReadCloser, string, error) {
	if s.Current == "" {
		return nil, "", domain.ErrNotFound
	}
	return h.openVersion(ctx, s.ID, s.Current, filePath)
}

// openVersion reads a file from one version of a site. It checks no ACL.
func (h *Host) openVersion(ctx context.Context, site domain.SiteID, ver domain.VersionID, filePath string) (io.ReadCloser, string, error) {
	filePath, err := CleanPath(filePath)
	if err != nil {
		return nil, "", err
	}
	if filePath == "" || strings.HasSuffix(filePath, "/") {
		filePath = "index.html"
	}
	r, ctype, err := h.Blob.Get(ctx, objectKey(site, ver, filePath))
	if err != nil {
		if err == blob.ErrNotFound {
			return nil, "", domain.ErrNotFound
		}
		return nil, "", err
	}
	if ctype == "" {
		ctype = typeFor(filePath)
	}
	return r, ctype, nil
}

func (h *Host) DeleteSite(ctx context.Context, id domain.SiteID) error {
	return h.deleteSite(ctx, id, false)
}

// forgetUnpublished removes a new artifact whose first publish failed, for
// whatever reason: its row, its node, and any file the upload left. Publish
// returned its id to no one, but its node was in the project's tree while
// the upload ran, so a publish that reached it meanwhile and committed
// keeps the site. ctx may be the failed request's cancelled one.
func (h *Host) forgetUnpublished(ctx context.Context, site domain.SiteID) {
	err := h.deleteSite(context.WithoutCancel(ctx), site, true)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		log.Printf("remove artifact %s after its first publish failed: %v", site, err)
	}
}

// deleteSite deletes a site, or with unpublished only one that has no
// current version. A delete that stops partway leaves the artifact marked
// deleting, and the reconciler finishes it.
func (h *Host) deleteSite(ctx context.Context, id domain.SiteID, unpublished bool) error {
	if id == "" {
		return domain.ErrInvalid
	}
	unlock := h.locks.lock(id)
	defer unlock()
	s, err := h.Meta.Site(ctx, id)
	if err != nil {
		return err
	}
	if unpublished && s.Current != "" {
		return nil
	}
	h.locks.stopUploads(id)
	h.cancelRender(id)
	// Publish, move, and grants refuse a deleting artifact from here on.
	if _, err := h.Meta.BeginDelete(ctx, domain.NodeID(id), true); err != nil {
		return err
	}
	if err := h.Blob.DeletePrefix(ctx, string(id)+"/"); err != nil {
		return err
	}
	// The owner's lock waits out a data write in flight and holds off the
	// next until the main-DB delete, after which a write finds no site
	// (site-data V11).
	_, unlockOwner, err := h.lockSiteOwner(ctx, id)
	if err != nil {
		return err
	}
	defer unlockOwner()
	if err := h.Meta.DeleteSite(ctx, id); err != nil {
		return err
	}
	// The site is gone, so the reconciler's sweep finishes a drop that
	// fails here.
	if err := h.Data.DropSite(ctx, id, dropChunk); err != nil {
		log.Printf("drop data of deleted site %s: %v", id, err)
	}
	return nil
}

func objectKey(site domain.SiteID, ver domain.VersionID, p string) string {
	return string(site) + "/" + string(ver) + "/" + p
}

func NewID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}

func NormalizeFiles(files []domain.File) ([]domain.File, error) {
	if len(files) == 0 {
		return nil, domain.ErrInvalid
	}
	out := make([]domain.File, 0, len(files))
	seen := map[string]struct{}{}
	hasIndex := false
	for _, f := range files {
		p, err := CleanPath(f.Path)
		if err != nil {
			return nil, err
		}
		if p == "" || p == ReservedDir || strings.HasPrefix(p, ReservedDir+"/") {
			return nil, domain.ErrInvalid
		}
		if _, dup := seen[p]; dup {
			return nil, domain.ErrInvalid
		}
		seen[p] = struct{}{}
		if p == "index.html" {
			hasIndex = true
		}
		body := f.Body
		if !utf8.Valid(body) && strings.HasPrefix(typeFor(p), "text/") {
			return nil, domain.ErrInvalid
		}
		ctype := f.ContentType
		if ctype == "" {
			ctype = typeFor(p)
		}
		out = append(out, domain.File{Path: p, Body: body, ContentType: ctype})
	}
	if !hasIndex {
		return nil, domain.ErrInvalid
	}
	return out, nil
}

func CleanPath(p string) (string, error) {
	p = strings.ReplaceAll(p, "\\", "/")
	p = strings.TrimPrefix(p, "/")
	if p == "" {
		return "", nil
	}
	if strings.Contains(p, "\x00") {
		return "", domain.ErrInvalid
	}
	clean := path.Clean(p)
	if clean == "." {
		return "", nil
	}
	if clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
		return "", domain.ErrInvalid
	}
	for _, part := range strings.Split(clean, "/") {
		if part == "" || part == "." || part == ".." {
			return "", domain.ErrInvalid
		}
	}
	return clean, nil
}

func typeFor(p string) string {
	t := mime.TypeByExtension(path.Ext(p))
	if t == "" {
		return "application/octet-stream"
	}
	return t
}
