package wsfleet

import (
	"math"
	"sync/atomic"
	"time"
)

// latencyHist is a lock-free log-linear histogram: 8 buckets per power of two
// (~9% wide) from 1 µs to ~134 s. Every device goroutine records into it with
// one atomic add, and the reporter turns snapshots into percentiles without
// keeping individual samples — memory stays fixed however long the run is.
//
// Snapshots are plain arrays, so the reporter gets a per-interval view by
// subtracting the previous snapshot from the current one.
const (
	histSubBuckets = 8
	histMinNs      = 1000 // 1 µs
	histOctaves    = 27   // 1 µs * 2^27 ≈ 134 s
	histBuckets    = histOctaves * histSubBuckets
)

type latencyHist struct {
	counts [histBuckets]atomic.Uint64
	maxNs  atomic.Int64
}

type histSnapshot struct {
	counts [histBuckets]uint64
	maxNs  int64
}

func bucketOf(d time.Duration) int {
	ns := float64(d)
	if ns <= histMinNs {
		return 0
	}
	i := int(math.Log2(ns/histMinNs) * histSubBuckets)
	return min(i, histBuckets-1)
}

// bucketValue is the geometric midpoint of bucket i.
func bucketValue(i int) time.Duration {
	return time.Duration(histMinNs * math.Exp2((float64(i)+0.5)/histSubBuckets))
}

func (h *latencyHist) Observe(d time.Duration) {
	if d < 0 {
		d = 0
	}
	h.counts[bucketOf(d)].Add(1)
	for {
		cur := h.maxNs.Load()
		if int64(d) <= cur || h.maxNs.CompareAndSwap(cur, int64(d)) {
			return
		}
	}
}

func (h *latencyHist) Snapshot() histSnapshot {
	var s histSnapshot
	for i := range h.counts {
		s.counts[i] = h.counts[i].Load()
	}
	s.maxNs = h.maxNs.Load()
	return s
}

// Sub returns the observations recorded between prev and s. The max is not
// windowed (it stays the all-time max).
func (s histSnapshot) Sub(prev histSnapshot) histSnapshot {
	out := s
	for i := range out.counts {
		out.counts[i] -= prev.counts[i]
	}
	return out
}

func (s histSnapshot) Count() uint64 {
	var n uint64
	for _, c := range s.counts {
		n += c
	}
	return n
}

// Quantile estimates the q-th quantile (0 < q <= 1); zero when empty.
func (s histSnapshot) Quantile(q float64) time.Duration {
	total := s.Count()
	if total == 0 {
		return 0
	}
	rank := uint64(math.Ceil(q * float64(total)))
	rank = max(rank, 1)
	var seen uint64
	for i, c := range s.counts {
		seen += c
		if seen >= rank {
			return bucketValue(i)
		}
	}
	return bucketValue(histBuckets - 1)
}

// LatencySummary is the printable digest of a histogram.
type LatencySummary struct {
	Count uint64
	P50   time.Duration
	P90   time.Duration
	P99   time.Duration
	Max   time.Duration
}

func (s histSnapshot) Summary() LatencySummary {
	// A quantile is its bucket's midpoint, which can lie above the largest
	// sample; never report a p99 beyond the max.
	top := time.Duration(s.maxNs)
	return LatencySummary{
		Count: s.Count(),
		P50:   min(s.Quantile(0.50), top),
		P90:   min(s.Quantile(0.90), top),
		P99:   min(s.Quantile(0.99), top),
		Max:   top,
	}
}

// counterSet is a fixed set of named atomic counters. The map is built once
// and never written again, so concurrent lookups need no lock; only the
// counters themselves change.
type counterSet map[string]*atomic.Uint64

func newCounterSet(keys ...string) counterSet {
	cs := make(counterSet, len(keys)+1)
	for _, k := range keys {
		cs[k] = new(atomic.Uint64)
	}
	if _, ok := cs["other"]; !ok {
		cs["other"] = new(atomic.Uint64)
	}
	return cs
}

func (cs counterSet) Inc(key string) { cs.Add(key, 1) }

func (cs counterSet) Add(key string, n uint64) {
	c, ok := cs[key]
	if !ok {
		c = cs["other"]
	}
	c.Add(n)
}

func (cs counterSet) Snapshot() map[string]uint64 {
	out := make(map[string]uint64, len(cs))
	for k, c := range cs {
		if v := c.Load(); v > 0 {
			out[k] = v
		}
	}
	return out
}

func (cs counterSet) Total() uint64 {
	var n uint64
	for _, c := range cs {
		n += c.Load()
	}
	return n
}
