// Package netem impairs a Linux network interface with tc netem, using the
// same named profiles as the user-space proxy (internal/impair).
//
// The proxy can only sit in front of UDP. To compare QUIC with TCP under
// identical loss, every transport runs in Docker behind netem instead: the
// fleet container shapes its egress (the to_server direction) and the
// server container shapes its own (to_client), so both directions see the
// profile. Only loss, delay, jitter and rate are mapped:
//
//   - loss: the proxy drops each packet independently with DropProbability;
//     netem "loss random" does the same.
//   - delay and jitter: the proxy waits Latency + U[0, Jitter]; netem waits
//     delay ± jitter, uniform. So delay = Latency + Jitter/2 and
//     jitter = Jitter/2 give the same mean and range.
//   - rate: the proxy shapes each device's flow on its own, netem shapes
//     the whole interface, which carries every device of the container, so
//     the rate is the per-device bandwidth times the device count (Scale).
//     With a rate set netem releases packets in order, as the proxy does.
//
// Duplication and reordering are left out: netem reorders by sending some
// packets early rather than holding them, and duplicates would count as
// delivered packets in the applied-loss figure. Neither is needed to show
// head-of-line blocking, which loss alone causes.
package netem

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"runtime"
	"strconv"
	"time"

	"quixiot/internal/impair"
)

// Direction names which way a rule shapes traffic.
type Direction string

const (
	ToServer Direction = "to_server" // applied on the fleet container
	ToClient Direction = "to_client" // applied on the server container
)

// DefaultLimit is netem's queue length in packets. netem's own default
// (1000) would tail-drop on the satellite profile, whose 640 ms delay keeps
// many packets queued; a long queue keeps loss to the configured random loss.
const DefaultLimit = 10000

// Rule is one direction's netem setting.
type Rule struct {
	Direction Direction
	Delay     time.Duration // mean one-way delay
	Jitter    time.Duration // uniform ± around Delay
	LossRatio float64       // 0..1, independent per packet
	RateBits  int64         // bits per second for the interface; 0 = unshaped
	Limit     int           // queue length in packets
	Seed      uint64        // netem's PRNG seed, so loss draws repeat
}

// FromProfile maps one direction of a proxy profile to netem. scale is the
// number of devices sharing the interface (1 or more).
func FromProfile(p impair.Profile, dir Direction, scale int) (Rule, error) {
	if scale < 1 {
		return Rule{}, fmt.Errorf("netem: scale must be at least 1, got %d", scale)
	}
	var d impair.DirectionConfig
	var seedOffset uint64
	switch dir {
	case ToServer:
		d, seedOffset = p.ToServer, 1
	case ToClient:
		d, seedOffset = p.ToClient, 2
	default:
		return Rule{}, fmt.Errorf("netem: unknown direction %q", dir)
	}
	if d.DropProbability < 0 || d.DropProbability >= 1 {
		return Rule{}, fmt.Errorf("netem: loss %v out of range", d.DropProbability)
	}
	if d.Latency < 0 || d.Jitter < 0 || d.BandwidthBytesPerSec < 0 {
		return Rule{}, errors.New("netem: latency, jitter and bandwidth must be non-negative")
	}
	var seed uint64
	if p.Seed != 0 {
		seed = uint64(p.Seed)*10 + seedOffset
	}
	return Rule{
		Direction: dir,
		Delay:     d.Latency + d.Jitter/2,
		Jitter:    d.Jitter / 2,
		LossRatio: d.DropProbability,
		RateBits:  d.BandwidthBytesPerSec * 8 * int64(scale),
		Limit:     DefaultLimit,
		Seed:      seed,
	}, nil
}

// Args returns the netem options, as tc takes them after "netem".
func (r Rule) Args() []string {
	limit := r.Limit
	if limit <= 0 {
		limit = DefaultLimit
	}
	args := []string{"limit", strconv.Itoa(limit)}
	if r.Delay > 0 || r.Jitter > 0 {
		args = append(args, "delay", usec(r.Delay))
		if r.Jitter > 0 {
			args = append(args, usec(r.Jitter))
		}
	}
	if r.LossRatio > 0 {
		args = append(args, "loss", "random", strconv.FormatFloat(r.LossRatio*100, 'f', -1, 64)+"%")
	}
	if r.RateBits > 0 {
		args = append(args, "rate", strconv.FormatInt(r.RateBits, 10)+"bit")
	}
	if r.Seed != 0 {
		args = append(args, "seed", strconv.FormatUint(r.Seed, 10))
	}
	return args
}

// ReplaceCommand is the tc invocation that installs r as dev's root qdisc.
func ReplaceCommand(dev string, r Rule) []string {
	return append([]string{"qdisc", "replace", "dev", dev, "root", "netem"}, r.Args()...)
}

func usec(d time.Duration) string {
	return strconv.FormatInt(d.Microseconds(), 10) + "us"
}

// InterfaceIn returns the name of the interface with an address in cidr:
// the container's data network, as opposed to its management network.
func InterfaceIn(cidr string) (string, error) {
	_, want, err := net.ParseCIDR(cidr)
	if err != nil {
		return "", fmt.Errorf("netem: parse subnet %q: %w", cidr, err)
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return "", fmt.Errorf("netem: list interfaces: %w", err)
	}
	for _, ifc := range ifaces {
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok && want.Contains(ipn.IP) {
				return ifc.Name, nil
			}
		}
	}
	return "", fmt.Errorf("netem: no interface has an address in %s", cidr)
}

// Apply installs r on dev and returns a function that removes it.
//
// It first caps dev's GSO to one segment. Linux TCP hands the qdisc
// multi-segment GSO packets, and netem drops a whole one at a time, which
// would turn one loss into a burst for TCP but not for QUIC (whose GSO the
// containers turn off with QUIC_GO_DISABLE_GSO). With one segment per GSO
// packet, every transport loses MTU-sized packets one at a time. The cap
// only reaches sockets that pick their route after it, so Apply must run
// before the process dials or listens.
func Apply(ctx context.Context, dev string, r Rule) (func(), error) {
	if runtime.GOOS != "linux" {
		return nil, fmt.Errorf("netem: tc netem needs Linux (this is %s); run it in the compare containers", runtime.GOOS)
	}
	if err := run(ctx, "ip", "link", "set", "dev", dev, "gso_max_segs", "1"); err != nil {
		return nil, err
	}
	if err := run(ctx, "tc", ReplaceCommand(dev, r)...); err != nil {
		return nil, err
	}
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = run(ctx, "tc", "qdisc", "del", "dev", dev, "root")
	}, nil
}

func run(ctx context.Context, name string, args ...string) error {
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("netem: %s %v: %w: %s", name, args, err, bytes.TrimSpace(out))
	}
	return nil
}

// Stats are the counters of a netem qdisc.
type Stats struct {
	SentPackets uint64 // packets netem passed on
	SentBytes   uint64
	Dropped     uint64 // packets netem dropped: random loss, plus any queue overflow
	Backlog     uint64 // packets queued right now
}

// LossRatio is the share of packets netem dropped.
func (s Stats) LossRatio() float64 {
	total := s.SentPackets + s.Dropped
	if total == 0 {
		return 0
	}
	return float64(s.Dropped) / float64(total)
}

// ParseStats reads the netem qdisc out of `tc -s -j qdisc show dev X`.
func ParseStats(out []byte) (Stats, error) {
	var qdiscs []struct {
		Kind    string `json:"kind"`
		Root    bool   `json:"root"`
		Bytes   uint64 `json:"bytes"`
		Packets uint64 `json:"packets"`
		Drops   uint64 `json:"drops"`
		Qlen    uint64 `json:"qlen"`
	}
	if err := json.Unmarshal(out, &qdiscs); err != nil {
		return Stats{}, fmt.Errorf("netem: parse tc stats: %w", err)
	}
	for _, q := range qdiscs {
		if q.Kind == "netem" {
			return Stats{SentPackets: q.Packets, SentBytes: q.Bytes, Dropped: q.Drops, Backlog: q.Qlen}, nil
		}
	}
	return Stats{}, errors.New("netem: no netem qdisc in tc output")
}

// ReadStats runs tc to read dev's netem counters.
func ReadStats(ctx context.Context, dev string) (Stats, error) {
	out, err := exec.CommandContext(ctx, "tc", "-s", "-j", "qdisc", "show", "dev", dev).Output()
	if err != nil {
		return Stats{}, fmt.Errorf("netem: tc stats for %s: %w", dev, err)
	}
	return ParseStats(out)
}
