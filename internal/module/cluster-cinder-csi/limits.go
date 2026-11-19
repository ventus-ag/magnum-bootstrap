package clustercindercsi

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/ventus-ag/magnum-bootstrap/internal/config"
	"github.com/ventus-ag/magnum-bootstrap/internal/host"
	clusterhelm "github.com/ventus-ag/magnum-bootstrap/internal/module/cluster-helm"
)

const (
	NodeConfigDir  = "/etc/kubernetes/cinder-csi"
	NodeConfigPath = NodeConfigDir + "/node.conf"

	nodeConfigMount  = "/etc/cinder-csi-node"
	nodePluginDS     = "openstack-cinder-csi-nodeplugin"
	cloudConfigName  = "cinder-csi-cloud-config"
	cinderDriverName = "cinder.csi.openstack.org"
)

func chartMinor(chartVersion string) int {
	parts := strings.SplitN(chartVersion, ".", 3)
	if len(parts) < 2 {
		return 0
	}
	minor, err := strconv.Atoi(parts[1])
	if err != nil {
		return 0
	}
	return minor
}

// nodeLocalLimitChart reports charts >= 2.33: they take node-only extraArgs
// and the plugin tolerates a missing second --cloud-config file.
func nodeLocalLimitChart(chartVersion string) bool {
	return chartMinor(chartVersion) >= 33
}

// NodeLocalLimits reports whether each node publishes its own attach limit via
// NodeConfigPath for the chart deployed at this Kubernetes version.
func NodeLocalLimits(kubeVersion string) bool {
	return nodeLocalLimitChart(config.LookupByKubeVersion(cinderCSIChartVersions, kubeVersion))
}

// fallbackVolumeLimit is the smallest virtio-blk hot-attach capacity of a node
// in this cluster: 32 i440fx slots minus host bridge, PIIX, VGA, NIC, root
// disk, balloon, RNG and the containerd volume (and the etcd volume).
func fallbackVolumeLimit(cfg config.Config) int {
	limit := 24
	if cfg.Master != nil && cfg.Master.EtcdVolumeSize > 0 {
		limit--
	}
	return limit
}

func cloudConfWithLimit(base string, limit int) string {
	return fmt.Sprintf("%s\n[BlockStorage]\nnode-volume-attach-limit=%d\n", base, limit)
}

func secretHasLimit(b64 string, limit int) bool {
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return false
	}
	want := fmt.Sprintf("node-volume-attach-limit=%d", limit)
	for line := range strings.SplitSeq(string(raw), "\n") {
		if strings.TrimSpace(line) == want {
			return true
		}
	}
	return false
}

// NodePluginSelector matches the node plugin pods in every supported chart.
const NodePluginSelector = "app=openstack-cinder-csi,component=nodeplugin"

type csiNode struct {
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Spec struct {
		Drivers []struct {
			Name        string `json:"name"`
			Allocatable *struct {
				Count *int `json:"count"`
			} `json:"allocatable"`
		} `json:"drivers"`
	} `json:"spec"`
}

// advertises reports whether the cinder driver is registered on the node and,
// if so, whether it publishes limit.
func (n csiNode) advertises(limit int) (registered, matches bool) {
	for _, d := range n.Spec.Drivers {
		if d.Name != cinderDriverName {
			continue
		}
		return true, d.Allocatable != nil && d.Allocatable.Count != nil && *d.Allocatable.Count == limit
	}
	return false, false
}

// NodePluginStale parses one CSINode; it is stale when the cinder driver is
// registered but does not publish limit. An empty document is not stale.
func NodePluginStale(raw []byte, limit int) (bool, error) {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return false, nil
	}
	var n csiNode
	if err := json.Unmarshal(raw, &n); err != nil {
		return false, err
	}
	registered, matches := n.advertises(limit)
	return registered && !matches, nil
}

// staleCSINodes lists nodes whose cinder driver does not publish limit.
func staleCSINodes(csinodeList []byte, limit int) ([]string, error) {
	var list struct {
		Items []csiNode `json:"items"`
	}
	if err := json.Unmarshal(csinodeList, &list); err != nil {
		return nil, err
	}
	var stale []string
	for _, item := range list.Items {
		if registered, matches := item.advertises(limit); registered && !matches {
			stale = append(stale, item.Metadata.Name)
		}
	}
	return stale, nil
}

// ensureStaticLimitApplied restarts stale node plugins on charts < 2.33 once
// the rendered secret carries the limit: kubelet reads it only at registration
// and those charts cannot roll pods on a secret change. The secret is updated
// by this run's Helm deploy, after Run, so the restart lands one reconcile later.
func ensureStaticLimitApplied(executor *host.Executor, limit int) (*host.Change, error) {
	kubectl := []string{"--kubeconfig=" + clusterhelm.AdminKubeconfig, "--request-timeout=30s"}
	b64, err := executor.RunCapture("kubectl", append(kubectl, "-n", "kube-system", "get", "secret", cloudConfigName, "-o", `jsonpath={.data.cloud\.conf}`)...)
	if err != nil || !secretHasLimit(b64, limit) {
		return nil, nil
	}
	out, err := executor.RunCapture("kubectl", append(kubectl, "get", "csinode", "-o", "json")...)
	if err != nil {
		return nil, err
	}
	stale, err := staleCSINodes([]byte(out), limit)
	if err != nil || len(stale) == 0 {
		return nil, err
	}
	for _, node := range stale {
		if err := executor.Run("kubectl", append(kubectl, "-n", "kube-system", "delete", "pod", "-l", NodePluginSelector,
			"--field-selector", "spec.nodeName="+node, "--wait=false", "--ignore-not-found")...); err != nil {
			return nil, err
		}
	}
	return &host.Change{Action: host.ActionRestart, Path: "daemonset/" + nodePluginDS,
		Summary: fmt.Sprintf("restart cinder-csi node plugin on %s to apply volume attach limit %d", strings.Join(stale, ", "), limit)}, nil
}
