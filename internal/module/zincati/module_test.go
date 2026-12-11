package zincati

import (
	"strings"
	"testing"

	"github.com/ventus-ag/magnum-bootstrap/internal/config"
)

func TestAutoUpgradeEnabledIsMasterOnly(t *testing.T) {
	node := func(role string, enabled bool) config.Config {
		return config.Config{Shared: config.SharedConfig{NodegroupRole: role, OSAutoUpgradeEnabled: enabled}}
	}
	customPool := node("gpu", true)
	customPool.Worker = &config.WorkerConfig{}

	cases := []struct {
		name string
		cfg  config.Config
		want bool
	}{
		{"master on", node("master", true), true},
		{"control-plane on", node("control-plane", true), true},
		{"master off", node("master", false), false},
		{"worker on", node("worker", true), false},
		{"custom-role pool on", customPool, false},
	}
	for _, c := range cases {
		if got := autoUpgradeEnabled(c.cfg); got != c.want {
			t.Errorf("%s: autoUpgradeEnabled = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestBuildConfigDisabledTurnsUpdatesOff(t *testing.T) {
	if got := buildConfig(false, "10.0.0.7"); !strings.Contains(got, "enabled = false") {
		t.Errorf("disabled config = %q, want updates off", got)
	}
	if got := buildConfig(true, "10.0.0.7"); !strings.Contains(got, `start_time = "01:10"`) {
		t.Errorf("enabled config = %q, want the IP-staggered window", got)
	}
}
