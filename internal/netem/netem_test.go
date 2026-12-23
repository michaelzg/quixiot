package netem

import (
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"quixiot/internal/impair"
)

func profile(t *testing.T, name string) impair.Profile {
	t.Helper()
	p, ok := impair.BuiltinProfile(name)
	if !ok {
		t.Fatalf("no builtin profile %q", name)
	}
	return p
}

func TestFromProfileMapsEveryBuiltinProfile(t *testing.T) {
	// The six profiles the proxy ships, mapped for one device per interface.
	// delay = latency + jitter/2 and jitter = jitter/2 keep the proxy's mean
	// and range; rate is bytes/s × 8.
	cases := []struct {
		name string
		want string
	}{
		{"passthrough", "limit 10000"},
		{"wifi-good", "limit 10000 delay 9500us 1500us loss random 0.2% rate 80000000bit seed 10011"},
		{"cellular-lte", "limit 10000 delay 42500us 7500us loss random 1% rate 20000000bit seed 20021"},
		{"cellular-3g", "limit 10000 delay 110000us 20000us loss random 3% rate 4400000bit seed 30031"},
		{"satellite", "limit 10000 delay 640000us 40000us loss random 0.5% rate 2000000bit seed 40041"},
		{"flaky", "limit 10000 delay 85000us 25000us loss random 15% rate 7200000bit seed 50051"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, err := FromProfile(profile(t, tc.name), ToServer, 1)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(r.Args(), " "); got != tc.want {
				t.Fatalf("args\n got %s\nwant %s", got, tc.want)
			}
		})
	}
}

func TestFromProfileKeepsTheProxyDelayRange(t *testing.T) {
	p := profile(t, "flaky")
	r, err := FromProfile(p, ToClient, 1)
	if err != nil {
		t.Fatal(err)
	}
	// The proxy delays by Latency + U[0, Jitter]: 60..110 ms on flaky.
	lo, hi := r.Delay-r.Jitter, r.Delay+r.Jitter
	if lo != p.ToClient.Latency || hi != p.ToClient.Latency+p.ToClient.Jitter {
		t.Fatalf("netem range %v..%v, proxy range %v..%v", lo, hi, p.ToClient.Latency, p.ToClient.Latency+p.ToClient.Jitter)
	}
	if r.LossRatio != p.ToClient.DropProbability {
		t.Fatalf("loss %v, want %v", r.LossRatio, p.ToClient.DropProbability)
	}
}

func TestFromProfileScalesRateByDevicesAndSeedsEachDirection(t *testing.T) {
	p := profile(t, "satellite")
	up, err := FromProfile(p, ToServer, 6)
	if err != nil {
		t.Fatal(err)
	}
	down, err := FromProfile(p, ToClient, 6)
	if err != nil {
		t.Fatal(err)
	}
	if up.RateBits != 6*250_000*8 {
		t.Fatalf("rate %d bit/s, want six devices of 250 kB/s", up.RateBits)
	}
	if up.Seed == down.Seed {
		t.Fatal("both directions share a seed, so their losses would line up")
	}
	if up.Delay != 640*time.Millisecond {
		t.Fatalf("delay %v", up.Delay)
	}
}

func TestFromProfileRejectsBadInput(t *testing.T) {
	p := profile(t, "flaky")
	if _, err := FromProfile(p, ToServer, 0); err == nil {
		t.Fatal("scale 0 accepted")
	}
	if _, err := FromProfile(p, "sideways", 1); err == nil {
		t.Fatal("unknown direction accepted")
	}
	p.ToServer.DropProbability = 1
	if _, err := FromProfile(p, ToServer, 1); err == nil {
		t.Fatal("loss of 100% accepted")
	}
}

func TestReplaceCommandInstallsRootNetem(t *testing.T) {
	r, err := FromProfile(profile(t, "flaky"), ToServer, 6)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(ReplaceCommand("eth1", r), " ")
	want := "qdisc replace dev eth1 root netem limit 10000 delay 85000us 25000us loss random 15% rate 43200000bit seed 50051"
	if got != want {
		t.Fatalf("command\n got %s\nwant %s", got, want)
	}
}

func TestParseStatsReadsTheNetemQdisc(t *testing.T) {
	// Trimmed `tc -s -j qdisc show dev eth1` output from iproute2 6.11.
	out := []byte(`[{"kind":"netem","handle":"8001:","root":true,"refcnt":2,
		"options":{"limit":10000,"delay":{"delay":0.085,"jitter":0.025},"loss-random":{"loss":0.15},"rate":{"rate":900000},"seed":50051},
		"bytes":123456,"packets":850,"drops":150,"overlimits":0,"requeues":0,"backlog":0,"qlen":3}]`)
	s, err := ParseStats(out)
	if err != nil {
		t.Fatal(err)
	}
	if s.SentPackets != 850 || s.Dropped != 150 || s.SentBytes != 123456 || s.Backlog != 3 {
		t.Fatalf("stats %+v", s)
	}
	if got := s.LossRatio(); got != 0.15 {
		t.Fatalf("loss ratio %v, want 0.15", got)
	}
	if _, err := ParseStats([]byte(`[{"kind":"noqueue","root":true}]`)); err == nil {
		t.Fatal("no error without a netem qdisc")
	}
}

func TestInterfaceInFindsLoopback(t *testing.T) {
	name, err := InterfaceIn("127.0.0.0/8")
	if err != nil {
		t.Fatal(err)
	}
	if name == "" {
		t.Fatal("empty interface name")
	}
	if _, err := InterfaceIn("203.0.113.0/24"); err == nil {
		t.Fatal("found an interface in TEST-NET-3")
	}
}

func TestCollectorExportsTheSettings(t *testing.T) {
	r, err := FromProfile(profile(t, "flaky"), ToClient, 6)
	if err != nil {
		t.Fatal(err)
	}
	reg := prometheus.NewRegistry()
	reg.MustRegister(NewCollector("eth1", "h2", "flaky", r))
	want := `
# HELP quixiot_netem_configured_loss_ratio Random loss netem is set to, 0..1.
# TYPE quixiot_netem_configured_loss_ratio gauge
quixiot_netem_configured_loss_ratio{dev="eth1",direction="to_client",transport="h2"} 0.15
# HELP quixiot_netem_profile_info The impair profile netem was set from (always 1).
# TYPE quixiot_netem_profile_info gauge
quixiot_netem_profile_info{dev="eth1",direction="to_client",profile="flaky",transport="h2"} 1
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want),
		"quixiot_netem_configured_loss_ratio", "quixiot_netem_profile_info"); err != nil {
		t.Fatal(err)
	}
}
