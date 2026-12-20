// Package wsproto is the JSON message protocol spoken over the quixiot
// WebSocket fleet (cmd/wsserver <-> cmd/wsfleet).
//
// Every WebSocket text message is one Message. The interactions are:
//
//	device -> server   telemetry       periodic sensor reading, ID = per-device sequence
//	server -> device   ack             acknowledges a telemetry ID (device measures RTT)
//	server -> device   command         server-initiated request, ID = command id
//	device -> server   command_result  reply to a command (server measures RTT)
//	device -> server   site_event      event for the device's site (motion, door, ...)
//	server -> device   site_event      the same event relayed to every other device at the site
//	server -> device   broadcast       fleet-wide announcement
//	server -> device   welcome         first message of a session: identity, site, cadence
//	server -> device   error           protocol complaint; the session stays open
//
// SentAt is the originator's wall clock in Unix nanoseconds. Within one host
// (the local simulation) it gives one-way latency for relayed messages; across
// hosts it would only be as good as clock sync.
package wsproto

import (
	"encoding/json"
	"errors"
	"fmt"
)

// MaxMessageBytes bounds a single message on both sides (SetReadLimit).
const MaxMessageBytes = 16 << 10

// Type discriminates Message.
type Type string

const (
	TypeWelcome       Type = "welcome"
	TypeTelemetry     Type = "telemetry"
	TypeAck           Type = "ack"
	TypeCommand       Type = "command"
	TypeCommandResult Type = "command_result"
	TypeSiteEvent     Type = "site_event"
	TypeBroadcast     Type = "broadcast"
	TypeError         Type = "error"
)

// Types lists every message type, for metric pre-registration and validation.
var Types = []Type{
	TypeWelcome, TypeTelemetry, TypeAck, TypeCommand,
	TypeCommandResult, TypeSiteEvent, TypeBroadcast, TypeError,
}

// CommandName is what the server asks a device to do.
type CommandName string

const (
	// CommandReadSensor asks for an immediate reading in the result.
	CommandReadSensor CommandName = "read_sensor"
	// CommandLocate asks the device to blink its LED (no-op in the sim).
	CommandLocate CommandName = "locate"
	// CommandSetInterval changes the device's telemetry cadence.
	CommandSetInterval CommandName = "set_interval"
	// CommandReboot makes the device close its session and reconnect after a
	// short delay — server-driven churn.
	CommandReboot CommandName = "reboot"
)

// Commands lists every command name.
var Commands = []CommandName{CommandReadSensor, CommandLocate, CommandSetInterval, CommandReboot}

// Message is the single envelope for all traffic. Only the fields relevant to
// Type are set; the rest are omitted from the JSON.
type Message struct {
	Type   Type   `json:"type"`
	ID     uint64 `json:"id,omitempty"`
	From   string `json:"from,omitempty"` // server-stamped sender on relayed site events
	Site   string `json:"site,omitempty"`
	SentAt int64  `json:"sent_at,omitempty"`

	Welcome *Welcome       `json:"welcome,omitempty"`
	Reading *Reading       `json:"reading,omitempty"`
	Command *Command       `json:"command,omitempty"`
	Result  *CommandResult `json:"result,omitempty"`
	Event   *Event         `json:"event,omitempty"`
	Text    string         `json:"text,omitempty"` // broadcast / error text
}

// Welcome is the server's first message on a session.
type Welcome struct {
	ClientID            string `json:"client_id"`
	Site                string `json:"site"`
	SitePeers           int    `json:"site_peers"`
	TelemetryIntervalMS int    `json:"telemetry_interval_ms"`
}

// Reading is one simulated sensor sample.
type Reading struct {
	TempC      float64 `json:"temp_c"`
	Humidity   float64 `json:"humidity"`
	BatteryPct float64 `json:"battery_pct"`
}

// Command is a server -> device request.
type Command struct {
	Name       CommandName `json:"name"`
	IntervalMS int         `json:"interval_ms,omitempty"`
}

// CommandResult is the device's reply to a Command (Message.ID matches).
type CommandResult struct {
	OK      bool     `json:"ok"`
	Detail  string   `json:"detail,omitempty"`
	Reading *Reading `json:"reading,omitempty"`
}

// Event is a site-scoped happening that peers at the same site receive.
type Event struct {
	Kind   string `json:"kind"`
	Detail string `json:"detail,omitempty"`
}

// Encode marshals msg after checking it carries the payload its Type needs.
func Encode(msg Message) ([]byte, error) {
	if err := msg.Validate(); err != nil {
		return nil, err
	}
	return json.Marshal(msg)
}

// Decode unmarshals and validates one message.
func Decode(data []byte) (Message, error) {
	var msg Message
	if err := json.Unmarshal(data, &msg); err != nil {
		return Message{}, fmt.Errorf("wsproto: decode: %w", err)
	}
	if err := msg.Validate(); err != nil {
		return Message{}, err
	}
	return msg, nil
}

// Validate checks that the payload matching Type is present.
func (m Message) Validate() error {
	switch m.Type {
	case TypeWelcome:
		if m.Welcome == nil {
			return errors.New("wsproto: welcome without payload")
		}
	case TypeTelemetry:
		if m.Reading == nil || m.ID == 0 {
			return errors.New("wsproto: telemetry needs id and reading")
		}
	case TypeAck:
		if m.ID == 0 {
			return errors.New("wsproto: ack needs id")
		}
	case TypeCommand:
		if m.Command == nil || m.ID == 0 {
			return errors.New("wsproto: command needs id and command")
		}
	case TypeCommandResult:
		if m.Result == nil || m.ID == 0 {
			return errors.New("wsproto: command_result needs id and result")
		}
	case TypeSiteEvent:
		if m.Event == nil || m.Event.Kind == "" {
			return errors.New("wsproto: site_event needs event kind")
		}
	case TypeBroadcast, TypeError:
		if m.Text == "" {
			return fmt.Errorf("wsproto: %s needs text", m.Type)
		}
	case "":
		return errors.New("wsproto: message type is required")
	default:
		return fmt.Errorf("wsproto: unknown message type %q", m.Type)
	}
	return nil
}
