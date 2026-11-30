package httpapi

import (
	"strconv"
	"testing"
	"time"
)

// V8: the gate holds at most dataGateMax buckets. While every one is in use
// a new viewer waits; once they refill they are forgotten and it gets in.
func TestDataGateMemoryIsBounded(t *testing.T) {
	g := newDataGate()
	now := time.Now()
	g.now = func() time.Time { return now }
	for i := 0; i < dataGateMax; i++ {
		if _, ok := g.allow("site", strconv.Itoa(i), false); !ok {
			t.Fatalf("viewer %d refused before the cap", i)
		}
	}
	if wait, ok := g.allow("site", "new", false); ok || wait <= 0 {
		t.Fatalf("new viewer at the cap: ok %v wait %v, want refused with a wait", ok, wait)
	}
	if _, ok := g.allow("site", "0", false); !ok {
		t.Fatal("known viewer refused at the cap")
	}
	now = now.Add(10 * time.Second)
	if _, ok := g.allow("site", "new", false); !ok {
		t.Fatal("new viewer refused after the others refilled")
	}
	if n := len(g.buckets); n > 2 {
		t.Fatalf("%d buckets kept after the sweep, want only the active ones", n)
	}
}

// A refused write takes no token from either bucket, so a session at its
// own limit does not spend the site's budget.
func TestDataGateRefusalTakesNothing(t *testing.T) {
	g := newDataGate()
	now := time.Now()
	g.now = func() time.Time { return now }
	for i := 0; i < 20; i++ {
		g.allow("site", "a", true)
	}
	for i := 0; i < 5; i++ {
		if _, ok := g.allow("site", "a", true); ok {
			t.Fatal("write past the session's burst admitted")
		}
	}
	now = now.Add(time.Second)
	for i := 0; i < 20; i++ {
		if _, ok := g.allow("site", "b", true); !ok {
			t.Fatalf("site write %d refused; refusals of a spent the site's budget", i)
		}
	}
}
