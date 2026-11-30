package sites

import (
	"context"
	"slices"
	"strings"
	"sync"

	"github.com/noomz/artifact-host/internal/domain"
)

// siteLocks is the per-site lock of V12, keyed by site id. Publish admission
// and commit, prune, delete, backfill, and reconciler steps on a site run while
// holding it. It also tracks the site's uploads in flight, so delete can stop
// them before it removes the site's files and no put lands after.
type siteLocks struct {
	mu    sync.Mutex
	sites map[domain.SiteID]*siteSlot
}

type siteSlot struct {
	lock    sync.Mutex
	refs    int // lock holders and waiters plus tracked uploads; guarded by siteLocks.mu
	uploads map[*inflight]struct{}
}

type inflight struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func (l *siteLocks) acquire(id domain.SiteID) *siteSlot {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.sites == nil {
		l.sites = map[domain.SiteID]*siteSlot{}
	}
	s := l.sites[id]
	if s == nil {
		s = &siteSlot{uploads: map[*inflight]struct{}{}}
		l.sites[id] = s
	}
	s.refs++
	return s
}

func (l *siteLocks) release(id domain.SiteID, s *siteSlot) {
	l.mu.Lock()
	defer l.mu.Unlock()
	s.refs--
	if s.refs == 0 {
		delete(l.sites, id)
	}
}

// lock blocks until the caller holds the site's lock.
func (l *siteLocks) lock(id domain.SiteID) (unlock func()) {
	s := l.acquire(id)
	s.lock.Lock()
	return func() {
		s.lock.Unlock()
		l.release(id, s)
	}
}

// track registers an upload in flight. Call it while holding the site lock,
// and call finish once the upload has no put left running.
func (l *siteLocks) track(id domain.SiteID, cancel context.CancelFunc) (finish func()) {
	s := l.acquire(id)
	u := &inflight{cancel: cancel, done: make(chan struct{})}
	l.mu.Lock()
	s.uploads[u] = struct{}{}
	l.mu.Unlock()
	return func() {
		l.mu.Lock()
		delete(s.uploads, u)
		l.mu.Unlock()
		close(u.done)
		l.release(id, s)
	}
}

// stopUploads cancels the site's uploads in flight and waits until none has a
// put running. The caller holds the site lock, so no new upload can start.
func (l *siteLocks) stopUploads(id domain.SiteID) {
	l.mu.Lock()
	var running []*inflight
	if s := l.sites[id]; s != nil {
		for u := range s.uploads {
			running = append(running, u)
		}
	}
	l.mu.Unlock()
	for _, u := range running {
		u.cancel()
		<-u.done
	}
}

// ownerLocks is the per-owner lock of site-data V7. The main DB and the data
// DB share no transaction, so version admission and every data write hold
// the lock of the site's owner across read-check-write, which makes the
// owner's usage (main DB plus live data bytes) exact. Lock order: a site
// lock before any owner lock, never the reverse.
type ownerLocks struct {
	mu     sync.Mutex
	owners map[domain.ProjectOwner]*ownerSlot
}

type ownerSlot struct {
	lock sync.Mutex
	refs int // holders and waiters; guarded by ownerLocks.mu
}

// lock blocks until the caller holds the lock of every owner given. It takes
// them in one order whatever order they come in, so two callers that each
// need the same two owners, as a move from one owner to another does, never
// deadlock.
func (l *ownerLocks) lock(owners ...domain.ProjectOwner) (unlock func()) {
	owners = slices.Clone(owners)
	slices.SortFunc(owners, func(a, b domain.ProjectOwner) int { return strings.Compare(ownerKey(a), ownerKey(b)) })
	owners = slices.Compact(owners)
	l.mu.Lock()
	if l.owners == nil {
		l.owners = map[domain.ProjectOwner]*ownerSlot{}
	}
	slots := make([]*ownerSlot, len(owners))
	for i, o := range owners {
		s := l.owners[o]
		if s == nil {
			s = &ownerSlot{}
			l.owners[o] = s
		}
		s.refs++
		slots[i] = s
	}
	l.mu.Unlock()
	for _, s := range slots {
		s.lock.Lock()
	}
	return func() {
		for i := len(slots) - 1; i >= 0; i-- {
			slots[i].lock.Unlock()
		}
		l.mu.Lock()
		defer l.mu.Unlock()
		for i, s := range slots {
			if s.refs--; s.refs == 0 {
				delete(l.owners, owners[i])
			}
		}
	}
}

func ownerKey(o domain.ProjectOwner) string {
	if o.User() != "" {
		return "u:" + string(o.User())
	}
	return "t:" + string(o.Team())
}
