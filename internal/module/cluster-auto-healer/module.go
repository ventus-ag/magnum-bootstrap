package clusterautohealer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	appsv1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/apps/v1"
	corev1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/core/v1"
	metav1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/meta/v1"
	rbacv1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/rbac/v1"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"

	"github.com/ventus-ag/magnum-bootstrap/internal/config"
	"github.com/ventus-ag/magnum-bootstrap/internal/host"
	clusterhelm "github.com/ventus-ag/magnum-bootstrap/internal/module/cluster-helm"
	"github.com/ventus-ag/magnum-bootstrap/internal/moduleapi"
)

// npdImageTags maps Kubernetes minor version to the matching
// node-problem-detector image tag.
// Source: https://github.com/kubernetes/node-problem-detector/releases
var npdImageTags = map[string]string{
	"1.37": "v1.37.0",
	"1.36": "v1.36.1",
	"1.35": "v1.35.4",
	"1.34": "v1.34.3",
	// NPD adopted Kubernetes-aligned versioning at 1.34; before that the
	// current release line was v0.8.x, compatible with a broad range of
	// older Kubernetes. Without this floor, <=1.33 clusters clamp UP to the
	// v1.34 image.
	"1.20": "v0.8.19",
}

// autoHealerTags maps Kubernetes minor version to the latest
// magnum-auto-healer image tag.
// Update: https://explore.ggcr.dev/?repo=registry.k8s.io%2Fprovider-os%2Fmagnum-auto-healer
var autoHealerTags = map[string]string{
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

func (Module) PhaseID() string        { return "cluster-auto-healer" }
func (Module) Dependencies() []string { return []string{"cluster-cleanup-deprecated"} }

func (Module) Run(ctx context.Context, cfg config.Config, req moduleapi.Request) (moduleapi.Result, error) {
	// NPD and auto-healer are both managed via Register().
	// Adopt NPD Helm release if it was installed by legacy bash.
	if cfg.IsFirstMaster() && cfg.Shared.AutoHealingEnabled {
		if req.Apply {
			executor := host.NewExecutor(req.Apply, req.Logger)
			clusterhelm.AdoptHelmRelease(executor, "npd", "kube-system")
			// Clean up failed NPD release so Pulumi can recreate it cleanly
			// (e.g. after PSA rejection with old privileged values).
			clusterhelm.CleanupFailedRelease(executor, "npd", "kube-system")
			// A legacy (bash-era) DaemonSet mounts the "config" volume from a
			// ConfigMap, while the Pulumi-managed spec sources it from a
			// Secret. Server-side apply merges the volumes list by name, so
			// adopting that object leaves BOTH configMap and secret set on
			// one volume and the API server rejects it ("may not specify
			// more than 1 volume type"). Delete the legacy object so
			// Register() recreates it cleanly in the same up.
			if legacyCM, err := executor.RunCapture("kubectl", "--kubeconfig=/etc/kubernetes/admin.conf",
				"get", "daemonset", "magnum-auto-healer", "-n", "kube-system",
				"-o", "jsonpath={.spec.template.spec.volumes[?(@.name=='config')].configMap.name}"); err == nil && strings.TrimSpace(legacyCM) != "" {
				if req.Logger != nil {
					req.Logger.Warnf("cluster-auto-healer: legacy DaemonSet mounts config from ConfigMap %s; deleting it for a clean Secret-based recreate", strings.TrimSpace(legacyCM))
				}
				_ = executor.Run("kubectl", "--kubeconfig=/etc/kubernetes/admin.conf",
					"delete", "daemonset", "magnum-auto-healer", "-n", "kube-system", "--ignore-not-found=true")
			}
			// The auto-healer config (with the trustee password) now lives in
			// a Secret; remove the legacy bash-era ConfigMap of the same name
			// so the password stops being configmap-readable. Best-effort —
			// the new Secret-mounted DaemonSet spec lands in the same up.
			// Ordered after the legacy DaemonSet delete above so its pods are
			// never left running against a vanished ConfigMap.
			_ = executor.Run("kubectl", "--kubeconfig=/etc/kubernetes/admin.conf",
				"delete", "configmap", "magnum-auto-healer-config", "-n", "kube-system", "--ignore-not-found=true")
		}
	}
	return moduleapi.Result{}, nil
}

func (Module) Register(ctx *pulumi.Context, name string, heat *moduleapi.HeatParamsComponent, opts ...pulumi.ResourceOption) (pulumi.Resource, error) {
	cfg := heat.Cfg

	if !cfg.IsFirstMaster() || !cfg.Shared.AutoHealingEnabled {
		return clusterhelm.RegisterSkipped(ctx, "magnum:cluster:AutoHealer", name, opts...)
	}

	res := &Resource{}
	if err := ctx.RegisterComponentResource("magnum:cluster:AutoHealer", name, res, opts...); err != nil {
		return nil, err
	}
	childOpts := append(opts, pulumi.Parent(res))

	// --- NPD (Node Problem Detector) via Helm ---
	if err := registerNPD(ctx, name, cfg, childOpts); err != nil {
		return nil, err
	}

	// --- magnum-auto-healer DaemonSet ---
	if err := registerAutoHealer(ctx, name, cfg, childOpts); err != nil {
		return nil, err
	}

	if err := ctx.RegisterResourceOutputs(res, pulumi.Map{
		"autoHealingEnabled": pulumi.Bool(true),
	}); err != nil {
		return nil, err
	}
	return res, nil
}

func registerNPD(ctx *pulumi.Context, name string, cfg config.Config, opts []pulumi.ResourceOption) error {
	prefix := cfg.Shared.ContainerInfraPrefix
	if prefix == "" {
		prefix = "registry.k8s.io/"
	}

	chartVersion := "2.3.14"

	imageTag := config.LookupByKubeVersion(npdImageTags, cfg.Shared.KubeVersion)

	_, err := clusterhelm.DeployHelmRelease(ctx, name+"-npd", clusterhelm.HelmReleaseArgs{
		ReleaseName: "npd",
		Namespace:   "kube-system",
		Chart:       "node-problem-detector",
		Version:     chartVersion,
		RepoURL:     "https://charts.deliveryhero.io/",
		Values: map[string]interface{}{
			"fullnameOverride": "node-problem-detector",
			"image": map[string]interface{}{
				"repository": prefix + "node-problem-detector/node-problem-detector",
				"tag":        imageTag,
			},
			"priorityClassName": "system-node-critical",
			"settings": map[string]interface{}{
				"log_monitors": []interface{}{
					"/config/kernel-monitor.json",
					"/config/docker-monitor.json",
				},
				"prometheus_address": "0.0.0.0",
				"prometheus_port":    20257,
				"heartBeatPeriod":    "5m0s",
			},
			"logDir": map[string]interface{}{
				"host": "/var/log/",
				"pod":  "",
			},
			"securityContext": map[string]interface{}{
				"privileged": true,
			},
			"tolerations": []interface{}{
				map[string]interface{}{
					"effect":   "NoSchedule",
					"operator": "Exists",
				},
			},
			"metrics": map[string]interface{}{
				"enabled": false,
				"serviceMonitor": map[string]interface{}{
					"enabled": false,
				},
				"prometheusRule": map[string]interface{}{
					"enabled": false,
				},
			},
			"updateStrategy": "RollingUpdate",
			"maxUnavailable": 1,
		},
	}, opts...)
	return err
}

func registerAutoHealer(ctx *pulumi.Context, name string, cfg config.Config, opts []pulumi.ResourceOption) error {
	prefix := cfg.Shared.ContainerInfraPrefix
	if prefix == "" {
		prefix = "registry.k8s.io/"
	}

	autoHealerTag := config.LookupByKubeVersion(autoHealerTags, cfg.Shared.KubeVersion)

	roleName := cfg.Shared.LeadNodeRoleName
	if roleName == "" {
		roleName = "master"
	}

	patchMeta := func(n, ns string) *metav1.ObjectMetaArgs {
		return &metav1.ObjectMetaArgs{
			Name:      pulumi.String(n),
			Namespace: pulumi.String(ns),
			Annotations: pulumi.StringMap{
				"pulumi.com/patchForce": pulumi.String("true"),
				"pulumi.com/skipAwait":  pulumi.String("true"),
			},
		}
	}

	// ServiceAccount
	_, err := corev1.NewServiceAccount(ctx, name+"-autohealer-sa", &corev1.ServiceAccountArgs{
		Metadata: patchMeta("magnum-auto-healer", "kube-system"),
	}, opts...)
	if err != nil {
		return err
	}

	// ClusterRoleBinding
	_, err = rbacv1.NewClusterRoleBinding(ctx, name+"-autohealer-crb", &rbacv1.ClusterRoleBindingArgs{
		Metadata: &metav1.ObjectMetaArgs{
			Name: pulumi.String("magnum-auto-healer"),
			Annotations: pulumi.StringMap{
				"pulumi.com/patchForce": pulumi.String("true"),
				"pulumi.com/skipAwait":  pulumi.String("true"),
			},
		},
		RoleRef: &rbacv1.RoleRefArgs{
			ApiGroup: pulumi.String("rbac.authorization.k8s.io"),
			Kind:     pulumi.String("ClusterRole"),
			Name:     pulumi.String("cluster-admin"),
		},
		Subjects: rbacv1.SubjectArray{
			&rbacv1.SubjectArgs{
				Kind:      pulumi.String("ServiceAccount"),
				Name:      pulumi.String("magnum-auto-healer"),
				Namespace: pulumi.String("kube-system"),
			},
		},
	}, opts...)
	if err != nil {
		return err
	}

	configYAML := healerConfig(cfg)

	configSecret, err := corev1.NewSecret(ctx, name+"-autohealer-config", &corev1.SecretArgs{
		Metadata: patchMeta("magnum-auto-healer-config", "kube-system"),
		StringData: pulumi.StringMap{
			"config.yaml": pulumi.String(configYAML),
		},
	}, opts...)
	if err != nil {
		return err
	}

	// DaemonSet — depends on the config Secret so a fresh rollout never races
	// pods against a not-yet-created mount source. Also cleans up the legacy
	// ConfigMap of the same name (bash-era location of the trustee password).
	dsOpts := append(append([]pulumi.ResourceOption{}, opts...), pulumi.DependsOn([]pulumi.Resource{configSecret}))
	_, err = appsv1.NewDaemonSet(ctx, name+"-autohealer-ds", &appsv1.DaemonSetArgs{
		Metadata: &metav1.ObjectMetaArgs{
			Name:      pulumi.String("magnum-auto-healer"),
			Namespace: pulumi.String("kube-system"),
			Labels: pulumi.StringMap{
				"k8s-app": pulumi.String("magnum-auto-healer"),
			},
			Annotations: pulumi.StringMap{
				"pulumi.com/patchForce": pulumi.String("true"),
				"pulumi.com/skipAwait":  pulumi.String("true"),
			},
		},
		Spec: &appsv1.DaemonSetSpecArgs{
			Selector: &metav1.LabelSelectorArgs{
				MatchLabels: pulumi.StringMap{
					"k8s-app": pulumi.String("magnum-auto-healer"),
				},
			},
			Template: &corev1.PodTemplateSpecArgs{
				Metadata: &metav1.ObjectMetaArgs{
					Labels: pulumi.StringMap{
						"k8s-app": pulumi.String("magnum-auto-healer"),
					},
					// The healer reads its config once, at start.
					Annotations: pulumi.StringMap{
						configHashAnnotation: pulumi.String(configHash(cfg)),
					},
				},
				Spec: &corev1.PodSpecArgs{
					ServiceAccountName: pulumi.String("magnum-auto-healer"),
					DnsPolicy:          pulumi.String("Default"),
					NodeSelector: pulumi.StringMap{
						"node-role.kubernetes.io/" + roleName: pulumi.String(""),
					},
					Tolerations: corev1.TolerationArray{
						&corev1.TolerationArgs{
							Effect:   pulumi.String("NoSchedule"),
							Operator: pulumi.String("Exists"),
						},
						&corev1.TolerationArgs{
							Key:      pulumi.String("CriticalAddonsOnly"),
							Operator: pulumi.String("Exists"),
						},
						&corev1.TolerationArgs{
							Effect:   pulumi.String("NoExecute"),
							Operator: pulumi.String("Exists"),
						},
					},
					Containers: corev1.ContainerArray{
						&corev1.ContainerArgs{
							Name:            pulumi.String("magnum-auto-healer"),
							Image:           pulumi.String(prefix + "provider-os/magnum-auto-healer:" + autoHealerTag),
							ImagePullPolicy: pulumi.String("Always"),
							Args: pulumi.StringArray{
								pulumi.String("/bin/magnum-auto-healer"),
								pulumi.String("--config=/etc/magnum-auto-healer/config.yaml"),
								pulumi.String("--v"),
								pulumi.String("2"),
							},
							VolumeMounts: corev1.VolumeMountArray{
								&corev1.VolumeMountArgs{
									Name:      pulumi.String("config"),
									MountPath: pulumi.String("/etc/magnum-auto-healer"),
								},
								&corev1.VolumeMountArgs{
									Name:      pulumi.String("kubernetes-config"),
									MountPath: pulumi.String("/etc/kubernetes"),
									ReadOnly:  pulumi.Bool(true),
								},
							},
						},
					},
					Volumes: corev1.VolumeArray{
						&corev1.VolumeArgs{
							Name: pulumi.String("config"),
							Secret: &corev1.SecretVolumeSourceArgs{
								SecretName: pulumi.String("magnum-auto-healer-config"),
							},
						},
						&corev1.VolumeArgs{
							Name: pulumi.String("kubernetes-config"),
							HostPath: &corev1.HostPathVolumeSourceArgs{
								Path: pulumi.String("/etc/kubernetes"),
							},
						},
					},
				},
			},
		},
	}, dsOpts...)
	return err
}

const configHashAnnotation = "magnum.openstack.org/config-sha256"

// configHash leaves the password out: the annotation is readable by anyone who
// can read the DaemonSet, and a new password comes with a new trustee user ID.
func configHash(cfg config.Config) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{
		healerConfigFormat,
		cfg.Shared.ClusterUUID,
		cfg.Shared.AuthURL,
		cfg.Shared.TrusteeUserID,
		cfg.Shared.TrustID,
		cfg.Shared.RegionName,
	}, "\x00")))
	return hex.EncodeToString(sum[:])
}

// Masters get 5m: a Zincati reboot takes their API away for about a minute, and
// a shorter threshold had the healer reboot and then rebuild masters mid-update.
const healerConfigFormat = `cluster-name: %q
dry-run: false
monitor-interval: 15s
check-delay-after-add: 20m
leader-elect: true
healthcheck:
  master:
    - type: Endpoint
      params:
        unhealthy-duration: 5m
        protocol: HTTPS
        port: 6443
        endpoints: ["/healthz"]
        ok-codes: [200]
    - type: NodeCondition
      params:
        unhealthy-duration: 5m
        types: ["Ready"]
        ok-values: ["True"]
  worker:
    - type: NodeCondition
      params:
        unhealthy-duration: 1m
        types: ["Ready"]
        ok-values: ["True"]
openstack:
  auth-url: %q
  user-id: %q
  password: %q
  trust-id: %q
  region: %q
  ca-file: /etc/kubernetes/ca-bundle.crt`

// Values are %q-quoted so a password containing quotes/newlines cannot break
// out of (or inject into) the YAML document, which lives in a Secret.
func healerConfig(cfg config.Config) string {
	return fmt.Sprintf(healerConfigFormat,
		cfg.Shared.ClusterUUID,
		cfg.Shared.AuthURL,
		cfg.Shared.TrusteeUserID,
		cfg.Shared.TrusteePassword,
		cfg.Shared.TrustID,
		cfg.Shared.RegionName,
	)
}
