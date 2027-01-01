package roles_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"quixiot/internal/client"
	"quixiot/internal/metrics"
	"quixiot/internal/roles"
)

type fakePollerClient struct {
	stateCalls  int
	configCalls int
}

func (f *fakePollerClient) GetState(context.Context) (client.State, error) {
	f.stateCalls++
	return client.State{Version: "test", UptimeMillis: 42}, nil
}

func (f *fakePollerClient) GetConfig(context.Context, string) (client.DeviceConfig, error) {
	f.configCalls++
	return client.DeviceConfig{
		ClientID:            "device-123",
		PollIntervalSeconds: 5,
		TelemetryTopic:      "clients/device-123/telemetry",
		CommandTopic:        "clients/device-123/commands",
	}, nil
}

func TestPollerPollOnce(t *testing.T) {
	fake := &fakePollerClient{}
	poller := roles.Poller{
		Client:   fake,
		ClientID: "device-123",
		Interval: time.Second,
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	if err := poller.PollOnce(context.Background()); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if fake.stateCalls != 1 || fake.configCalls != 1 {
		t.Fatalf("unexpected calls: state=%d config=%d", fake.stateCalls, fake.configCalls)
	}
}

// failingPollerClient ends the device's context with each poll, as happens
// when its session is torn down around a request, and returns err.
type failingPollerClient struct {
	fakePollerClient
	cancel context.CancelFunc
	err    error
}

func (f *failingPollerClient) GetState(context.Context) (client.State, error) {
	f.cancel()
	return client.State{}, f.err
}

// The first poll counts like any other, and so does one that a dying
// connection cut off. Only a poll the device itself called off does not.
func TestPollerCountsFailures(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want float64
	}{
		{"connection died", errors.New("timeout: no recent network activity"), 1},
		{"device stopped", context.Canceled, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			m := metrics.NewClient("")
			poller := roles.Poller{
				Client:   &failingPollerClient{cancel: cancel, err: tc.err},
				ClientID: "device-123",
				Interval: time.Hour, // only the first poll runs
				Logger:   slog.New(slog.DiscardHandler),
				Metrics:  m,
			}
			if err := poller.Run(ctx); err != nil {
				t.Fatalf("Run: %v", err)
			}
			if got := testutil.ToFloat64(m.Failures.WithLabelValues("poll")); got != tc.want {
				t.Errorf("poll failures = %v, want %v", got, tc.want)
			}
		})
	}
}
