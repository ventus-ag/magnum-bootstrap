package clusterflannel

import (
	"context"

	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"

	"github.com/ventus-ag/magnum-bootstrap/internal/config"
	clustercilium "github.com/ventus-ag/magnum-bootstrap/internal/module/cluster-cilium"
	clusterhelm "github.com/ventus-ag/magnum-bootstrap/internal/module/cluster-helm"
	"github.com/ventus-ag/magnum-bootstrap/internal/module/kubecommon"
	"github.com/ventus-ag/magnum-bootstrap/internal/moduleapi"
)

type Module struct{}

type Resource struct {
	pulumi.ResourceState
}

func (Module) PhaseID() string { return "cluster-flannel" }

// Depends on cluster-rbac (not cluster-cleanup-deprecated): the replacement
// Helm flannel must be installed BEFORE the legacy kube-system flannel is
// removed, so cluster-cleanup-deprecated now depends on THIS module and runs
// after it. Reversing the old edge is what closes the CNI-outage window where
// the legacy CNI was deleted before its replacement existed.
//
// Depends on cluster-cilium for its verdict: a cluster asked for Cilium that
// cannot move yet keeps this release, one asked back to flannel that cannot
// move yet stays without it.
func (Module) Dependencies() []string { return []string{"cluster-rbac", "cluster-cilium"} }

func enabled(cfg config.Config) bool {
	return (cfg.Shared.NetworkDriver == config.FlannelDriver && !clustercilium.CiliumStays(cfg) &&
		!clustercilium.CiliumInTheWay()) || clustercilium.FlannelStays(cfg)
}

func (Module) Run(ctx context.Context, cfg config.Config, req moduleapi.Request) (moduleapi.Result, error) {
	return clusterhelm.RunNoop(ctx, cfg, req, enabled(cfg), "flannel", kubecommon.FlannelNamespace)
}

func (Module) Register(ctx *pulumi.Context, name string, heat *moduleapi.HeatParamsComponent, opts ...pulumi.ResourceOption) (pulumi.Resource, error) {
	cfg := heat.Cfg
	if !cfg.IsFirstMaster() || !enabled(cfg) {
		return clusterhelm.RegisterSkipped(ctx, "magnum:cluster:Flannel", name, opts...)
	}

	res := &Resource{}
	if err := ctx.RegisterComponentResource("magnum:cluster:Flannel", name, res, opts...); err != nil {
		return nil, err
	}
	childOpts := append(opts, pulumi.Parent(res))

	backend := cfg.Shared.FlannelBackend
	if backend == "" {
		backend = "vxlan"
	}

	podCIDR := cfg.Shared.FlannelNetworkCIDR
	if podCIDR == "" {
		podCIDR = cfg.Shared.PodsNetworkCIDR
	}

	// Only set podCidr and backend — let the chart handle image defaults.
	// Matches the bash script values.yaml which only sets these two fields.
	// Exception: CONTAINER_INFRA_PREFIX redirects the image repositories to
	// the mirror (tags stay chart defaults), consistent with coredns/cinder.
	flannelValues := map[string]interface{}{
		"backend": backend,
	}
	if prefix := cfg.Shared.ContainerInfraPrefix; prefix != "" {
		flannelValues["image"] = map[string]interface{}{
			"repository": prefix + "flannel",
		}
		flannelValues["image_cni_plugin"] = map[string]interface{}{
			"repository": prefix + "flannel-cni-plugin",
		}
	}
	_, err := clusterhelm.DeployHelmRelease(ctx, name+"-chart", clusterhelm.HelmReleaseArgs{
		ReleaseName: "flannel",
		Namespace:   kubecommon.FlannelNamespace,
		Chart:       "flannel",
		Version:     kubecommon.FlannelChartVersion,
		RepoURL:     kubecommon.FlannelChartRepo,
		Values: map[string]interface{}{
			"podCidr": podCIDR,
			"flannel": flannelValues,
		},
	}, childOpts...)
	if err != nil {
		return nil, err
	}

	if err := ctx.RegisterResourceOutputs(res, pulumi.Map{
		"networkDriver": pulumi.String("flannel"),
		"flannelTag":    pulumi.String(kubecommon.FlannelChartVersion),
	}); err != nil {
		return nil, err
	}
	return res, nil
}
