package clustercilium

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ventus-ag/magnum-bootstrap/internal/config"
)

func TestChartVersionFollowsKubernetes(t *testing.T) {
	for kubeTag, want := range map[string]string{
		"v1.30.10": "1.18.17",
		"v1.31.6":  "1.18.17",
		"v1.32.2":  "1.19.11",
		"v1.33.13": "1.19.11",
		"v1.34.9":  "1.20.5",
		"v1.36.2":  "1.20.5",
		"v1.40.0":  "1.20.5",
	} {
		if got := chartVersion(kubeTag); got != want {
			t.Errorf("chartVersion(%s) = %s, want %s", kubeTag, got, want)
		}
	}
}

func TestSupported(t *testing.T) {
	for kubeTag, want := range map[string]bool{
		"v1.28.4": false, "v1.29.14": false, "v1.30.0": true, "v1.36.2": true,
	} {
		if got := Supported(kubeTag); got != want {
			t.Errorf("Supported(%s) = %v, want %v", kubeTag, got, want)
		}
	}
}

func ciliumConfig(masters int, prefix string) config.Config {
	return config.Config{
		Shared: config.SharedConfig{NetworkDriver: config.CiliumDriver, KubeTag: "v1.34.9", ContainerInfraPrefix: prefix},
		Master: &config.MasterConfig{NumberOfMasters: masters},
	}
}

func TestValuesKeepTheFlannelAddressPlanAndKubeProxy(t *testing.T) {
	v := values(ciliumConfig(1, ""), "1.20.5")

	if got := v["ipam"].(map[string]interface{})["mode"]; got != "kubernetes" {
		t.Errorf("ipam.mode = %v, want kubernetes", got)
	}
	if got := v["kubeProxyReplacement"]; got != "false" {
		t.Errorf("kubeProxyReplacement = %v, want \"false\"", got)
	}
	if got := v["operator"].(map[string]interface{})["replicas"]; got != 1 {
		t.Errorf("single-master operator replicas = %v, want 1", got)
	}
	if _, overridden := v["image"]; overridden {
		t.Error("image overridden without a registry prefix")
	}
	init := v["extraInitContainers"].([]interface{})[0].(map[string]interface{})
	if got := init["image"]; got != "quay.io/cilium/cilium:v1.20.5" {
		t.Errorf("cleanup image = %v, want the agent image", got)
	}
	caps := init["securityContext"].(map[string]interface{})["capabilities"].(map[string]interface{})
	if got := caps["add"]; !reflect.DeepEqual(got, []interface{}{"NET_ADMIN"}) {
		t.Errorf("cleanup capabilities = %v, want NET_ADMIN only", got)
	}
}

// Cilium supports upgrades between adjacent minors only, and the fork lets a
// Cilium cluster move one Kubernetes minor per upgrade.
func TestChartVersionsNeverSkipACiliumMinor(t *testing.T) {
	ciliumMinor := func(kubeMinor int) int {
		var major, minor int
		version := chartVersion(fmt.Sprintf("v1.%d.0", kubeMinor))
		if _, err := fmt.Sscanf(version, "%d.%d", &major, &minor); err != nil {
			t.Fatalf("chart version %q for Kubernetes 1.%d: %v", version, kubeMinor, err)
		}
		return minor
	}
	for kubeMinor := MinKubeMinor; kubeMinor < MinKubeMinor+20; kubeMinor++ {
		if step := ciliumMinor(kubeMinor+1) - ciliumMinor(kubeMinor); step < 0 || step > 1 {
			t.Errorf("Kubernetes 1.%d -> 1.%d moves Cilium by %d minors", kubeMinor, kubeMinor+1, step)
		}
	}
}

func TestOldKernelNodes(t *testing.T) {
	nodes := "master-0\t6.8.5-301.fc40.x86_64\n" +
		"worker-0\t5.10.0-8-amd64\n" +
		"worker-1\t5.9.16-200.fc33.x86_64\n" +
		"worker-2\t4.18.0-553.el8\n" +
		"worker-3\tunreadable\n"

	got := oldKernelNodes(nodes)

	want := []string{"worker-1 (5.9.16-200.fc33.x86_64)", "worker-2 (4.18.0-553.el8)"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("oldKernelNodes = %v, want %v", got, want)
	}
	if got := oldKernelNodes(""); got != nil {
		t.Errorf("oldKernelNodes of no nodes = %v", got)
	}
}

func TestRequiredImagesFollowTheRegistryOfTheValues(t *testing.T) {
	for prefix, want := range map[string][]string{
		"":                       {"quay.io/cilium/cilium:v1.20.5", "quay.io/cilium/operator-generic:v1.20.5"},
		"registry.local/mirror/": {"registry.local/mirror/cilium:v1.20.5", "registry.local/mirror/operator-generic:v1.20.5"},
	} {
		if got := requiredImages(ciliumConfig(1, prefix), "1.20.5"); !reflect.DeepEqual(got, want) {
			t.Errorf("requiredImages(prefix %q) = %v, want %v", prefix, got, want)
		}
	}
}

// registryStub serves handler as the registry of the returned image.
func registryStub(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	srv := httptest.NewTLSServer(handler)
	prev := registryClient
	registryClient = srv.Client()
	t.Cleanup(func() {
		registryClient = prev
		srv.Close()
	})
	return strings.TrimPrefix(srv.URL, "https://") + "/mirror/cilium:v1.20.5"
}

func TestProbeImageFailsOnlyWhatNoNodeCouldPull(t *testing.T) {
	for name, tc := range map[string]struct {
		status  int
		wantErr string
	}{
		"served":             {status: http.StatusOK},
		"missing":            {status: http.StatusNotFound, wantErr: "does not have it"},
		"registry failing":   {status: http.StatusServiceUnavailable, wantErr: "503"},
		"credentials wanted": {status: http.StatusUnauthorized},
		"access denied":      {status: http.StatusForbidden},
	} {
		t.Run(name, func(t *testing.T) {
			image := registryStub(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodHead || r.URL.Path != "/v2/mirror/cilium/manifests/v1.20.5" ||
					!strings.Contains(r.Header.Get("Accept"), "application/vnd.oci.image.index.v1+json") {
					t.Errorf("unexpected request %s %s (Accept %q)", r.Method, r.URL, r.Header.Get("Accept"))
				}
				w.WriteHeader(tc.status)
			})

			err := probeImage(context.Background(), image)

			if (tc.wantErr == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.wantErr)) {
				t.Errorf("probeImage = %v, want error containing %q", err, tc.wantErr)
			}
		})
	}
}

// A public image is served only to a token the registry hands out to anyone.
func TestProbeImageAnswersAnAnonymousTokenChallenge(t *testing.T) {
	for tagStatus, wantErr := range map[int]bool{http.StatusOK: false, http.StatusNotFound: true} {
		image := registryStub(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/token":
				query := r.URL.Query()
				if query.Get("service") != "registry.local" || query.Get("scope") != "repository:mirror/cilium:pull" {
					t.Errorf("token asked with %s", r.URL.RawQuery)
				}
				fmt.Fprint(w, `{"token": "anonymous"}`)
			case r.Header.Get("Authorization") == "Bearer anonymous":
				w.WriteHeader(tagStatus)
			default:
				w.Header().Set("WWW-Authenticate", `Bearer realm="https://`+r.Host+`/token",service="registry.local"`)
				w.WriteHeader(http.StatusUnauthorized)
			}
		})

		if err := probeImage(context.Background(), image); (err != nil) != wantErr {
			t.Errorf("probeImage with the tag answering %d = %v, want error %v", tagStatus, err, wantErr)
		}
	}
}

func TestProbeImageReportsAnUnreachableRegistry(t *testing.T) {
	asked := 0
	prev := registryClient
	registryClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		asked++
		return nil, errors.New("dial tcp: no route to host")
	})}
	defer func() { registryClient = prev }()

	if err := probeImage(context.Background(), "registry.local/mirror/cilium:v1.20.5"); err == nil {
		t.Error("probeImage passed an image whose registry cannot be reached")
	}
	// A reference without a registry host is resolved by the node's runtime.
	if err := probeImage(context.Background(), "mirror/cilium:v1.20.5"); err != nil || asked != 1 {
		t.Errorf("probeImage of a hostless reference = %v after %d requests, want it left to the nodes", err, asked)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestProbeImageAsksDockerHubWhereItsAPIAnswers(t *testing.T) {
	var asked []string
	prev := registryClient
	registryClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		asked = append(asked, r.URL.Host)
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})}
	defer func() { registryClient = prev }()

	for _, image := range []string{"docker.io/cilium/cilium:v1.20.5", "index.docker.io/cilium/cilium:v1.20.5"} {
		if err := probeImage(context.Background(), image); err != nil {
			t.Errorf("probeImage(%s) = %v", image, err)
		}
	}
	if want := []string{"registry-1.docker.io", "registry-1.docker.io"}; !reflect.DeepEqual(asked, want) {
		t.Errorf("asked %v, want %v", asked, want)
	}
}

// The registry names where the probe goes next: the realm of its challenge
// and every redirect.
func TestRegistryClientIsNotLedToTheNodeOrOffHTTPS(t *testing.T) {
	for address, refused := range map[string]bool{
		"127.0.0.1:443":       true,
		"[::1]:443":           true,
		"169.254.169.254:80":  true,
		"[fe80::1%eth0]:443":  true,
		"0.0.0.0:443":         true,
		"10.0.0.5:443":        false,
		"93.184.216.34:443":   false,
		"[2001:db8::10]:5000": false,
	} {
		if err := refuseLocalAddress("tcp", address, nil); (err != nil) != refused {
			t.Errorf("refuseLocalAddress(%s) = %v, want refused %v", address, err, refused)
		}
	}

	metadata := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the probe followed a redirect off https")
	}))
	defer metadata.Close()
	registry := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, metadata.URL, http.StatusFound)
	}))
	defer registry.Close()
	prev := registryClient
	registryClient = registry.Client()
	registryClient.CheckRedirect = httpsOnly
	defer func() { registryClient = prev }()

	image := strings.TrimPrefix(registry.URL, "https://") + "/mirror/cilium:v1.20.5"
	if err := probeImage(context.Background(), image); err == nil || !strings.Contains(err.Error(), "off https") {
		t.Errorf("probeImage = %v, want the redirect refused", err)
	}

	// The client the reconciler runs with does not dial this node at all.
	registryClient = prev
	if err := probeImage(context.Background(), image); err == nil || !strings.Contains(err.Error(), "not an address") {
		t.Errorf("probeImage of a registry on loopback = %v, want the dial refused", err)
	}
}

func TestPreflightRefusesAFlannelBackendItDoesNotRetire(t *testing.T) {
	cfg := ciliumConfig(1, "")
	cfg.Shared.FlannelBackend = "host-gw"

	unfit, err := preflight(context.Background(), cfg, nil)

	if err != nil || !strings.Contains(unfit, "host-gw") {
		t.Errorf("preflight = %q, %v, want the host-gw backend refused", unfit, err)
	}
}

// cni0 is flannel's only next to flannel.1: the bridge CNI plugin names its
// own bridge the same. A flannel.1 that stays holds the port Cilium tunnels
// on, so the agent must not start over it.
func TestFlannelCleanupTouchesOnlyANodeFlannelLeftItsDeviceOn(t *testing.T) {
	const retired = "link show flannel.1\nlink delete cni0\nlink delete flannel.1\n"
	command := flannelCleanup("image")["command"].([]interface{})
	for name, tc := range map[string]struct {
		state     []string
		wantCalls string
		wantFail  bool
	}{
		"no flannel device":   {nil, "link show flannel.1\n", false},
		"flannel devices":     {[]string{"flannel.1"}, retired, false},
		"no bridge to delete": {[]string{"flannel.1", "fail-cni0"}, retired, false},
		"flannel.1 stays":     {[]string{"flannel.1", "fail-flannel.1"}, retired, true},
	} {
		dir := t.TempDir()
		ip := "#!/bin/sh\necho \"$*\" >> \"" + dir + "/calls\"\ncase \"$1 $2\" in\n" +
			"  \"link show\") [ -e \"" + dir + "/$3\" ] ;;\n" +
			"  \"link delete\") [ ! -e \"" + dir + "/fail-$3\" ] ;;\nesac\n"
		if err := os.WriteFile(filepath.Join(dir, "ip"), []byte(ip), 0o755); err != nil {
			t.Fatal(err)
		}
		for _, file := range tc.state {
			if err := os.WriteFile(filepath.Join(dir, file), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.Command(command[0].(string), command[1].(string), command[2].(string))
		cmd.Env = []string{"PATH=" + dir + ":" + os.Getenv("PATH")}
		if out, err := cmd.CombinedOutput(); (err != nil) != tc.wantFail {
			t.Errorf("%s: cleanup error = %v, want failure = %v\n%s", name, err, tc.wantFail, out)
		}
		calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
		if string(calls) != tc.wantCalls {
			t.Errorf("%s: ip ran %q, want %q", name, calls, tc.wantCalls)
		}
	}
}

func TestValuesScaleTheOperatorWithTheControlPlane(t *testing.T) {
	v := values(ciliumConfig(3, ""), "1.20.5")

	if got := v["operator"].(map[string]interface{})["replicas"]; got != 2 {
		t.Errorf("multi-master operator replicas = %v, want 2", got)
	}
}

func TestValuesRedirectEveryImageToTheMirror(t *testing.T) {
	v := values(ciliumConfig(3, "registry.local/mirror/"), "1.20.5")

	want := func(repository string) map[string]interface{} {
		return map[string]interface{}{"repository": repository, "useDigest": false}
	}
	if got := v["image"]; !reflect.DeepEqual(got, want("registry.local/mirror/cilium")) {
		t.Errorf("image = %v", got)
	}
	operator := v["operator"].(map[string]interface{})
	if got := operator["image"]; !reflect.DeepEqual(got, want("registry.local/mirror/operator")) {
		t.Errorf("operator.image = %v", got)
	}
	envoy := v["envoy"].(map[string]interface{})["image"]
	if !reflect.DeepEqual(envoy, want("registry.local/mirror/cilium-envoy")) {
		t.Errorf("envoy.image = %v", envoy)
	}
	init := v["extraInitContainers"].([]interface{})[0].(map[string]interface{})
	if got := init["image"]; got != "registry.local/mirror/cilium:v1.20.5" {
		t.Errorf("cleanup image = %v, want the mirrored agent image", got)
	}
}
