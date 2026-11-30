package httpapi

import (
	"net/http"
	"sync"
	"testing"
	"time"
)

// liftSearchGate gives s a clock that moves one second per search, so tests
// that are not about the gate never spend a budget.
func liftSearchGate(s *Server) {
	var mu sync.Mutex
	now := time.Unix(1_000_000, 0)
	s.searches.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		now = now.Add(time.Second)
		return now
	}
}

func TestSearchGateOneAtATimePerCaller(t *testing.T) {
	g := newSearchGate()
	release, ok := g.acquire("user:ada")
	if !ok {
		t.Fatal("first search refused")
	}
	if _, ok := g.acquire("user:ada"); ok {
		t.Fatal("second concurrent search by the same caller admitted")
	}
	if r, ok := g.acquire("user:bob"); !ok {
		t.Fatal("another caller refused while ada searches")
	} else {
		r()
	}
	release()
	if r, ok := g.acquire("user:ada"); !ok {
		t.Fatal("search refused after the first ended")
	} else {
		r()
	}
}

func TestSearchGateRefillsAtTheRate(t *testing.T) {
	g := newSearchGate()
	now := time.Unix(1_000_000, 0)
	g.now = func() time.Time { return now }
	for i := range int(searchBurst) {
		r, ok := g.acquire("user:ada")
		if !ok {
			t.Fatalf("search %d of the burst refused", i+1)
		}
		r()
	}
	if _, ok := g.acquire("user:ada"); ok {
		t.Fatal("search past the burst admitted")
	}
	now = now.Add(time.Second / time.Duration(searchRate))
	r, ok := g.acquire("user:ada")
	if !ok {
		t.Fatal("search refused after one refill interval")
	}
	r()
	if _, ok := g.acquire("user:ada"); ok {
		t.Fatal("refill gave more than one search")
	}
}

func TestSearchGateSweepKeepsBusyAndSpentCallers(t *testing.T) {
	g := newSearchGate()
	now := time.Unix(1_000_000, 0)
	g.now = func() time.Time { return now }
	busy, _ := g.acquire("busy")
	defer busy()
	for range int(searchBurst) {
		r, _ := g.acquire("spent")
		r()
	}
	for i := len(g.m); i < searchGateSweep; i++ {
		r, _ := g.acquire(string(rune('a'+i%26)) + time.Duration(i).String())
		r()
	}
	// Idle callers were charged one search, so wait for them to refill.
	now = now.Add(time.Second / time.Duration(searchRate))
	if _, ok := g.acquire("new"); !ok {
		t.Fatal("new caller refused")
	}
	if _, ok := g.m["busy"]; !ok {
		t.Fatal("sweep forgot a caller with a search running")
	}
	if _, ok := g.m["spent"]; !ok {
		t.Fatal("sweep forgot a caller with a spent budget")
	}
	if len(g.m) > 3 {
		t.Fatalf("sweep left %d callers, want busy, spent, new", len(g.m))
	}
}

// One caller past its budget gets 429 with Retry-After, before any search
// runs; other callers are not affected.
func TestSearchHTTPRateLimitsPerCaller(t *testing.T) {
	s, c := teamClients(t)
	now := time.Unix(1_000_000, 0)
	s.searches.now = func() time.Time { return now }
	for range int(searchBurst) {
		c["ada"].want(http.StatusOK, "GET", "/v1/search?q=x", nil, nil)
	}
	code, _ := c["ada"].do("GET", "/v1/search?q=x", nil, nil)
	if code != http.StatusTooManyRequests {
		t.Fatalf("search past the burst: status %d, want 429", code)
	}
	c["bob"].want(http.StatusOK, "GET", "/v1/search?q=x", nil, nil)
	now = now.Add(time.Second)
	c["ada"].want(http.StatusOK, "GET", "/v1/search?q=x", nil, nil)
}
