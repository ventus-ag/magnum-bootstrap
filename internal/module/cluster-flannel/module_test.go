package clusterflannel

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ventus-ag/magnum-bootstrap/internal/config"
)

func TestFlannelRunsWhereverItIsTheClusterNetwork(t *testing.T) {
	prev := config.AdoptedDriverFile
	config.AdoptedDriverFile = filepath.Join(t.TempDir(), "network-driver")
	t.Cleanup(func() { config.AdoptedDriverFile = prev })

	for name, tc := range map[string]struct {
		asked, committed string
		want             bool
	}{
		"flannel cluster":             {config.FlannelDriver, "", true},
		"Cilium asked, not taken":     {config.CiliumDriver, "", true},
		"Cilium cluster":              {config.CiliumDriver, "cilium\n", false},
		"flannel asked, Cilium stays": {config.FlannelDriver, "cilium\n", false},
		"returned to flannel":         {config.FlannelDriver, "flannel 1700000000\n", true},
	} {
		t.Run(name, func(t *testing.T) {
			_ = os.Remove(config.AdoptedDriverFile)
			if tc.committed != "" {
				if err := os.WriteFile(config.AdoptedDriverFile, []byte(tc.committed), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			cfg := config.Config{
				Shared: config.SharedConfig{NetworkDriver: tc.asked, InstanceName: "c-master-0"},
				Master: &config.MasterConfig{NumberOfMasters: 1},
			}
			if got := enabled(cfg); got != tc.want {
				t.Errorf("enabled = %v, want %v", got, tc.want)
			}
		})
	}
}
