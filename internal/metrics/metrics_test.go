package metrics

import "testing"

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
