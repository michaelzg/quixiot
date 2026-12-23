package roles_test

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"quixiot/internal/client"
	"quixiot/internal/metrics"
	"quixiot/internal/roles"
)

type fakeUploaderClient struct {
	lastName string
	lastSize int64
	lastSeed int64
	calls    int
}

func (f *fakeUploaderClient) UploadDeterministic(context.Context, string, int64, int64) (client.UploadResult, error) {
	panic("use named method below")
}

func (f *fakeUploaderClient) Upload(ctx context.Context, name string, size int64, seed int64) (client.UploadResult, error) {
	f.calls++
	f.lastName = name
	f.lastSize = size
	f.lastSeed = seed
	return client.UploadResult{Bytes: size, SHA256: "ok", DurationMillis: 1}, nil
}

type uploaderAdapter struct{ *fakeUploaderClient }

func (a uploaderAdapter) UploadDeterministic(ctx context.Context, name string, size int64, seed int64) (client.UploadResult, error) {
	return a.fakeUploaderClient.Upload(ctx, name, size, seed)
}

func TestUploaderUploadOnce(t *testing.T) {
	fake := &fakeUploaderClient{}
	uploader := roles.Uploader{
		Client:   uploaderAdapter{fake},
		ClientID: "device-123",
		Interval: time.Second,
		Size:     1024,
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	if err := uploader.UploadOnce(context.Background(), 2); err != nil {
		t.Fatalf("UploadOnce: %v", err)
	}
	if fake.calls != 1 {
		t.Fatalf("calls: want 1 got %d", fake.calls)
	}
	if fake.lastName != "device-123-002.bin" {
		t.Fatalf("name: got %q", fake.lastName)
	}
	if fake.lastSize != 1024 {
		t.Fatalf("size: got %d", fake.lastSize)
	}
	if fake.lastSeed != 3 {
		t.Fatalf("seed: got %d", fake.lastSeed)
	}
}

// hangingClient accepts every request and never answers it.
type hangingClient struct{}

func (hangingClient) UploadDeterministic(ctx context.Context, _ string, _, _ int64) (client.UploadResult, error) {
	<-ctx.Done()
	return client.UploadResult{}, ctx.Err()
}

func (hangingClient) GetState(ctx context.Context) (client.State, error) {
	<-ctx.Done()
	return client.State{}, ctx.Err()
}

func (hangingClient) GetConfig(ctx context.Context, _ string) (client.DeviceConfig, error) {
	<-ctx.Done()
	return client.DeviceConfig{}, ctx.Err()
}

// A server that never answers must show up as failures, not as silence.
func TestTimeoutsCountHungRequestsAsFailures(t *testing.T) {
	m := metrics.NewClient(metrics.TransportQUIC)
	log := slog.New(slog.DiscardHandler)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = roles.Uploader{Client: hangingClient{}, ClientID: "d", Interval: 5 * time.Millisecond,
			Timeout: 5 * time.Millisecond, Logger: log, Metrics: m}.Run(ctx)
	}()
	go func() {
		_ = roles.Poller{Client: hangingClient{}, ClientID: "d", Interval: 5 * time.Millisecond,
			Timeout: 5 * time.Millisecond, Logger: log, Metrics: m}.Run(ctx)
	}()
	for _, role := range []string{"upload", "poll"} {
		deadline := time.Now().Add(10 * time.Second)
		for testutil.ToFloat64(m.Failures.WithLabelValues(role)) < 2 {
			if time.Now().After(deadline) {
				t.Fatalf("hung %ss were not counted as failures", role)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
}
