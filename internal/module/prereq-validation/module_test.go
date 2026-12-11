package prereqvalidation

import (
	"context"
	"strings"
	"testing"

	"github.com/ventus-ag/magnum-bootstrap/internal/config"
	"github.com/ventus-ag/magnum-bootstrap/internal/moduleapi"
)

// A nodepool may trail the control plane by a minor, so only a master refuses.
func TestCiliumNeedsASupportedKubernetesOnMasters(t *testing.T) {
	master := &config.MasterConfig{KubeAPIPrivateAddress: "10.0.0.5"}
	worker := &config.WorkerConfig{KubeMasterIP: "10.0.0.5"}
	for name, tc := range map[string]struct {
		driver, kubeTag string
		master          *config.MasterConfig
		worker          *config.WorkerConfig
		refused         bool
	}{
		"master below 1.30":  {config.CiliumDriver, "v1.29.14", master, nil, true},
		"master on 1.30":     {config.CiliumDriver, "v1.30.10", master, nil, false},
		"worker below 1.30":  {config.CiliumDriver, "v1.29.14", nil, worker, false},
		"flannel below 1.30": {"flannel", "v1.29.14", master, nil, false},
	} {
		cfg := config.Config{
			Shared: config.SharedConfig{
				NetworkDriver: tc.driver, KubeTag: tc.kubeTag, InstanceName: "c-node-0", Arch: "amd64",
			},
			Master: tc.master,
			Worker: tc.worker,
		}

		_, err := (Module{}).Run(context.Background(), cfg, moduleapi.Request{})

		if refused := err != nil && strings.Contains(err.Error(), "needs Kubernetes >= 1.30"); refused != tc.refused {
			t.Errorf("%s: Run error = %v, want refused = %v", name, err, tc.refused)
		}
		if !tc.refused && err != nil {
			t.Errorf("%s: Run failed: %v", name, err)
		}
	}
}
