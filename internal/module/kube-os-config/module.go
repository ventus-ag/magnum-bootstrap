package kubeosconfig

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"

	"github.com/ventus-ag/magnum-bootstrap/internal/certutil"
	"github.com/ventus-ag/magnum-bootstrap/internal/config"
	"github.com/ventus-ag/magnum-bootstrap/internal/host"
	"github.com/ventus-ag/magnum-bootstrap/internal/hostresource"
	clustercindercsi "github.com/ventus-ag/magnum-bootstrap/internal/module/cluster-cinder-csi"
	"github.com/ventus-ag/magnum-bootstrap/internal/moduleapi"
	"github.com/ventus-ag/magnum-bootstrap/provider/hostsdk"
)

type Module struct{}

type Resource struct {
	pulumi.ResourceState

	CloudConfigPath pulumi.StringOutput `pulumi:"cloudConfigPath"`
	OCCMConfigPath  pulumi.StringOutput `pulumi:"occmConfigPath"`
	CloudConfig     pulumi.StringOutput `pulumi:"cloudConfig"`
	OCCMConfig      pulumi.StringOutput `pulumi:"occmConfig"`
}

func (Module) PhaseID() string {
	return "kube-os-config"
}
func (Module) Dependencies() []string { return []string{"ca-rotation"} }

func (Module) Run(_ context.Context, cfg config.Config, req moduleapi.Request) (moduleapi.Result, error) {
	executor := host.NewExecutor(req.Apply, req.Logger)
	changes := make([]host.Change, 0)

	dirResource := hostresource.DirectorySpec{Path: "/etc/kubernetes", Mode: 0o755}
	dirResult, err := dirResource.Apply(executor)
	if err != nil {
		return moduleapi.Result{}, err
	}
	changes = append(changes, dirResult.Changes...)

	bundle, dropped, err := sanitizedCABundle(cfg)
	if err != nil {
		return moduleapi.Result{}, err
	}
	if dropped > 0 && req.Logger != nil {
		req.Logger.Infof("kube-os-config: dropped %d certificate(s) with negative serial or unparseable DER from %s", dropped, caBundleSource(cfg))
	}
	caBundle := hostresource.FileSpec{
		Path:    "/etc/kubernetes/ca-bundle.crt",
		Content: bundle,
		Mode:    0o644,
	}
	copyResult, err := caBundle.Apply(executor)
	if err != nil {
		return moduleapi.Result{}, err
	}
	changes = append(changes, copyResult.Changes...)

	cloudConfig := buildCloudConfig(cfg)
	occmConfig := buildOCCMConfig(cfg)

	for _, file := range []struct {
		path    string
		content string
	}{
		{path: "/etc/kubernetes/cloud-config", content: cloudConfig},
		{path: "/etc/kubernetes/kube_openstack_config", content: cloudConfig},
		{path: "/etc/kubernetes/cloud-config-occm", content: occmConfig},
	} {
		fileSpec := hostresource.FileSpec{Path: file.path, Mode: 0o644, Absent: file.content == ""}
		if file.content == "" {
		} else {
			// These files are read from hostPath mounts by in-cluster pods such as
			// cluster-autoscaler, so root-only permissions break them with EACCES.
			fileSpec.Content = []byte(file.content)
		}
		fileResult, err := fileSpec.Apply(executor)
		if err != nil {
			return moduleapi.Result{}, err
		}
		changes = append(changes, fileResult.Changes...)
	}

	limit, limitKnown := newCSILimitProbe(cfg).limit()
	if req.Logger != nil {
		if limitKnown {
			req.Logger.Infof("kube-os-config: cinder-csi node volume attach limit %d", limit)
		} else {
			req.Logger.Infof("kube-os-config: cinder-csi node volume attach limit unknown, using chart fallback")
		}
	}
	csiConf := csiNodeConfig(cfg, limit, limitKnown)
	csiChanges, err := applyCSINodeConfig(executor, csiConf)
	if err != nil {
		return moduleapi.Result{}, err
	}
	changes = append(changes, csiChanges...)
	var warnings []string
	if csiConf != "" && req.Apply {
		change, err := ensureCSINodePluginLimit(cfg, executor, limit)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("kube-os-config: restart cinder-csi node plugin for attach limit %d: %v", limit, err))
		} else if change != nil {
			changes = append(changes, *change)
		}
	}

	return moduleapi.Result{
		Changes:  changes,
		Warnings: warnings,
		Outputs: map[string]string{
			"cloudConfigPath": "/etc/kubernetes/cloud-config",
			"occmConfigPath":  "/etc/kubernetes/cloud-config-occm",
			"cloudConfig":     cloudConfig,
			"occmConfig":      occmConfig,
			"csiVolumeLimit":  fmt.Sprint(limit),
		},
	}, nil
}

func applyCSINodeConfig(executor *host.Executor, content string) ([]host.Change, error) {
	dirResult, err := (hostresource.DirectorySpec{Path: clustercindercsi.NodeConfigDir, Mode: 0o755}).Apply(executor)
	if err != nil {
		return nil, err
	}
	fileResult, err := (hostresource.FileSpec{Path: clustercindercsi.NodeConfigPath, Mode: 0o644, Content: []byte(content), Absent: content == ""}).Apply(executor)
	if err != nil {
		return nil, err
	}
	return append(dirResult.Changes, fileResult.Changes...), nil
}

// Destroy removes OpenStack cloud config files.
func (Module) Destroy(_ context.Context, _ config.Config, req moduleapi.Request) error {
	if req.Logger != nil {
		req.Logger.Infof("kube-os-config destroy: removing cloud config files")
	}
	_ = os.Remove("/etc/kubernetes/cloud-config")
	_ = os.Remove("/etc/kubernetes/kube_openstack_config")
	_ = os.Remove("/etc/kubernetes/cloud-config-occm")
	_ = os.Remove("/etc/kubernetes/ca-bundle.crt")
	_ = os.Remove(clustercindercsi.NodeConfigPath)

	return nil
}

// caBundleSource returns the system CA bundle path for the node OS. EnsureCopy
// errors on a missing source, so the path must match the OS: Debian/Ubuntu use
// /etc/ssl/certs/ca-certificates.crt; RHEL/Fedora use the canonical extracted
// bundle /etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem. The legacy
// /etc/pki/tls/certs/ca-bundle.crt compat symlink was dropped in FCoS 44, so
// target the canonical path directly (present on every FCoS version); fall back
// to the legacy symlink only if the canonical path is absent.
func caBundleSource(cfg config.Config) string {
	if cfg.IsUbuntu() {
		return "/etc/ssl/certs/ca-certificates.crt"
	}
	const canonical = "/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem"
	if _, err := os.Stat(canonical); err == nil {
		return canonical
	}
	return "/etc/pki/tls/certs/ca-bundle.crt"
}

// sanitizedCABundle reads the system trust store and strips certificates a
// Go >=1.23 x509 parser rejects (negative serial numbers, malformed DER).
// Addon components (OCCM, cluster-autoscaler, magnum-auto-healer) load
// /etc/kubernetes/ca-bundle.crt as their OpenStack ca-file and hard-fail
// startup on the first bad cert, so the bundle must be filtered at write
// time rather than copied verbatim.
func sanitizedCABundle(cfg config.Config) ([]byte, int, error) {
	source := caBundleSource(cfg)
	raw, err := os.ReadFile(source)
	if err != nil {
		return nil, 0, fmt.Errorf("read system CA bundle %s: %w", source, err)
	}
	clean, dropped := certutil.SanitizeTrustBundle(raw)
	if len(clean) == 0 {
		return nil, 0, fmt.Errorf("system CA bundle %s contains no usable certificates", source)
	}
	return clean, dropped, nil
}

func (Module) Register(ctx *pulumi.Context, name string, heat *moduleapi.HeatParamsComponent, opts ...pulumi.ResourceOption) (pulumi.Resource, error) {
	cfg := heat.Cfg
	res := &Resource{}
	if err := ctx.RegisterComponentResource("magnum:module:WriteKubeOSConfig", name, res, opts...); err != nil {
		return nil, err
	}
	childOpts := append(opts, pulumi.Parent(res))

	cloudConfig := buildCloudConfig(cfg)
	occmConfig := buildOCCMConfig(cfg)

	dirResource := hostresource.DirectorySpec{Path: "/etc/kubernetes", Mode: 0o755}
	dirRes, err := hostsdk.RegisterDirectorySpec(ctx, name+"-dir", dirResource, childOpts...)
	if err != nil {
		return nil, err
	}
	bundle, _, err := sanitizedCABundle(heat.Cfg)
	if err != nil {
		return nil, err
	}
	caBundle := hostresource.FileSpec{
		Path:    "/etc/kubernetes/ca-bundle.crt",
		Content: bundle,
		Mode:    0o644,
	}
	copyOpts := hostresource.ChildResourceOptionsWithDeps(res, opts, dirRes)
	if _, err := hostsdk.RegisterFileSpec(ctx, name+"-ca-bundle", caBundle, copyOpts...); err != nil {
		return nil, err
	}
	for _, file := range []struct {
		name    string
		path    string
		content string
	}{
		{name: "cloud-config", path: "/etc/kubernetes/cloud-config", content: cloudConfig},
		{name: "kube-openstack-config", path: "/etc/kubernetes/kube_openstack_config", content: cloudConfig},
		{name: "cloud-config-occm", path: "/etc/kubernetes/cloud-config-occm", content: occmConfig},
	} {
		fileSpec := hostresource.FileSpec{Path: file.path, Mode: 0o644, Absent: file.content == ""}
		if file.content != "" {
			fileSpec.Content = []byte(file.content)
		}
		fileOpts := hostresource.ChildResourceOptionsWithDeps(res, opts, dirRes)
		if _, err := hostsdk.RegisterFileSpec(ctx, name+"-"+file.name, fileSpec, fileOpts...); err != nil {
			return nil, err
		}
	}

	csiDir, err := hostsdk.RegisterDirectorySpec(ctx, name+"-csi-dir", hostresource.DirectorySpec{Path: clustercindercsi.NodeConfigDir, Mode: 0o755}, hostresource.ChildResourceOptionsWithDeps(res, opts, dirRes)...)
	if err != nil {
		return nil, err
	}
	limit, limitKnown := newCSILimitProbe(cfg).limit()
	csiConf := csiNodeConfig(cfg, limit, limitKnown)
	csiFile := hostresource.FileSpec{Path: clustercindercsi.NodeConfigPath, Mode: 0o644, Content: []byte(csiConf), Absent: csiConf == ""}
	if _, err := hostsdk.RegisterFileSpec(ctx, name+"-csi-node-config", csiFile, hostresource.ChildResourceOptionsWithDeps(res, opts, csiDir)...); err != nil {
		return nil, err
	}

	if err := ctx.RegisterResourceOutputs(res, pulumi.Map{
		"cloudConfigPath": pulumi.String("/etc/kubernetes/cloud-config"),
		"occmConfigPath":  pulumi.String("/etc/kubernetes/cloud-config-occm"),
		"cloudConfig":     pulumi.String(cloudConfig),
		"occmConfig":      pulumi.String(occmConfig),
	}); err != nil {
		return nil, err
	}
	return res, nil
}

func buildCloudConfig(cfg config.Config) string {
	if cfg.Shared.TrustID == "" {
		return ""
	}

	lines := []string{
		"[Global]",
		fmt.Sprintf("auth-url=%s", cfg.Shared.AuthURL),
		fmt.Sprintf("user-id=%s", cfg.Shared.TrusteeUserID),
		fmt.Sprintf("password=%s", cfg.Shared.TrusteePassword),
		fmt.Sprintf("trust-id=%s", cfg.Shared.TrustID),
		"ca-file=/etc/kubernetes/ca-bundle.crt",
	}
	if region := cfg.Raw["REGION_NAME"]; region != "" {
		lines = append(lines, fmt.Sprintf("region=%s", region))
	}
	lines = append(lines,
		"[LoadBalancer]",
		fmt.Sprintf("use-octavia=%t", cfg.Shared.OctaviaEnabled),
		fmt.Sprintf("subnet-id=%s", cfg.Shared.ClusterSubnet),
		fmt.Sprintf("floating-network-id=%s", cfg.Shared.ExternalNetworkID),
		"create-monitor=yes",
		"monitor-delay=1m",
		"monitor-timeout=30s",
		"monitor-max-retries=3",
		"[BlockStorage]",
		"bs-version=v2",
	)
	return strings.Join(lines, "\n") + "\n"
}

func buildOCCMConfig(cfg config.Config) string {
	cloudConfig := buildCloudConfig(cfg)
	if cloudConfig == "" {
		return ""
	}
	return cloudConfig + "[Networking]\ninternal-network-name=" + cfg.Shared.ClusterNetworkName + "\n"
}
