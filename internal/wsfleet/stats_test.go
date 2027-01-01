package wsfleet

import (
	"testing"
	"time"
)

func TestSummaryQuantilesNeverExceedMax(t *testing.T) {
	var h latencyHist
	for _, d := range []time.Duration{1001, 5001 * time.Nanosecond, 1024001 * time.Nanosecond} {
		h.Observe(d)
	}
	s := h.Snapshot().Summary()
	if s.P50 > s.P90 || s.P90 > s.P99 || s.P99 > s.Max {
		t.Fatalf("summary out of order: %+v", s)
	}
}
