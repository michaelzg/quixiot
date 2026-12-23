package roles

import (
	"time"

	"quixiot/internal/metrics"
)

// UploadState reports whether a device's uploads were running at any point
// between since and now: "on" or "off", the uploads label of poll and pubsub
// latencies. Over a single TCP connection a lost upload segment holds up
// whatever is queued behind it, so latencies measured while no upload ran
// are the control for that effect. A nil UploadState always says "on".
type UploadState func(since time.Time) string

func (u UploadState) label(since time.Time) string {
	if u == nil {
		return metrics.UploadsOn
	}
	return u(since)
}
