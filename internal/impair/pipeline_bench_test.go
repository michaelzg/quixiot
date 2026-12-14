package impair

import (
	"testing"
	"time"
)

// flakyDirection mirrors configs/proxy-flaky.yaml: every impairment is active,
// so this exercises the full Enqueue -> schedule -> ReleaseReady path.
var flakyDirection = DirectionConfig{
	DropProbability:      0.15,
	DuplicateProbability: 0.01,
	ReorderProbability:   0.04,
	ReorderHold:          10 * time.Millisecond,
	Latency:              60 * time.Millisecond,
	Jitter:               50 * time.Millisecond,
	BandwidthBytesPerSec: 900000,
}

func benchmarkPipeline(b *testing.B, cfg DirectionConfig, hooks Hooks) {
	p, err := NewPipelineWithHooks(cfg, 1, hooks)
	if err != nil {
		b.Fatal(err)
	}
	pkt := make([]byte, 1200)
	now := time.Unix(0, 0)
	var ready [][]byte
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		// 1 packet every 100us (~96 Mbit/s offered), released as time advances,
		// so the queue holds a realistic backlog rather than growing forever.
		now = now.Add(100 * time.Microsecond)
		p.Enqueue(now, pkt)
		ready = p.AppendReady(ready[:0], now)
	}
}

func BenchmarkPipelinePassthrough(b *testing.B) {
	benchmarkPipeline(b, DirectionConfig{}, Hooks{})
}

func BenchmarkPipelineFlaky(b *testing.B) {
	benchmarkPipeline(b, flakyDirection, Hooks{})
}

func BenchmarkPipelineFlakyHooks(b *testing.B) {
	var n int
	benchmarkPipeline(b, flakyDirection, Hooks{
		OnDrop:      func() { n++ },
		OnDuplicate: func() { n++ },
		OnReorder:   func() { n++ },
		OnDelay:     func(time.Duration) { n++ },
	})
}
