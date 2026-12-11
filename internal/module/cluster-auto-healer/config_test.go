package clusterautohealer

import (
	"testing"

	"github.com/ventus-ag/magnum-bootstrap/internal/config"
	"gopkg.in/yaml.v3"
)

type healthCheck struct {
	Type   string `yaml:"type"`
	Params struct {
		UnhealthyDuration string `yaml:"unhealthy-duration"`
	} `yaml:"params"`
}

func TestHealerOutlastsAMasterReboot(t *testing.T) {
	var parsed struct {
		Healthcheck map[string][]healthCheck `yaml:"healthcheck"`
	}
	cfg := config.Config{Shared: config.SharedConfig{TrusteePassword: "p\"w\nx"}}
	if err := yaml.Unmarshal([]byte(healerConfig(cfg)), &parsed); err != nil {
		t.Fatalf("healer config is not YAML: %v", err)
	}
	want := map[string]string{"master": "5m", "worker": "1m"}
	for role, duration := range want {
		checks := parsed.Healthcheck[role]
		if len(checks) == 0 {
			t.Fatalf("%s: no health checks", role)
		}
		for _, c := range checks {
			if c.Params.UnhealthyDuration != duration {
				t.Errorf("%s %s: unhealthy-duration %q, want %q", role, c.Type, c.Params.UnhealthyDuration, duration)
			}
		}
	}
}

func TestConfigHashFollowsTheConfig(t *testing.T) {
	hash := func(trustID, password string) string {
		return configHash(config.Config{Shared: config.SharedConfig{TrustID: trustID, TrusteePassword: password}})
	}
	if a, b := hash("a", "x"), hash("b", "x"); a == b || len(a) != 64 {
		t.Errorf("config hashes %q and %q, want distinct sha256 hex", a, b)
	}
	if hash("a", "x") != hash("a", "y") {
		t.Error("config hash depends on the password")
	}
}
