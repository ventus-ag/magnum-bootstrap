package clustercindercsi

import (
	"context"

	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"

	"github.com/ventus-ag/magnum-bootstrap/internal/config"
	"github.com/ventus-ag/magnum-bootstrap/internal/host"
	clusterhelm "github.com/ventus-ag/magnum-bootstrap/internal/module/cluster-helm"
	"github.com/ventus-ag/magnum-bootstrap/internal/moduleapi"
)

// cinderCSIChartVersions maps Kubernetes minor version to the matching
// openstack-cinder-csi Helm chart version.
// Update: https://github.com/kubernetes/cloud-provider-openstack/releases
var cinderCSIChartVersions = map[string]string{
	"1.37": "2.37.1",
	"1.36": "2.36.5",
	"1.35": "2.35.0",
	"1.34": "2.34.3",
	"1.33": "2.33.1",
	"1.32": "2.32.2",
	"1.31": "2.31.7",
	"1.30": "2.30.3",
	"1.29": "2.29.2",
	"1.28": "2.28.3",
	"1.27": "2.27.3",
	"1.26": "2.26.0",
	"1.25": "2.25.1",
	"1.24": "2.24.0",
}

type Module struct{}

type Resource struct {
	pulumi.ResourceState
}

func (Module) PhaseID() string        { return "cluster-cinder-csi" }
func (Module) Dependencies() []string { return []string{"cluster-cleanup-deprecated"} }

func (Module) Run(ctx context.Context, cfg config.Config, req moduleapi.Request) (moduleapi.Result, error) {
	if !cfg.IsFirstMaster() {
		return clusterhelm.SkipResult()
	}
	executor := host.NewExecutor(req.Apply, req.Logger)
	var warning string
	if !cinderEnabled(cfg) {
		var keep bool
		if keep, warning = keepWhileInUse(executor); !keep {
			return clusterhelm.SkipResult()
		}
	} else {
		live, _ := liveStorageClasses(executor)
		_, warning = defaultStorageClass(cfg.Shared.CinderCSIDefaultStorageClass, live)
	}
	var result moduleapi.Result
	if req.Apply {
		clusterhelm.AdoptHelmRelease(executor, "cinder-csi", "kube-system")
		clusterhelm.CleanupFailedRelease(executor, "cinder-csi", "kube-system")
		if !nodeLocalLimitChart(config.LookupByKubeVersion(cinderCSIChartVersions, cfg.Shared.KubeVersion)) {
			change, err := ensureStaticLimitApplied(executor, fallbackVolumeLimit(cfg))
			if err != nil {
				result.Warnings = append(result.Warnings, "cluster-cinder-csi: apply volume attach limit: "+err.Error())
			} else if change != nil {
				result.Changes = append(result.Changes, *change)
			}
		}
	}
	if warning != "" {
		if req.Logger != nil {
			req.Logger.Warnf("cluster-cinder-csi: %s", warning)
		}
		result.Warnings = append(result.Warnings, "cluster-cinder-csi: "+warning)
	}
	return result, nil
}

func cinderEnabled(cfg config.Config) bool {
	return cfg.Shared.VolumeDriver == "cinder" && cfg.Shared.CinderCSIEnabled
}

// cinderChartNewStyle returns true for chart versions >= 2.33.0 which use
// /etc/config/ as the cloud-config base path instead of /etc/kubernetes/.
func cinderChartNewStyle(chartVersion string) bool {
	return chartMinor(chartVersion) >= 33
}

func (Module) Register(ctx *pulumi.Context, name string, heat *moduleapi.HeatParamsComponent, opts ...pulumi.ResourceOption) (pulumi.Resource, error) {
	cfg := heat.Cfg
	if !cfg.IsFirstMaster() {
		return clusterhelm.RegisterSkipped(ctx, "magnum:cluster:CinderCSI", name, opts...)
	}
	// Read-only probes; Run reports the matching warnings.
	probe := host.NewExecutor(false, nil)
	if !cinderEnabled(cfg) {
		if keep, _ := keepWhileInUse(probe); !keep {
			return clusterhelm.RegisterSkipped(ctx, "magnum:cluster:CinderCSI", name, opts...)
		}
	}
	live, _ := liveStorageClasses(probe)
	defaultClass, _ := defaultStorageClass(cfg.Shared.CinderCSIDefaultStorageClass, live)

	res := &Resource{}
	if err := ctx.RegisterComponentResource("magnum:cluster:CinderCSI", name, res, opts...); err != nil {
		return nil, err
	}
	childOpts := append(opts, pulumi.Parent(res))

	roleName := cfg.Shared.LeadNodeRoleName
	if roleName == "" {
		roleName = "master"
	}

	csiPrefix := cfg.Shared.ContainerInfraPrefix
	if csiPrefix == "" {
		csiPrefix = "registry.k8s.io/sig-storage/"
	}
	pluginPrefix := cfg.Shared.ContainerInfraPrefix
	if pluginPrefix == "" {
		pluginPrefix = "registry.k8s.io/provider-os/"
	}

	chartVersion := config.LookupByKubeVersion(cinderCSIChartVersions, cfg.Shared.KubeVersion)
	clusterhelm.WarnIfClampedBelow(ctx, "cluster-cinder-csi", cinderCSIChartVersions, cfg.Shared.KubeVersion)

	// Chart versions >= 2.33 changed the cloud-config base path from
	// /etc/kubernetes/ to /etc/config/. The CLOUD_CONFIG env var is
	// hardcoded in the chart template as <basePath>/<filename>.
	// Use filename "cloud.conf" (no path component) and set the
	// cloud-config volumeMount to match the chart's expected base path.
	newStyle := cinderChartNewStyle(chartVersion)
	cloudConfigMount := "/etc/kubernetes"
	if newStyle {
		cloudConfigMount = "/etc/config"
	}
	// CA cert is mounted at a path that doesn't overlap with either base.
	cacertMount := "/etc/cacert/ca-bundle.crt"

	pluginVolumes := []interface{}{
		map[string]interface{}{
			"name": "cacert",
			"hostPath": map[string]interface{}{
				"path": "/etc/kubernetes/ca-bundle.crt",
				"type": "File",
			},
		},
	}
	pluginVolumeMounts := []interface{}{
		map[string]interface{}{
			"name":      "cacert",
			"mountPath": cacertMount,
			"readOnly":  true,
		},
		map[string]interface{}{
			"name":      "cloud-config",
			"mountPath": cloudConfigMount,
			"readOnly":  true,
		},
	}
	nodePlugin := map[string]interface{}{
		"affinity":     map[string]interface{}{},
		"nodeSelector": map[string]interface{}{},
		"tolerations": []interface{}{
			map[string]interface{}{
				"operator": "Exists",
			},
		},
		"kubeletDir": "/var/lib/kubelet",
	}
	if nodeLocalLimitChart(chartVersion) {
		pluginVolumes = append(pluginVolumes, map[string]interface{}{
			"name": "node-cloud-config",
			"hostPath": map[string]interface{}{
				"path": NodeConfigDir,
				"type": "DirectoryOrCreate",
			},
		})
		pluginVolumeMounts = append(pluginVolumeMounts, map[string]interface{}{
			"name":      "node-cloud-config",
			"mountPath": nodeConfigMount,
			"readOnly":  true,
		})
		nodePlugin["extraArgs"] = `- "--cloud-config=` + nodeConfigMount + `/node.conf"`
	}

	_, err := clusterhelm.DeployHelmRelease(ctx, name+"-chart", clusterhelm.HelmReleaseArgs{
		ReleaseName: "cinder-csi",
		Namespace:   "kube-system",
		Chart:       "openstack-cinder-csi",
		Version:     chartVersion,
		RepoURL:     "https://kubernetes.github.io/cloud-provider-openstack",
		Values: map[string]interface{}{
			"csi": map[string]interface{}{
				"attacher": map[string]interface{}{
					"image": map[string]interface{}{
						"repository": csiPrefix + "csi-attacher",
					},
				},
				"provisioner": map[string]interface{}{
					"topology": "true",
					"image": map[string]interface{}{
						"repository": csiPrefix + "csi-provisioner",
					},
				},
				"snapshotter": map[string]interface{}{
					"image": map[string]interface{}{
						"repository": csiPrefix + "csi-snapshotter",
					},
				},
				"resizer": map[string]interface{}{
					"image": map[string]interface{}{
						"repository": csiPrefix + "csi-resizer",
					},
				},
				"livenessprobe": map[string]interface{}{
					"image": map[string]interface{}{
						"repository": csiPrefix + "livenessprobe",
					},
				},
				"nodeDriverRegistrar": map[string]interface{}{
					"image": map[string]interface{}{
						"repository": csiPrefix + "csi-node-driver-registrar",
					},
				},
				"plugin": map[string]interface{}{
					"image": map[string]interface{}{
						"repository": pluginPrefix + "cinder-csi-plugin",
					},
					"volumes":      pluginVolumes,
					"volumeMounts": pluginVolumeMounts,
					"controllerPlugin": map[string]interface{}{
						"nodeSelector": map[string]interface{}{
							"node-role.kubernetes.io/" + roleName: "",
						},
						"tolerations": []interface{}{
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
					},
					"nodePlugin": nodePlugin,
				},
			},
			"secret": map[string]interface{}{
				"enabled":   true,
				"create":    true,
				"hostMount": false,
				"filename":  "cloud.conf",
				"name":      "cinder-csi-cloud-config",
				"data": map[string]interface{}{
					"cloud.conf": cloudConfWithLimit("[Global]\nauth-url="+cfg.Shared.AuthURL+
						"\nuser-id="+cfg.Shared.TrusteeUserID+
						"\npassword="+cfg.Shared.TrusteePassword+
						"\ntrust-id="+cfg.Shared.TrustID+
						"\nregion="+cfg.Shared.RegionName+
						"\nca-file="+cacertMount, fallbackVolumeLimit(cfg)),
				},
			},
			"storageClass":      storageClassValues(defaultClass),
			"clusterID":         cfg.Shared.ClusterUUID,
			"priorityClassName": "",
		},
	}, childOpts...)
	if err != nil {
		return nil, err
	}

	if err := ctx.RegisterResourceOutputs(res, pulumi.Map{
		"cinderCSIEnabled": pulumi.Bool(true),
	}); err != nil {
		return nil, err
	}
	return res, nil
}
