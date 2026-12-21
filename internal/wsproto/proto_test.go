package wsproto

import (
	"strings"
	"testing"
)

func TestEncodeDecodeRoundTrip(t *testing.T) {
	in := Message{
		Type:    TypeTelemetry,
		ID:      42,
		SentAt:  1_700_000_000_000_000_000,
		Reading: &Reading{TempC: 21.5, Humidity: 40.25, BatteryPct: 99},
	}
	data, err := Encode(in)
	if err != nil {
		t.Fatal(err)
	}
	// Unused payload fields stay off the wire.
	for _, absent := range []string{"welcome", "command", "result", "event", "text", "from", "site"} {
		if strings.Contains(string(data), `"`+absent+`"`) {
			t.Errorf("encoded telemetry contains %q: %s", absent, data)
		}
	}
	out, err := Decode(data)
	if err != nil {
		t.Fatal(err)
	}
	if out.Type != in.Type || out.ID != in.ID || out.SentAt != in.SentAt || *out.Reading != *in.Reading {
		t.Fatalf("round trip: got %+v want %+v", out, in)
	}
}

func TestValidateRequiresTheMatchingPayload(t *testing.T) {
	valid := []Message{
		{Type: TypeWelcome, Welcome: &Welcome{ClientID: "client00001"}},
		{Type: TypeTelemetry, ID: 1, Reading: &Reading{}},
		{Type: TypeAck, ID: 1},
		{Type: TypeCommand, ID: 1, Command: &Command{Name: CommandLocate}},
		{Type: TypeCommandResult, ID: 1, Result: &CommandResult{OK: true}},
		{Type: TypeSiteEvent, Event: &Event{Kind: "motion"}},
		{Type: TypeBroadcast, Text: "hello"},
		{Type: TypeError, Text: "nope"},
	}
	if len(valid) != len(Types) {
		t.Fatalf("every type needs a valid example: have %d, types %d", len(valid), len(Types))
	}
	for _, m := range valid {
		if err := m.Validate(); err != nil {
			t.Errorf("%s: %v", m.Type, err)
		}
	}
	invalid := []Message{
		{},
		{Type: "gossip", Text: "x"},
		{Type: TypeWelcome},
		{Type: TypeTelemetry, Reading: &Reading{}},
		{Type: TypeTelemetry, ID: 1},
		{Type: TypeAck},
		{Type: TypeCommand, ID: 1},
		{Type: TypeCommandResult, ID: 1},
		{Type: TypeSiteEvent, Event: &Event{}},
		{Type: TypeBroadcast},
	}
	for _, m := range invalid {
		if err := m.Validate(); err == nil {
			t.Errorf("%+v validated", m)
		}
	}
	if _, err := Decode([]byte(`not json`)); err == nil {
		t.Error("decoded garbage")
	}
}
