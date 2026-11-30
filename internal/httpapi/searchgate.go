package httpapi

import (
	"sync"
	"time"
)

// Search shares ah's one DB connection with every page read, so one caller
// looping heavy searches would stall /s/ for everyone. Each caller may run
// one search at a time, and at most searchRate a second after a burst of
// searchBurst.
const (
	searchRate  = 5.0
	searchBurst = 10.0
	// searchGateSweep is the number of callers tracked before idle ones,
	// whose budget is full again, are forgotten.
	searchGateSweep = 4096
)

type searchGate struct {
	mu  sync.Mutex
	now func() time.Time
	m   map[string]*searchSlot
}

type searchSlot struct {
	busy   bool
	tokens float64
	at     time.Time
}

func newSearchGate() *searchGate {
	return &searchGate{now: time.Now, m: map[string]*searchSlot{}}
}

// refill brings s's budget up to now.
func (s *searchSlot) refill(now time.Time) {
	s.tokens = min(searchBurst, s.tokens+now.Sub(s.at).Seconds()*searchRate)
	s.at = now
}

// acquire admits one search by caller key, or reports false when the caller
// already has one running or has spent its budget. release ends the search.
func (g *searchGate) acquire(key string) (release func(), ok bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	s := g.m[key]
	if s == nil {
		if len(g.m) >= searchGateSweep {
			g.sweep(now)
		}
		s = &searchSlot{tokens: searchBurst, at: now}
		g.m[key] = s
	}
	s.refill(now)
	if s.busy || s.tokens < 1 {
		return nil, false
	}
	s.busy = true
	s.tokens--
	return func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		s.busy = false
	}, true
}

// sweep forgets callers with no search running and a full budget, which
// behave the same as callers never seen. The caller holds g.mu.
func (g *searchGate) sweep(now time.Time) {
	for k, s := range g.m {
		if s.refill(now); !s.busy && s.tokens >= searchBurst {
			delete(g.m, k)
		}
	}
}
