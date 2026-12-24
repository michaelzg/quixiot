package roles

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"quixiot/internal/client"
	"quixiot/internal/metrics"
)

type SubscriberSession interface {
	Subscribe(ctx context.Context, topic string) error
	Messages() <-chan client.PubSubMessage
}

type Subscriber struct {
	Session SubscriberSession
	Topics  []string
	Logger  *slog.Logger
	Metrics *metrics.ClientMetrics
	// Uploads labels each message's latency by whether uploads ran while it
	// was in flight; nil means they always run.
	Uploads UploadState
}

// ErrSessionClosed is returned by Subscriber.Run when the pubsub session
// closes while the device still wants it.
var ErrSessionClosed = errors.New("subscriber: pubsub session closed")

func (s Subscriber) Run(ctx context.Context) error {
	if s.Session == nil {
		return fmt.Errorf("subscriber: session is required")
	}
	if len(s.Topics) == 0 {
		return fmt.Errorf("subscriber: at least one topic is required")
	}

	for _, topic := range s.Topics {
		if err := s.Session.Subscribe(ctx, topic); err != nil {
			return fmt.Errorf("subscriber: subscribe %s: %w", topic, err)
		}
		s.logger().Info("subscription active", "topic", topic)
	}

	counts := make(map[string]int)
	for {
		select {
		case <-ctx.Done():
			return nil
		case msg, ok := <-s.Session.Messages():
			if !ok {
				if ctx.Err() != nil {
					return nil
				}
				// The session ended under us: say so, so the device's other
				// roles stop and it reconnects instead of publishing into a
				// dead session. Over TCP, polls redial on their own and would
				// otherwise keep the device looking healthy.
				return ErrSessionClosed
			}
			counts[msg.Topic]++
			s.logger().Debug("received pubsub message",
				"topic", msg.Topic,
				"surface", msg.Surface,
				"bytes", len(msg.Payload),
				"count", counts[msg.Topic],
			)
			if s.Metrics != nil {
				if ts, ok := parseStampedPayload(string(msg.Payload)); ok {
					sent := time.Unix(0, ts)
					s.Metrics.PublishLatency.WithLabelValues(string(msg.Surface), metrics.TopicKind(msg.Topic), s.Uploads.label(sent)).
						Observe(time.Since(sent).Seconds())
				}
			}
		}
	}
}

func (s Subscriber) logger() *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}

func parseStampedPayload(raw string) (int64, bool) {
	for _, part := range strings.Split(raw, ";") {
		if !strings.HasPrefix(part, "ts=") {
			continue
		}
		ts, err := strconv.ParseInt(strings.TrimPrefix(part, "ts="), 10, 64)
		if err != nil {
			return 0, false
		}
		return ts, true
	}
	return 0, false
}
