package clusteroccm

import (
	"context"

	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"

	"github.com/ventus-ag/magnum-bootstrap/internal/config"
	"github.com/ventus-ag/magnum-bootstrap/internal/host"
	clusterhelm "github.com/ventus-ag/magnum-bootstrap/internal/module/cluster-helm"
	"github.com/ventus-ag/magnum-bootstrap/internal/moduleapi"
)

// occmChartVersions maps K8s minor version to the OCCM Helm chart version.
// Source: helm search repo cpo/openstack-cloud-controller-manager --versions
var occmChartVersions = map[string]string{
	"1.37": "2.37.1",
	"1.36": "2.36.5",
	"1.35": "2.35.0",
	"1.34": "2.34.2",
	"1.33": "2.33.1",
	"1.32": "2.32.0",
	"1.31": "2.31.3",
	"1.30": "2.30.5",
	"1.29": "2.29.3",
	"1.28": "2.28.5",
	"1.27": "2.27.6",
	"1.26": "2.26.5",
	"1.25": "2.25.1",
	"1.24": "2.24.0",
}

// occmImageTags maps Kubernetes minor version to the latest
// openstack-cloud-controller-manager image tag.
// Update: https://explore.ggcr.dev/?repo=registry.k8s.io%2Fprovider-os%2Fopenstack-cloud-controller-manager
var occmImageTags = map[string]string{
	"1.37": "v1.37.1",
	"1.36": "v1.36.0",
	"1.35": "v1.35.0",
	"1.34": "v1.34.1",
	"1.33": "v1.33.1",
	"1.32": "v1.32.1",
	"1.31": "v1.31.4",
	"1.30": "v1.30.3",
	"1.29": "v1.29.1",
	"1.28": "v1.28.3",
	"1.27": "v1.27.3",
	"1.26": "v1.26.4",
	"1.25": "v1.25.6",
	"1.24": "v1.24.6",
}

type Module struct{}

type Resource struct {
	pulumi.ResourceState
}

func (Module) PhaseID() string        { return "cluster-occm" }
func (Module) Dependencies() []string { return []string{"cluster-cleanup-deprecated"} }

func (Module) Run(ctx context.Context, cfg config.Config, req moduleapi.Request) (moduleapi.Result, error) {
	enabled := cfg.Shared.CloudProviderEnabled
	var warning string
	if !enabled && cfg.IsFirstMaster() {
		enabled, warning = keepWhileInUse(host.NewExecutor(false, req.Logger))
	}
	result, err := clusterhelm.RunNoop(ctx, cfg, req, enabled, "openstack-ccm", "kube-system")
	if warning != "" {
		if req.Logger != nil {
			req.Logger.Warnf("cluster-occm: %s", warning)
		}
		result.Warnings = append(result.Warnings, "cluster-occm: "+warning)
	}
	return result, err
}

// keepWhileInUse: see clusterhelm.KeepWhileInUse.
func keepWhileInUse(executor *host.Executor) (bool, string) {
	return clusterhelm.KeepWhileInUse(executor, "openstack-ccm", "kube-system", "cloud_provider_enabled",
		"LoadBalancer Service(s)", "get", "service", "--all-namespaces", "-o",
		`jsonpath={range .items[?(@.spec.type=="LoadBalancer")]}{.metadata.namespace}/{.metadata.name}{"\n"}{end}`)
}

func (Module) Register(ctx *pulumi.Context, name string, heat *moduleapi.HeatParamsComponent, opts ...pulumi.ResourceOption) (pulumi.Resource, error) {
	cfg := heat.Cfg
	if !cfg.IsFirstMaster() {
		return clusterhelm.RegisterSkipped(ctx, "magnum:cluster:OCCM", name, opts...)
	}
	if !cfg.Shared.CloudProviderEnabled {
		if keep, _ := keepWhileInUse(host.NewExecutor(false, nil)); !keep {
			return clusterhelm.RegisterSkipped(ctx, "magnum:cluster:OCCM", name, opts...)
		}
	}

	res := &Resource{}
	if err := ctx.RegisterComponentResource("magnum:cluster:OCCM", name, res, opts...); err != nil {
		return nil, err
	}
	childOpts := append(opts, pulumi.Parent(res))

	roleName := cfg.Shared.LeadNodeRoleName
	if roleName == "" {
		roleName = "master"
	}

	prefix := cfg.Shared.ContainerInfraPrefix
	if prefix == "" {
		prefix = "registry.k8s.io/provider-os/"
	}

	chartVersion := config.LookupByKubeVersion(occmChartVersions, cfg.Shared.KubeVersion)
	imageTag := config.LookupByKubeVersion(occmImageTags, cfg.Shared.KubeVersion)
	clusterhelm.WarnIfClampedBelow(ctx, "cluster-occm", occmChartVersions, cfg.Shared.KubeVersion)

	_, err := clusterhelm.DeployHelmRelease(ctx, name+"-chart", clusterhelm.HelmReleaseArgs{
		ReleaseName: "openstack-ccm",
		Namespace:   "kube-system",
		Chart:       "openstack-cloud-controller-manager",
		Version:     chartVersion,
		RepoURL:     "https://kubernetes.github.io/cloud-provider-openstack",
		Values: map[string]interface{}{
			"image": map[string]interface{}{
				"repository": prefix + "openstack-cloud-controller-manager",
				"tag":        imageTag,
			},
			"secret": map[string]interface{}{
				"create": true,
				"name":   "cloud-config-occm",
			},
			"cloudConfig": cloudConfigValues(cfg),
			"enabledControllers": []interface{}{
				"cloud-node",
				"cloud-node-lifecycle",
				"service",
			},
			"nodeSelector": map[string]interface{}{
				"node-role.kubernetes.io/" + roleName: "",
			},
			"tolerations": []interface{}{
				map[string]interface{}{
					"key":    "node.cloudprovider.kubernetes.io/uninitialized",
					"value":  "true",
					"effect": "NoSchedule",
				},
				map[string]interface{}{
					"effect":   "NoSchedule",
					"operator": "Exists",
				},
				map[string]interface{}{
					"key":      "CriticalAddonsOnly",
					"operator": "Exists",
				},
				map[string]interface{}{
					"effect":   "NoExecute",
					"operator": "Exists",
				},
			},
			"extraVolumes": []interface{}{
				map[string]interface{}{
					"name": "flexvolume-dir",
					"hostPath": map[string]interface{}{
						"path": "/var/lib/kubelet/volumeplugins",
					},
				},
				map[string]interface{}{
					"name": "k8s-certs",
					"hostPath": map[string]interface{}{
						"path": "/etc/kubernetes",
					},
				},
			},
			"extraVolumeMounts": []interface{}{
				map[string]interface{}{
					"name":      "flexvolume-dir",
					"mountPath": "/var/lib/kubelet/volumeplugins",
					"readOnly":  true,
				},
				map[string]interface{}{
					"name":      "k8s-certs",
					"mountPath": "/etc/kubernetes",
					"readOnly":  true,
				},
			},
			"controllerExtraArgs": "- --use-service-account-credentials=false",
			"cluster": map[string]interface{}{
				"name": cfg.Shared.ClusterUUID,
			},
		},
	}, childOpts...)
	if err != nil {
		return nil, err
	}

	if err := ctx.RegisterResourceOutputs(res, pulumi.Map{
		"cloudProviderEnabled": pulumi.Bool(true),
	}); err != nil {
		return nil, err
	}
	return res, nil
}

func cloudConfigValues(cfg config.Config) map[string]interface{} {
	values := map[string]interface{}{
		"global": map[string]interface{}{
			"auth-url": cfg.Shared.AuthURL,
			"user-id":  cfg.Shared.TrusteeUserID,
			"password": cfg.Shared.TrusteePassword,
			"trust-id": cfg.Shared.TrustID,
			"region":   cfg.Shared.RegionName,
			"ca-file":  "/etc/kubernetes/ca-bundle.crt",
		},
	}
	// Without subnet-id OCCM >= 1.27 puts internal-LB members on the Service's
	// VIP subnet (another project's), which Octavia rejects; 1.24 only worked
	// because it cached the autodetected node subnet globally.
	if cfg.Shared.ClusterSubnet != "" {
		values["loadBalancer"] = map[string]interface{}{
			"subnet-id": cfg.Shared.ClusterSubnet,
		}
	}
	return values
}
