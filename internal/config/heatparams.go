package config

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/ventus-ag/magnum-bootstrap/internal/kubeletconfig"
)

func Load(path string) (Config, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read %s: %w", path, err)
	}

	raw, err := parseHeatParams(string(content))
	if err != nil {
		return Config{}, fmt.Errorf("parse %s: %w", path, err)
	}

	sum := sha256.Sum256(content)
	driverGeneration := parseInt64(raw["NETWORK_DRIVER_GENERATION"])
	cfg := Config{
		InputChecksum: hex.EncodeToString(sum[:]),
		Raw:           raw,
		Shared: SharedConfig{
			InstanceName:              raw["INSTANCE_NAME"],
			NodegroupRole:             raw["NODEGROUP_ROLE"],
			NodegroupName:             raw["NODEGROUP_NAME"],
			Arch:                      raw["ARCH"],
			TLSDisabled:               parseBool(raw["TLS_DISABLED"]),
			KubeTag:                   raw["KUBE_TAG"],
			KubeVersion:               raw["KUBE_VERSION"],
			KubeAPIPort:               parseInt(raw["KUBE_API_PORT"]),
			ClusterUUID:               raw["CLUSTER_UUID"],
			NetworkDriver:             resolveNetworkDriver(raw["NETWORK_DRIVER"], driverGeneration),
			NetworkDriverGeneration:   driverGeneration,
			ContainerRuntime:          raw["CONTAINER_RUNTIME"],
			SELinuxMode:               raw["SELINUX_MODE"],
			ReconcilerVersion:         raw["RECONCILER_VERSION"],
			ReconcilerBinaryURL:       raw["RECONCILER_BINARY_URL"],
			ReconcilerBinaryURLSHA256: raw["RECONCILER_BINARY_URL_SHA256"],
			AuthURL:                   raw["AUTH_URL"],
			TrusteeUserID:             raw["TRUSTEE_USER_ID"],
			TrusteePassword:           raw["TRUSTEE_PASSWORD"],
			TrustID:                   raw["TRUST_ID"],
			OctaviaEnabled:            parseBool(raw["OCTAVIA_ENABLED"]),
			ClusterSubnet:             raw["CLUSTER_SUBNET"],
			ExternalNetworkID:         raw["EXTERNAL_NETWORK_ID"],
			ClusterNetworkName:        raw["CLUSTER_NETWORK_NAME"],
			HTTPProxy:                 raw["HTTP_PROXY"],
			HTTPSProxy:                raw["HTTPS_PROXY"],
			NoProxy:                   raw["NO_PROXY"],

			CgroupDriver:          raw["CGROUP_DRIVER"],
			UsePodman:             parseBool(raw["USE_PODMAN"]),
			ContainerInfraPrefix:  raw["CONTAINER_INFRA_PREFIX"],
			HeatContainerAgentTag: raw["HEAT_CONTAINER_AGENT_TAG"],

			KubeNodeIP:       raw["KUBE_NODE_IP"],
			KubeNodePublicIP: raw["KUBE_NODE_PUBLIC_IP"],

			PortalNetworkCIDR: raw["PORTAL_NETWORK_CIDR"],
			PodsNetworkCIDR:   raw["PODS_NETWORK_CIDR"],

			KubeAllowPriv:        raw["KUBE_ALLOW_PRIV"],
			AdmissionControlList: raw["ADMISSION_CONTROL_LIST"],
			KeystoneAuthEnabled:  parseBool(raw["KEYSTONE_AUTH_ENABLED"]),
			CloudProviderEnabled: parseBool(raw["CLOUD_PROVIDER_ENABLED"]),

			CertManagerAPI:               parseBool(raw["CERT_MANAGER_API"]),
			CAKey:                        raw["CA_KEY"],
			KubeServiceAccountKey:        raw["KUBE_SERVICE_ACCOUNT_KEY"],
			KubeServiceAccountPrivateKey: raw["KUBE_SERVICE_ACCOUNT_PRIVATE_KEY"],
			// Secure default: a missing VERIFY_CA means VERIFY, matching
			// Magnum's own verify_ca default. Heat always writes an explicit
			// value, so this only affects hand-fed heat-params — where
			// silently disabling TLS verification to Keystone/Magnum (the
			// old parseBool default) is the wrong surprise.
			VerifyCA:  !parseFalse(raw["VERIFY_CA"]),
			MagnumURL: raw["MAGNUM_URL"],

			DNSServiceIP:     raw["DNS_SERVICE_IP"],
			DNSClusterDomain: raw["DNS_CLUSTER_DOMAIN"],

			DockerVolume:        raw["DOCKER_VOLUME"],
			DockerVolumeSize:    parseInt(raw["DOCKER_VOLUME_SIZE"]),
			DockerStorageDriver: raw["DOCKER_STORAGE_DRIVER"],
			EnableCinder:        !parseFalse(raw["ENABLE_CINDER"]),

			InsecureRegistryURL: raw["INSECURE_REGISTRY_URL"],

			KubeletOptions:        raw["KUBELET_OPTIONS"],
			KubeAPIOptions:        raw["KUBEAPI_OPTIONS"],
			KubeControllerOptions: raw["KUBECONTROLLER_OPTIONS"],
			KubeProxyOptions:      raw["KUBEPROXY_OPTIONS"],
			KubeSchedulerOptions:  raw["KUBESCHEDULER_OPTIONS"],

			KubeSchedulerScoringStrategy: raw["KUBE_SCHEDULER_SCORING_STRATEGY"],
			KubeFiles:                    raw["KUBE_FILES"],

			LeadNodeRoleName: raw["LEAD_NODE_ROLE_NAME"],
			KubeImageDigest:  raw["KUBE_IMAGE_DIGEST"],

			RegionName: raw["REGION_NAME"],

			FlannelBackend:     raw["FLANNEL_BACKEND"],
			FlannelNetworkCIDR: raw["FLANNEL_NETWORK_CIDR"],

			KubeDashboardEnabled: parseBool(raw["KUBE_DASHBOARD_ENABLED"]),

			MetricsServerEnabled: parseBool(raw["METRICS_SERVER_ENABLED"]),

			AutoHealingEnabled:    parseBool(raw["AUTO_HEALING_ENABLED"]),
			AutoHealingController: raw["AUTO_HEALING_CONTROLLER"],

			AutoScalingEnabled: parseBool(raw["AUTO_SCALING_ENABLED"]),
			MinNodeCount:       parseInt(raw["MIN_NODE_COUNT"]),
			MaxNodeCount:       parseInt(raw["MAX_NODE_COUNT"]),

			VolumeDriver:     raw["VOLUME_DRIVER"],
			CinderCSIEnabled: parseBool(raw["CINDER_CSI_ENABLED"]),

			CinderCSIDefaultStorageClass: raw["CINDER_CSI_DEFAULT_STORAGE_CLASS"],
			ManilaCSIEnabled:             parseBool(raw["MANILA_CSI_ENABLED"]),
			ManilaShareType:              raw["MANILA_SHARE_TYPE"],

			GPUOperatorEnabled:   parseBool(raw["GPU_OPERATOR_ENABLED"]),
			OSAutoUpgradeEnabled: parseBool(raw["OS_AUTOUPGRADE_ENABLED"]),

			PostInstallManifestURL: raw["POST_INSTALL_MANIFEST_URL"],
		},
		Trigger: TriggerConfig{
			CARotationID: strings.TrimSpace(raw["CA_ROTATION_ID"]),
		},
	}

	// Per-nodegroup node labels/taints. Invalid entries are skipped with
	// warnings (surfaced by prereq-validation) — never wedge the node on them.
	nodeLabels, labelWarnings := ParseNodeLabels(raw["NODE_LABELS"])
	nodeTaints, taintWarnings := ParseNodeTaints(raw["NODE_TAINTS"])
	cfg.Shared.NodeLabels = nodeLabels
	cfg.Shared.NodeTaints = nodeTaints
	cfg.Shared.NodeMetadataWarnings = append(labelWarnings, taintWarnings...)

	// Node OS family: an explicit OS_DISTRO heat-param wins (handy for tests),
	// otherwise detect from the node's os-release. Unknown ⇒ IsFCoS() (default).
	if d := strings.ToLower(strings.TrimSpace(raw["OS_DISTRO"])); d != "" {
		cfg.Distro = d
	} else {
		cfg.Distro = detectDistro()
	}

	role := strings.ToLower(strings.TrimSpace(raw["NODEGROUP_ROLE"]))
	switch role {
	case "master", "control-plane":
		cfg.Master = &MasterConfig{
			NumberOfMasters:       parseInt(raw["NUMBER_OF_MASTERS"]),
			KubeAPIPublicAddress:  raw["KUBE_API_PUBLIC_ADDRESS"],
			KubeAPIPrivateAddress: raw["KUBE_API_PRIVATE_ADDRESS"],
			InitialCluster:        raw["ETCD_INITIAL_CLUSTER"],
			MasterHostname:        raw["MASTER_HOSTNAME"],
			EtcdLBVIP:             raw["ETCD_LB_VIP"],
			EtcdVolume:            raw["ETCD_VOLUME"],
			EtcdVolumeSize:        parseInt(raw["ETCD_VOLUME_SIZE"]),
		}
	case "worker", "minion":
		cfg.Worker = workerConfigFromRaw(raw)
	default:
		// Magnum allows arbitrary nodegroup roles (`--role <anything>`); such
		// nodegroups are instantiated from kubeminion.yaml and the legacy
		// bash ran the minion scripts for them regardless of the role string.
		// Treat any non-empty custom role as a worker instead of bricking the
		// node with "unable to determine node role". An empty role stays
		// unknown — that is a genuine misconfiguration.
		if role != "" {
			cfg.Worker = workerConfigFromRaw(raw)
		}
	}

	// KUBE_VERSION comes from cluster.coe_version, which Heat defaults to a
	// stale value (v1.18.2) and only syncs when the kube_tag label exists. An
	// empty/garbage value would floor every version map to its lowest entry
	// (e.g. metrics-server chart 3.11 on a 1.33 cluster) — fall back to the
	// authoritative KUBE_TAG instead.
	if _, ok := parseMajorMinor(cfg.Shared.KubeVersion); !ok {
		cfg.Shared.KubeVersion = cfg.Shared.KubeTag
	}

	// Old host-docker clusters predate dockershim removal (Kubernetes 1.24).
	// CONTAINER_RUNTIME=host-docker means "use the FCoS-baked moby+containerd",
	// which is non-viable for kubelet >= 1.24: there is no dockershim, kubelet
	// talks CRI v1 directly to containerd, and the baked containerd is far too
	// old (1.5, CRI v1alpha2 only). For >= 1.24 the only correct runtime is a
	// reconciler-managed modern containerd, so ignore the stale label and let
	// the container-runtime module install + own containerd. Pre-1.24 keeps the
	// legacy host-docker behavior.
	if strings.EqualFold(cfg.Shared.ContainerRuntime, "host-docker") &&
		kubeletconfig.KubeMinorAtLeast(cfg.Shared.KubeTag, 24) {
		cfg.Shared.ContainerRuntime = "containerd"
	}

	return cfg, nil
}

func parseHeatParams(content string) (map[string]string, error) {
	raw := make(map[string]string)
	scanner := bufio.NewScanner(strings.NewReader(content))
	lineNo := 0

	// Raise the token limit: bufio.Scanner defaults to 64KiB per line, and a
	// single oversized value (inlined policy JSON, large CA bundle) would
	// brick every reconcile with an obscure "token too long".
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		key, value, ok := strings.Cut(line, "=")
		// Tolerate stray non-KEY=VALUE lines (hand-edited file, wrapped
		// line): skipping one unparseable line loses at most one param and
		// the next reconcile still runs; hard-failing bricks the node until
		// someone fixes the file by hand.
		if !ok || strings.TrimSpace(key) == "" {
			continue
		}

		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		raw[key] = decodeValue(value)
	}

	if err := scanner.Err(); err != nil {
		return nil, err
	}

	return raw, nil
}

func decodeValue(v string) string {
	if len(v) >= 2 && strings.HasPrefix(v, "\"") && strings.HasSuffix(v, "\"") {
		unquoted, err := strconv.Unquote(v)
		if err == nil {
			return unquoted
		}
	}

	if len(v) >= 2 && strings.HasPrefix(v, "'") && strings.HasSuffix(v, "'") {
		return v[1 : len(v)-1]
	}

	return v
}

func workerConfigFromRaw(raw map[string]string) *WorkerConfig {
	return &WorkerConfig{
		KubeMasterIP:      raw["KUBE_MASTER_IP"],
		EtcdServerIP:      raw["ETCD_SERVER_IP"],
		RegistryEnabled:   parseBool(raw["REGISTRY_ENABLED"]),
		RegistryPort:      parseInt(raw["REGISTRY_PORT"]),
		RegistryContainer: raw["REGISTRY_CONTAINER"],
		RegistryInsecure:  parseBool(raw["REGISTRY_INSECURE"]),
		RegistryChunksize: parseInt(raw["REGISTRY_CHUNKSIZE"]),
		SwiftRegion:       raw["SWIFT_REGION"],
		TrusteeUsername:   raw["TRUSTEE_USERNAME"],
		TrusteeDomainID:   raw["TRUSTEE_DOMAIN_ID"],
	}
}
