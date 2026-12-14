package broker

import (
	"fmt"
	"io"
	"log/slog"
	"sync"
	"syscall"
	"testing"
	"time"

	"quixiot/internal/metrics"
	"quixiot/internal/wire"
)

func benchmarkPublish(b *testing.B, subscribers int, withMetrics bool) {
	var m *metrics.ServerMetrics
	if withMetrics {
		m = metrics.NewServer()
	}
	br := New(slog.New(slog.NewTextHandler(io.Discard, nil)), m)
	var wg sync.WaitGroup
	sessions := make([]*Session, subscribers)
	for i := range sessions {
		s := &Session{
			broker:      br,
			clientID:    fmt.Sprintf("c%d", i),
			outDatagram: make(chan outboundDatagram, outDatagramDepth),
			outStream:   make(chan outboundStream, outStreamDepth),
			subs:        make(map[string]struct{}),
		}
		sessions[i] = s
		br.subscribe(s, "fleet/telemetry")
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Mirror datagramWriter: turn each queued item into wire bytes.
			for item := range s.outDatagram {
				_ = datagramBytes(item)
			}
		}()
	}
	frame := wire.Frame{Kind: wire.KindPub, Topic: "fleet/telemetry", Payload: make([]byte, 128)}
	b.ReportAllocs()
	cpuStart := processCPU()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		br.Publish(frame, SurfaceDatagram)
	}
	b.StopTimer()
	// Publisher plus all subscriber writer goroutines.
	b.ReportMetric(float64(processCPU()-cpuStart)/float64(b.N), "cpu-ns/op")
	for _, s := range sessions {
		close(s.outDatagram)
	}
	wg.Wait()
}

func BenchmarkPublish1Sub(b *testing.B)            { benchmarkPublish(b, 1, true) }
func BenchmarkPublish64Subs(b *testing.B)          { benchmarkPublish(b, 64, true) }
func BenchmarkPublish64SubsNoMetrics(b *testing.B) { benchmarkPublish(b, 64, false) }

// BenchmarkPublishParallel publishes from many goroutines at once, the shape
// of a fleet where every device's datagramReader calls Publish concurrently.
func BenchmarkPublishParallel(b *testing.B) {
	m := metrics.NewServer()
	br := New(slog.New(slog.NewTextHandler(io.Discard, nil)), m)
	const topics = 64
	var wg sync.WaitGroup
	var sessions []*Session
	for i := 0; i < topics; i++ {
		s := &Session{
			broker:      br,
			outDatagram: make(chan outboundDatagram, outDatagramDepth),
			outStream:   make(chan outboundStream, outStreamDepth),
			subs:        make(map[string]struct{}),
		}
		sessions = append(sessions, s)
		br.subscribe(s, fmt.Sprintf("clients/c%d/commands", i))
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range s.outDatagram {
			}
		}()
	}
	frames := make([]wire.Frame, topics)
	for i := range frames {
		frames[i] = wire.Frame{Kind: wire.KindPub, Topic: fmt.Sprintf("clients/c%d/commands", i), Payload: make([]byte, 64)}
	}
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			br.Publish(frames[i%topics], SurfaceDatagram)
			i++
		}
	})
	b.StopTimer()
	for _, s := range sessions {
		close(s.outDatagram)
	}
	wg.Wait()
}

// datagramBytes is what datagramWriter does to a queued item before sending.
func datagramBytes(item outboundDatagram) []byte {
	return item.data
}

func processCPU() time.Duration {
	var ru syscall.Rusage
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

// BenchmarkPublishStream64Subs fans a command (stream surface) out to 64
// subscribers whose writers do what streamWriter does with each item.
func BenchmarkPublishStream64Subs(b *testing.B) {
	br := New(slog.New(slog.NewTextHandler(io.Discard, nil)), metrics.NewServer())
	var wg sync.WaitGroup
	sessions := make([]*Session, 64)
	for i := range sessions {
		s := &Session{
			broker:      br,
			outDatagram: make(chan outboundDatagram, outDatagramDepth),
			outStream:   make(chan outboundStream, outStreamDepth),
			subs:        make(map[string]struct{}),
		}
		sessions[i] = s
		br.subscribe(s, "fleet/commands")
		wg.Add(1)
		go func() {
			defer wg.Done()
			for item := range s.outStream {
				_ = writeStreamItem(io.Discard, item)
			}
		}()
	}
	frame := wire.Frame{Kind: wire.KindPub, Topic: "fleet/commands", Payload: make([]byte, 64)}
	b.ReportAllocs()
	cpuStart := processCPU()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		br.Publish(frame, SurfaceStream)
	}
	b.StopTimer()
	b.ReportMetric(float64(processCPU()-cpuStart)/float64(b.N), "cpu-ns/op")
	for _, s := range sessions {
		close(s.outStream)
	}
	wg.Wait()
}

// writeStreamItem is what streamWriter does to a queued item on its stream.
func writeStreamItem(w io.Writer, item outboundStream) error {
	_, err := w.Write(item.data)
	return err
}
