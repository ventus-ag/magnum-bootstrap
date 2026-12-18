package clustercilium

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"

	"github.com/ventus-ag/magnum-bootstrap/internal/config"
	"github.com/ventus-ag/magnum-bootstrap/internal/host"
	"github.com/ventus-ag/magnum-bootstrap/internal/kubeletconfig"
	clusterhelm "github.com/ventus-ag/magnum-bootstrap/internal/module/cluster-helm"
	"github.com/ventus-ag/magnum-bootstrap/internal/moduleapi"
)

const (
	releaseName = "cilium"
	Namespace   = "kube-system"
	DaemonSet   = "cilium"

	// MigrationConfigMap marks a switch whose pods are still wired to the
	// driver its "from" key names, for cluster-cleanup-deprecated. It lives in
	// the cluster to survive a run that dies in between and a replaced
	// master-0.
	MigrationConfigMap = "magnum-cni-migration"

	// MinKubeMinor is the oldest Kubernetes minor a maintained Cilium supports.
	MinKubeMinor = 30

	repoURL          = "https://helm.cilium.io/"
	upstreamRegistry = "quay.io/cilium/"
	kubeconfig       = "--kubeconfig=/etc/kubernetes/admin.conf"
	flannelDS        = "kube-flannel-ds"
	flannelLabel     = "app=flannel"
	deleteTimeout    = "--timeout=120s"
)

var kubectl = "/srv/magnum/bin/kubectl"

// minKernel is the oldest Linux the supported Cilium releases run on.
var minKernel = [2]int{5, 10}

// errSwitchRefused marks a cluster the preflight found unfit for Cilium.
// Nothing was touched: it stays on flannel and the run goes on.
var errSwitchRefused = errors.New("the cluster cannot move to Cilium yet")

// flannelInTheWay is set when Run() could not retire flannel: Register()
// still runs then, and must not install Cilium next to it.
var flannelInTheWay atomic.Bool

// previewDriver stands in for the commitment a dry run cannot write.
var previewDriver atomic.Value

// committedDriver is the driver master-0 committed the cluster to, "" before
// any switch.
func committedDriver() string {
	if driver, _ := previewDriver.Load().(string); driver != "" {
		return driver
	}
	c, _ := config.CommittedNetworkDriver()
	return c.Driver
}

func committed() bool {
	return committedDriver() == config.CiliumDriver
}

// FlannelStays reports whether master-0 was asked for Cilium while flannel is
// still the cluster's network.
func FlannelStays(cfg config.Config) bool {
	return cfg.IsFirstMaster() && cfg.Shared.NetworkDriver == config.CiliumDriver && !committed()
}

// CiliumStays reports whether master-0 was asked for flannel while Cilium is
// still the cluster's network.
func CiliumStays(cfg config.Config) bool {
	return cfg.IsFirstMaster() && cfg.Shared.NetworkDriver == config.FlannelDriver && committed()
}

// chartVersions steps one Cilium minor at a time along the Kubernetes minors:
// Cilium supports upgrades between adjacent minors only.
var chartVersions = map[string]string{
	"1.30": "1.18.17",
	"1.32": "1.19.11",
	"1.34": "1.20.6",
}

// flannelNamespaces hold the Helm release and the pre-Helm manifest flannel.
var flannelNamespaces = []string{"kube-flannel", "kube-system"}

type Module struct{}

type Resource struct {
	pulumi.ResourceState
}

func (Module) PhaseID() string { return "cluster-cilium" }

func (Module) Dependencies() []string { return []string{"cluster-rbac"} }

// Supported reports whether a Cilium release exists for this Kubernetes.
func Supported(kubeTag string) bool {
	return kubeletconfig.KubeMinorAtLeast(kubeTag, MinKubeMinor)
}

func chartVersion(kubeTag string) string {
	return config.LookupByKubeVersion(chartVersions, kubeTag)
}

func (Module) Run(ctx context.Context, cfg config.Config, req moduleapi.Request) (moduleapi.Result, error) {
	if !cfg.IsFirstMaster() {
		return clusterhelm.SkipResult()
	}
	flannelInTheWay.Store(false)
	ciliumInTheWay.Store(false)
	previewDriver.Store("")
	switch cfg.Shared.NetworkDriver {
	case config.CiliumDriver:
		return runTakeOver(ctx, cfg, req)
	case config.FlannelDriver:
		return runHandBack(ctx, cfg, req)
	}
	return clusterhelm.SkipResult()
}

func runTakeOver(ctx context.Context, cfg config.Config, req moduleapi.Request) (moduleapi.Result, error) {
	changes, err := takeOver(ctx, cfg, host.NewExecutor(req.Apply, req.Logger))
	switch {
	case errors.Is(err, errSwitchRefused):
		if req.Logger != nil {
			req.Logger.Warnf("cluster-cilium: %v", err)
		}
		return moduleapi.Result{Warnings: []string{err.Error()}}, nil
	case err != nil && req.Apply:
		flannelInTheWay.Store(true)
		return moduleapi.Result{Changes: changes}, err
	case err != nil:
		// A dry run on a node that cannot read the cluster yet plans what it
		// was asked for.
		if req.Logger != nil {
			req.Logger.Warnf("cluster-cilium: the switch could not be checked: %v", err)
		}
	}
	if !req.Apply {
		previewDriver.Store(config.CiliumDriver)
	}
	res, err := clusterhelm.RunNoop(ctx, cfg, req, true, releaseName, Namespace)
	res.Changes = append(changes, res.Changes...)
	return res, err
}

// takeOver commits master-0 to Cilium, then stops flannel itself: Pulumi
// uninstalls the flannel release only at the end of the run, and until then
// its pods would restore the devices and CNI configuration Cilium replaces.
func takeOver(ctx context.Context, cfg config.Config, executor *host.Executor) ([]host.Change, error) {
	var live []string
	for _, ns := range flannelNamespaces {
		found, err := daemonSetExists(executor, ns, flannelDS)
		if err != nil {
			return nil, fmt.Errorf("look up flannel in %s: %w", ns, err)
		}
		if found {
			live = append(live, ns)
		}
	}
	var changes []host.Change
	if !config.CiliumAdopted() {
		if len(live) > 0 {
			if err := vetSwitch(ctx, cfg, executor); err != nil {
				return nil, err
			}
		}
		// Written before flannel goes: a run that dies in between resumes
		// the switch whatever heat-params says by then.
		commitment, err := commit(executor, cfg, config.CiliumDriver)
		if err != nil {
			return nil, fmt.Errorf("record the switch to Cilium: %w", err)
		}
		if commitment != nil {
			changes = append(changes, *commitment)
		}
	}
	// Left by a return to flannel that has not finished: once Cilium runs
	// again its init container must not clear the node under it.
	retiring, err := daemonSetExists(executor, Namespace, RetireDaemonSet)
	if err != nil {
		return changes, fmt.Errorf("look up the Cilium retire DaemonSet: %w", err)
	}
	if retiring {
		if err := executor.Run(kubectl, kubeconfig, "-n", Namespace, "delete", "daemonset", RetireDaemonSet,
			"--ignore-not-found=true", deleteTimeout); err != nil {
			return changes, fmt.Errorf("remove the Cilium retire DaemonSet: %w", err)
		}
		changes = append(changes, host.Change{Action: host.ActionDelete, Summary: "stopped clearing Cilium from the nodes"})
	}
	if len(live) == 0 {
		if retiring {
			// Pods started on the nodes it cleared are not on Cilium.
			return changes, recordMigration(executor, config.FlannelDriver)
		}
		return changes, nil
	}
	if err := removeFlannel(executor, live); err != nil {
		return changes, err
	}
	return append(changes, host.Change{
		Action:  host.ActionDelete,
		Summary: "removed the flannel DaemonSet ahead of the Cilium install",
	}), nil
}

// vetSwitch refuses a switch the preflight finds unfit. Cilium next to
// flannel is a switch another master-0 began: past refusing.
func vetSwitch(ctx context.Context, cfg config.Config, executor *host.Executor) error {
	installed, err := daemonSetExists(executor, Namespace, DaemonSet)
	if err != nil {
		return fmt.Errorf("look up Cilium: %w", err)
	}
	if installed {
		return nil
	}
	unfit, err := preflight(ctx, cfg, executor)
	if err != nil {
		return err
	}
	if unfit != "" {
		return fmt.Errorf("%w, it stays on flannel: %s", errSwitchRefused, unfit)
	}
	return nil
}

func daemonSetExists(executor *host.Executor, namespace, name string) (bool, error) {
	out, err := executor.RunCapture(kubectl, kubeconfig, "-n", namespace, "get", "daemonset", name,
		"--ignore-not-found=true", "-o", "name")
	return strings.TrimSpace(out) != "", err
}

func removeFlannel(executor *host.Executor, namespaces []string) error {
	if err := recordMigration(executor, config.FlannelDriver); err != nil {
		return err
	}

	for _, ns := range namespaces {
		if err := executor.Run(kubectl, kubeconfig, "-n", ns, "delete", "daemonset", flannelDS,
			"--ignore-not-found=true", deleteTimeout); err != nil {
			return fmt.Errorf("remove flannel from %s: %w", ns, err)
		}
		// A pod on a node that is down never finishes terminating; flannel
		// only sets its devices up at start, so a late exit is harmless.
		if err := executor.Run(kubectl, kubeconfig, "-n", ns, "wait", "--for=delete", "pod", "-l", flannelLabel,
			deleteTimeout); err != nil && executor.Logger != nil {
			executor.Logger.Warnf("cluster-cilium: flannel pods of %s still terminating: %v", ns, err)
		}
	}
	// What the pre-Helm manifest left next to its DaemonSet.
	_ = executor.Run(kubectl, kubeconfig, "-n", "kube-system", "delete", "configmap", "kube-flannel-cfg", "--ignore-not-found=true")
	_ = executor.Run(kubectl, kubeconfig, "-n", "kube-system", "delete", "serviceaccount", "flannel", "--ignore-not-found=true")
	return nil
}

// preflight returns what makes the cluster unfit for Cilium, or "".
func preflight(ctx context.Context, cfg config.Config, executor *host.Executor) (string, error) {
	// Only the VXLAN device is retired on the nodes (flannelCleanup).
	if backend := cfg.Shared.FlannelBackend; backend != "" && backend != "vxlan" {
		return fmt.Sprintf("its flannel runs the %s backend and only vxlan is taken over", backend), nil
	}
	out, err := executor.RunCapture(kubectl, kubeconfig, "get", "nodes", "-o",
		`jsonpath={range .items[*]}{.metadata.name}{"\t"}{.status.nodeInfo.kernelVersion}{"\n"}{end}`)
	if err != nil {
		return "", fmt.Errorf("list the node kernels: %w", err)
	}
	if old := oldKernelNodes(out); len(old) > 0 {
		return fmt.Sprintf("nodes run a kernel older than the Linux %d.%d Cilium needs: %s",
			minKernel[0], minKernel[1], strings.Join(old, ", ")), nil
	}
	if err := probeChartRepo(ctx, repoURL); err != nil {
		return fmt.Sprintf("the Cilium chart repository %s is unreachable: %v", repoURL, err), nil
	}
	// Without them no agent ever starts, and flannel is gone by then.
	for _, image := range requiredImages(cfg, chartVersion(cfg.Shared.KubeTag)) {
		if err := probeImage(ctx, image); err != nil {
			return fmt.Sprintf("the image %s cannot be pulled: %v", image, err), nil
		}
	}
	return "", nil
}

func registry(cfg config.Config) string {
	if prefix := cfg.Shared.ContainerInfraPrefix; prefix != "" {
		return prefix
	}
	return upstreamRegistry
}

// requiredImages are the agent and the operator, whose CRDs the agent waits
// for. The chart appends "-generic" to the operator repository.
func requiredImages(cfg config.Config, version string) []string {
	return []string{
		registry(cfg) + "cilium:v" + version,
		registry(cfg) + "operator-generic:v" + version,
	}
}

// oldKernelNodes lists the "name\tkernel" lines whose kernel predates
// minKernel. A version it cannot read is left for the agent to judge.
func oldKernelNodes(nodes string) []string {
	var old []string
	for _, line := range strings.Split(strings.TrimSpace(nodes), "\n") {
		name, kernel, _ := strings.Cut(line, "\t")
		var major, minor int
		if n, _ := fmt.Sscanf(kernel, "%d.%d", &major, &minor); n != 2 {
			continue
		}
		if major < minKernel[0] || (major == minKernel[0] && minor < minKernel[1]) {
			old = append(old, name+" ("+kernel+")")
		}
	}
	return old
}

var probeChartRepo = func(ctx context.Context, repo string) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, repo+"index.yaml", nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode >= http.StatusInternalServerError {
		return fmt.Errorf("it answered %s", resp.Status)
	}
	return nil
}

const manifestTypes = "application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, " +
	"application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json"

// registryClient follows the registry to its token realm and its redirects,
// so it leaves https for nothing and dials no loopback or link-local address
// (the metadata service).
var registryClient = &http.Client{Transport: guardedTransport(), CheckRedirect: httpsOnly}

func guardedTransport() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// Behind a proxy the dial guard would see the proxy, not the registry.
	transport.Proxy = nil
	transport.DialContext = (&net.Dialer{Timeout: 10 * time.Second, Control: refuseLocalAddress}).DialContext
	return transport
}

func refuseLocalAddress(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	if ip := net.ParseIP(host); ip == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() {
		return fmt.Errorf("%s is not an address a registry is asked at", address)
	}
	return nil
}

func httpsOnly(req *http.Request, via []*http.Request) error {
	if req.URL.Scheme != "https" {
		return fmt.Errorf("redirected off https to %s", req.URL.Host)
	}
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	return nil
}

// probeImage asks the image's registry for its manifest. Only a registry that
// cannot be reached or does not have the image fails it: one that wants
// credentials, or a reference that names no registry host, is left to the
// nodes.
var probeImage = func(ctx context.Context, image string) error {
	registryHost, path, _ := strings.Cut(image, "/")
	colon := strings.LastIndex(path, ":")
	if colon < 0 || !strings.ContainsAny(registryHost, ".:") {
		return nil
	}
	if registryHost == "docker.io" || registryHost == "index.docker.io" {
		// The name of Docker Hub is not where its API answers.
		registryHost = "registry-1.docker.io"
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	repository, tag := path[:colon], path[colon+1:]
	manifest := "https://" + registryHost + "/v2/" + repository + "/manifests/" + tag
	resp, err := headManifest(ctx, manifest, "")
	if err == nil && resp.StatusCode == http.StatusUnauthorized {
		if token := anonymousToken(ctx, resp.Header.Get("WWW-Authenticate"), repository); token != "" {
			resp, err = headManifest(ctx, manifest, token)
		}
	}
	switch {
	case err != nil:
		return err
	case resp.StatusCode == http.StatusNotFound:
		return errors.New("the registry does not have it")
	case resp.StatusCode >= http.StatusInternalServerError:
		return fmt.Errorf("the registry answered %s", resp.Status)
	}
	return nil
}

func headManifest(ctx context.Context, manifest, token string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, manifest, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", manifestTypes)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := registryClient.Do(req)
	if err != nil {
		return nil, err
	}
	resp.Body.Close()
	return resp, nil
}

// anonymousToken answers a registry's Bearer challenge without credentials,
// the way a public image is pulled. It returns "" when that is not possible.
func anonymousToken(ctx context.Context, challenge, repository string) string {
	scheme, params, _ := strings.Cut(challenge, " ")
	if !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	fields := map[string]string{}
	for _, field := range strings.Split(params, ",") {
		key, value, _ := strings.Cut(strings.TrimSpace(field), "=")
		fields[key] = strings.Trim(value, `"`)
	}
	realm, err := url.Parse(fields["realm"])
	if err != nil || realm.Scheme != "https" {
		return ""
	}
	query := realm.Query()
	query.Set("service", fields["service"])
	query.Set("scope", "repository:"+repository+":pull")
	realm.RawQuery = query.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, realm.String(), nil)
	if err != nil {
		return ""
	}
	resp, err := registryClient.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	var granted struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&granted) != nil {
		return ""
	}
	if granted.Token != "" {
		return granted.Token
	}
	return granted.AccessToken
}

func (Module) Register(ctx *pulumi.Context, name string, heat *moduleapi.HeatParamsComponent, opts ...pulumi.ResourceOption) (pulumi.Resource, error) {
	cfg := heat.Cfg
	wanted := (cfg.Shared.NetworkDriver == config.CiliumDriver && committed()) || CiliumStays(cfg)
	if !cfg.IsFirstMaster() || !wanted || flannelInTheWay.Load() {
		return clusterhelm.RegisterSkipped(ctx, "magnum:cluster:Cilium", name, opts...)
	}

	res := &Resource{}
	if err := ctx.RegisterComponentResource("magnum:cluster:Cilium", name, res, opts...); err != nil {
		return nil, err
	}
	childOpts := append(opts, pulumi.Parent(res))

	version := chartVersion(cfg.Shared.KubeTag)
	if _, err := clusterhelm.DeployHelmRelease(ctx, name+"-chart", clusterhelm.HelmReleaseArgs{
		ReleaseName: releaseName,
		Namespace:   Namespace,
		Chart:       "cilium",
		Version:     version,
		RepoURL:     repoURL,
		Values:      values(cfg, version),
	}, childOpts...); err != nil {
		return nil, err
	}

	if err := ctx.RegisterResourceOutputs(res, pulumi.Map{
		"networkDriver": pulumi.String(config.CiliumDriver),
		"ciliumVersion": pulumi.String(version),
	}); err != nil {
		return nil, err
	}
	return res, nil
}

func values(cfg config.Config, version string) map[string]interface{} {
	replicas := 2
	if cfg.Master == nil || cfg.Master.NumberOfMasters <= 1 {
		replicas = 1
	}
	operator := map[string]interface{}{"replicas": replicas}
	v := map[string]interface{}{
		// Pod CIDRs stay the per-node ranges kube-controller-manager
		// allocates, so a cluster switched from flannel keeps its address
		// plan and needs no second pod network.
		"ipam":           map[string]interface{}{"mode": "kubernetes"},
		"routingMode":    "tunnel",
		"tunnelProtocol": "vxlan",
		// kube-proxy keeps running as a host service on every node.
		"kubeProxyReplacement": "false",
		"hubble":               map[string]interface{}{"enabled": false},
		"operator":             operator,
	}
	if prefix := cfg.Shared.ContainerInfraPrefix; prefix != "" {
		// Tags stay the chart's; its digests name the upstream registry.
		v["image"] = map[string]interface{}{"repository": prefix + "cilium", "useDigest": false}
		operator["image"] = map[string]interface{}{"repository": prefix + "operator", "useDigest": false}
		v["envoy"] = map[string]interface{}{
			"image": map[string]interface{}{"repository": prefix + "cilium-envoy", "useDigest": false},
		}
	}
	v["extraInitContainers"] = []interface{}{flannelCleanup(requiredImages(cfg, version)[0])}
	return v
}

// flannelCleanup deletes, before a node's agent starts, the devices flannel
// left there (the agent pod is on the host network). flannel.1 goes last and
// gates the rest: cni0 is also the bridge CNI plugin's default bridge name.
func flannelCleanup(image string) map[string]interface{} {
	return map[string]interface{}{
		"name":  "retire-flannel",
		"image": image,
		"command": []interface{}{
			"sh", "-c", "if ip link show flannel.1 >/dev/null 2>&1; then " +
				"ip link delete cni0 2>/dev/null; ip link delete flannel.1; fi",
		},
		"securityContext": map[string]interface{}{
			"seLinuxOptions": map[string]interface{}{"level": "s0", "type": "spc_t"},
			"capabilities": map[string]interface{}{
				"drop": []interface{}{"ALL"},
				"add":  []interface{}{"NET_ADMIN"},
			},
		},
	}
}
