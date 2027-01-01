package metrics

import (
	"strings"
	"testing"
)

func TestTopicKind(t *testing.T) {
	for topic, want := range map[string]string{
		"clients/device00001/telemetry": "telemetry",
		"clients/device00001/commands":  "commands",
		"telemetry":                     "telemetry",
		"sites/site001/events":          "other",
		"":                              "other",
	} {
		if got := TopicKind(topic); got != want {
			t.Errorf("TopicKind(%q) = %q, want %q", topic, got, want)
		}
	}
}

func TestLatencyBucketsAreFineBetween10msAnd2s(t *testing.T) {
	var inBand int
	prev := 0.0
	for i, b := range LatencyBuckets {
		if b <= prev {
			t.Fatalf("bucket %d (%v) not above the previous (%v)", i, b, prev)
		}
		if b >= 0.01 && b <= 2 {
			inBand++
			if prev >= 0.01 && b/prev > 1.13 {
				t.Errorf("buckets %v and %v are more than 13%% apart", prev, b)
			}
		}
		prev = b
	}
	if inBand < 45 {
		t.Errorf("only %d buckets between 10 ms and 2 s", inBand)
	}
	if LatencyBuckets[len(LatencyBuckets)-1] < 30 {
		t.Errorf("top bucket %v s is too low for uploads on a bad link", LatencyBuckets[len(LatencyBuckets)-1])
	}
}

func TestNewClientLabelsEverySeriesWithItsTransport(t *testing.T) {
	m := NewClient(TransportH2)
	m.PollDuration.WithLabelValues(UploadsOn).Observe(0.1)
	m.PublishLatency.WithLabelValues("stream", "commands", UploadsOff).Observe(0.2)
	m.UploadDuration.Observe(1)
	m.Reconnects.Inc()
	mfs, err := m.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, mf := range mfs {
		if !strings.HasPrefix(mf.GetName(), "quixiot_client_") {
			continue
		}
		for _, metric := range mf.GetMetric() {
			seen++
			var got string
			for _, l := range metric.GetLabel() {
				if l.GetName() == "transport" {
					got = l.GetValue()
				}
			}
			if got != TransportH2 {
				t.Errorf("%s: transport label %q, want h2", mf.GetName(), got)
			}
		}
	}
	if seen < 5 {
		t.Fatalf("saw %d client series, want at least 5", seen)
	}
	if NewClient("").Transport != TransportQUIC {
		t.Error("empty transport should mean quic")
	}
}

// Percentiles are interpolated inside a bucket, so the buckets that hold a
// profile's delays and the servers' handler times must be narrow.
func TestServerAndProxyBucketsAreNarrow(t *testing.T) {
	for name, tc := range map[string]struct {
		buckets []float64
		ratio   float64
	}{
		"proxy delay": {delayBuckets, 1.11},
		"handler":     {handlerBuckets, 1.30},
		"websocket":   {wsLatencyBuckets, 1.25},
	} {
		for i := 1; i < len(tc.buckets); i++ {
			if r := tc.buckets[i] / tc.buckets[i-1]; r > tc.ratio {
				t.Errorf("%s: bucket %d is x%.2f wide, want <= x%.2f", name, i, r, tc.ratio)
				break
			}
		}
	}
}
