package httpapi

import (
	"sync"
	"time"
)

// dataRate is a token bucket's refill per second and size.
type dataRate struct{ perSec, burst float64 }

// Site data rate limits (V8). A viewer is one grant session on one site.
// Reads and writes have their own buckets per viewer, and all writes to a
// site share one more, so many sessions cannot together flood its writes.
var (
	dataReadRate      = dataRate{10, 30}
	dataWriteRate     = dataRate{2, 20}
	dataSiteWriteRate = dataRate{20, 20}
)

const (
	// dataGateMax bounds the buckets held. A bucket refills within 10 s of
	// its last use and is then forgotten, so the cap is reached only by more
	// than dataGateMax viewers active within seconds; new ones then wait.
	dataGateMax = 1 << 16
	// dataGateSweepEvery spaces sweeps, so a full gate does not scan every
	// bucket on each request.
	dataGateSweepEvery = time.Second
)

type dataGate struct {
	mu        sync.Mutex
	now       func() time.Time
	buckets   map[string]*dataBucket
	lastSweep time.Time
}

type dataBucket struct {
	rate   dataRate
	tokens float64
	at     time.Time
}

func newDataGate() *dataGate {
	return &dataGate{now: time.Now, buckets: map[string]*dataBucket{}}
}

func (b *dataBucket) refill(now time.Time) {
	b.tokens = min(b.rate.burst, b.tokens+now.Sub(b.at).Seconds()*b.rate.perSec)
	b.at = now
}

// allow takes one token from each bucket the request counts against, or
// none and reports how long until all have one.
func (g *dataGate) allow(site, viewer string, write bool) (time.Duration, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	type want struct {
		key  string
		rate dataRate
	}
	wants := []want{{"r|" + site + "|" + viewer, dataReadRate}}
	if write {
		wants = []want{{"w|" + site + "|" + viewer, dataWriteRate}, {"W|" + site, dataSiteWriteRate}}
	}
	var wait time.Duration
	bs := make([]*dataBucket, len(wants))
	for i, w := range wants {
		b := g.buckets[w.key]
		if b == nil {
			if !g.room(now) {
				return time.Second, false
			}
			b = &dataBucket{rate: w.rate, tokens: w.rate.burst, at: now}
			g.buckets[w.key] = b
		}
		b.refill(now)
		if b.tokens < 1 {
			wait = max(wait, time.Duration((1-b.tokens)/b.rate.perSec*float64(time.Second)))
		}
		bs[i] = b
	}
	if wait > 0 {
		return wait, false
	}
	for _, b := range bs {
		b.tokens--
	}
	return 0, true
}

// room reports whether a new bucket fits, first forgetting full buckets,
// which behave the same as ones never made. The caller holds g.mu.
func (g *dataGate) room(now time.Time) bool {
	if len(g.buckets) < dataGateMax {
		return true
	}
	if now.Sub(g.lastSweep) < dataGateSweepEvery {
		return false
	}
	g.lastSweep = now
	for k, b := range g.buckets {
		if b.refill(now); b.tokens >= b.rate.burst {
			delete(g.buckets, k)
		}
	}
	return len(g.buckets) < dataGateMax
}
