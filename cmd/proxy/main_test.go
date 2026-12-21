package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"quixiot/internal/metrics"
)

func TestLoadProfilePassthrough(t *testing.T) {
	profile, source, err := loadProfile("passthrough")
	if err != nil {
		t.Fatalf("loadProfile: %v", err)
	}
	if profile.Name != "passthrough" {
		t.Fatalf("profile name: want passthrough got %q", profile.Name)
	}
	if source != "builtin:passthrough" {
		t.Fatalf("profile source: want builtin:passthrough got %q", source)
	}
}

func TestLoadProfileNamed(t *testing.T) {
	profile, source, err := loadProfile("wifi-good")
	if err != nil {
		t.Fatalf("loadProfile: %v", err)
	}
	if profile.Name != "wifi-good" {
		t.Fatalf("profile name: want wifi-good got %q", profile.Name)
	}
	if source != "builtin:wifi-good" {
		t.Fatalf("profile source: got %q", source)
	}
}

func TestLoadProfileNamedFromUnrelatedWorkingDirectory(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	t.Chdir(t.TempDir())

	profile, source, err := loadProfile("flaky")
	if err != nil {
		t.Fatalf("loadProfile from temp dir: %v", err)
	}
	if profile.Name != "flaky" || source != "builtin:flaky" {
		t.Fatalf("loadProfile from temp dir: got name=%q source=%q", profile.Name, source)
	}

	t.Chdir(wd)
}

func TestResolveProfilePathYAML(t *testing.T) {
	raw := filepath.Join("configs", "custom.yaml")
	if got := resolveProfilePath(raw); got != raw {
		t.Fatalf("resolveProfilePath: want %q got %q", raw, got)
	}
}

func TestPublishProfileExportsSettings(t *testing.T) {
	profile, _, err := loadProfile("flaky")
	if err != nil {
		t.Fatalf("loadProfile: %v", err)
	}
	m := metrics.NewProxy()
	publishProfile(m, profile)

	if got := testutil.ToFloat64(m.ProfileInfo.WithLabelValues("flaky")); got != 1 {
		t.Fatalf("profile info: want 1 got %v", got)
	}
	// 2 directions x 7 settings.
	if got := testutil.CollectAndCount(m.ProfileSetting); got != 14 {
		t.Fatalf("profile settings: want 14 series got %d", got)
	}
	cases := []struct {
		direction, setting string
		want               float64
	}{
		{"to_server", "drop_ratio", 0.15},
		{"to_client", "latency_seconds", 0.06},
		{"to_client", "jitter_seconds", 0.05},
		{"to_server", "bandwidth_bytes_per_second", 900_000},
	}
	for _, c := range cases {
		got := testutil.ToFloat64(m.ProfileSetting.WithLabelValues("flaky", c.direction, c.setting))
		if got != c.want {
			t.Errorf("%s %s: want %v got %v", c.direction, c.setting, c.want, got)
		}
	}
}
