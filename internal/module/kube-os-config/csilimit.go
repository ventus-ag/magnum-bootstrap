package kubeosconfig

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/ventus-ag/magnum-bootstrap/internal/config"
	"github.com/ventus-ag/magnum-bootstrap/internal/host"
	clustercindercsi "github.com/ventus-ag/magnum-bootstrap/internal/module/cluster-cinder-csi"
)

const (
	// i440fx exposes 32 slots on pci-root; Nova never adds a pci-bridge.
	pciRootSlots = 32
	// virtio-scsi takes no PCI slot per LUN; validated with 40 live volumes.
	virtioSCSIVolumeLimit = 64
	maxCSIVolumeLimit     = 256

	kubeletDir = "/var/lib/kubelet"
)

type mountPoint struct {
	Source string
	Target string
}

type diskKind int

const (
	diskOther diskKind = iota
	diskVirtioBlk
	diskVirtioSCSI
)

type blockDisk struct {
	name   string
	kind   diskKind
	serial string
	top    string // PCI function on bus 00 the disk hangs off
	held   bool   // dm/md/LVM sits on top: not a raw CSI volume
}

// csiLimitProbe derives how many more Cinder volumes Nova can hot-attach. New
// attaches follow the root disk bus: virtio-blk costs one PCI slot (i440fx) or
// one PCIe root port (q35) per volume; anything else lands on virtio-scsi.
type csiLimitProbe struct {
	sysRoot      string
	mounts       []mountPoint
	swaps        []string
	ownedSerials []string
}

func newCSILimitProbe(cfg config.Config) csiLimitProbe {
	ids := []string{cfg.Shared.DockerVolume}
	if cfg.Master != nil {
		ids = append(ids, cfg.Master.EtcdVolume)
	}
	var owned []string
	for _, id := range ids {
		if id != "" {
			owned = append(owned, id)
		}
	}
	return csiLimitProbe{sysRoot: "/sys", mounts: readMounts("/proc/self/mounts"), swaps: readSwaps("/proc/swaps"), ownedSerials: owned}
}

// limit returns the per-node CSI attach limit; ok=false means the topology is
// unknown and the chart-wide fallback must apply.
func (p csiLimitProbe) limit() (int, bool) {
	disks := p.disks()
	nonCSI := p.nonCSIDisks()
	root := p.rootDisk()
	if root == "" {
		return 0, false
	}
	rootKind := diskOther
	for _, d := range disks {
		if d.name == root {
			rootKind = d.kind
		}
	}
	if rootKind != diskVirtioBlk {
		return virtioSCSIVolumeLimit, true
	}

	csiTops := map[string]bool{}
	for _, d := range disks {
		if d.kind != diskVirtioBlk || d.top == "" || d.held || nonCSI[d.name] || d.serial == "" || p.owned(d.serial) {
			continue
		}
		csiTops[d.top] = true
	}

	devices := p.pciDevices()
	ports := p.rootPorts(devices)
	var n int
	if len(ports) > 0 {
		for port, bus := range ports {
			if csiTops[port] || !busPopulated(devices, bus) {
				n++
			}
		}
	} else {
		used := map[string]bool{}
		for _, dev := range devices {
			if slot, ok := rootBusSlot(dev); ok {
				used[slot] = true
			}
		}
		csiSlots := map[string]bool{}
		for top := range csiTops {
			if slot, ok := rootBusSlot(top); ok {
				csiSlots[slot] = true
			}
		}
		n = pciRootSlots - len(used) + len(csiSlots)
	}
	switch {
	case n < 1:
		n = 1 // 0 would mean "unlimited" to the CSI spec
	case n > maxCSIVolumeLimit:
		n = maxCSIVolumeLimit
	}
	return n, true
}

func (p csiLimitProbe) owned(serial string) bool {
	for _, id := range p.ownedSerials {
		if strings.HasPrefix(id, serial) || strings.HasPrefix(serial, id) {
			return true
		}
	}
	return false
}

func (p csiLimitProbe) disks() []blockDisk {
	entries, err := os.ReadDir(filepath.Join(p.sysRoot, "block"))
	if err != nil {
		return nil
	}
	var out []blockDisk
	for _, e := range entries {
		name := e.Name()
		resolved, err := filepath.EvalSymlinks(filepath.Join(p.sysRoot, "block", name))
		if err != nil {
			continue
		}
		d := blockDisk{name: name, top: topPCIFunction(resolved)}
		switch {
		case strings.HasPrefix(name, "vd"):
			d.kind = diskVirtioBlk
		case strings.HasPrefix(name, "sd") && strings.Contains(resolved, "/virtio"):
			d.kind = diskVirtioSCSI
		}
		if raw, err := os.ReadFile(filepath.Join(p.sysRoot, "block", name, "serial")); err == nil {
			d.serial = strings.TrimSpace(string(raw))
		}
		if holders, err := os.ReadDir(filepath.Join(p.sysRoot, "block", name, "holders")); err == nil && len(holders) > 0 {
			d.held = true
		}
		out = append(out, d)
	}
	return out
}

func (p csiLimitProbe) rootDisk() string {
	byTarget := map[string]string{}
	for _, m := range p.mounts {
		byTarget[m.Target] = m.Source
	}
	for _, target := range []string{"/sysroot", "/"} {
		if disks := p.disksOf(byTarget[target]); len(disks) > 0 {
			return disks[0]
		}
	}
	return ""
}

func (p csiLimitProbe) nonCSIDisks() map[string]bool {
	out := map[string]bool{}
	for _, m := range p.mounts {
		if m.Target == kubeletDir || strings.HasPrefix(m.Target, kubeletDir+"/") {
			continue
		}
		for _, disk := range p.disksOf(m.Source) {
			out[disk] = true
		}
	}
	for _, swap := range p.swaps {
		for _, disk := range p.disksOf(swap) {
			out[disk] = true
		}
	}
	return out
}

// disksOf maps a mount or swap source (/dev/vda4, /dev/dm-0) to the whole
// disks underneath it.
func (p csiLimitProbe) disksOf(source string) []string {
	if !strings.HasPrefix(source, "/dev/") {
		return nil
	}
	if strings.HasPrefix(source, "/dev/mapper/") {
		if real, err := filepath.EvalSymlinks(source); err == nil {
			source = real
		}
	}
	return p.wholeDisks(filepath.Base(source), 0)
}

func (p csiLimitProbe) wholeDisks(name string, depth int) []string {
	if depth > 4 {
		return nil
	}
	node := filepath.Join(p.sysRoot, "class", "block", name)
	if slaves, err := os.ReadDir(filepath.Join(node, "slaves")); err == nil && len(slaves) > 0 {
		var out []string
		for _, slave := range slaves {
			out = append(out, p.wholeDisks(slave.Name(), depth+1)...)
		}
		return out
	}
	if _, err := os.Stat(filepath.Join(node, "partition")); err == nil {
		resolved, err := filepath.EvalSymlinks(node)
		if err != nil {
			return nil
		}
		return []string{filepath.Base(filepath.Dir(resolved))}
	}
	if _, err := os.Stat(node); err == nil {
		return []string{name}
	}
	return nil
}

func (p csiLimitProbe) pciDevices() []string {
	entries, err := os.ReadDir(filepath.Join(p.sysRoot, "bus", "pci", "devices"))
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

// rootPorts maps each QEMU PCIe root port (1b36:000c) to its secondary bus.
func (p csiLimitProbe) rootPorts(devices []string) map[string]string {
	out := map[string]string{}
	for _, dev := range devices {
		dir := filepath.Join(p.sysRoot, "bus", "pci", "devices", dev)
		if readTrim(filepath.Join(dir, "vendor")) != "0x1b36" || readTrim(filepath.Join(dir, "device")) != "0x000c" {
			continue
		}
		bus, err := strconv.Atoi(readTrim(filepath.Join(dir, "secondary_bus_number")))
		if err != nil {
			continue
		}
		out[dev] = fmt.Sprintf("%02x", bus)
	}
	return out
}

func busPopulated(devices []string, bus string) bool {
	prefix := "0000:" + bus + ":"
	for _, dev := range devices {
		if strings.HasPrefix(dev, prefix) {
			return true
		}
	}
	return false
}

// rootBusSlot returns the slot of a bus-00 function ("0000:00:07.0" -> "07").
func rootBusSlot(dev string) (string, bool) {
	if !strings.HasPrefix(dev, "0000:00:") || len(dev) < len("0000:00:00.0") {
		return "", false
	}
	return dev[8:10], true
}

func topPCIFunction(resolved string) string {
	parts := strings.Split(resolved, "/")
	for i, part := range parts {
		if strings.HasPrefix(part, "pci0000:") && i+1 < len(parts) {
			return parts[i+1]
		}
	}
	return ""
}

func readTrim(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func readMounts(path string) []mountPoint {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []mountPoint
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) >= 2 {
			out = append(out, mountPoint{Source: fields[0], Target: fields[1]})
		}
	}
	if sc.Err() != nil {
		return nil
	}
	return out
}

// csiNodeConfig renders the node-local override; empty removes it so the
// chart-wide fallback applies (also for charts that cannot read it).
func readSwaps(path string) []string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var out []string
	for i, line := range strings.Split(string(raw), "\n") {
		if fields := strings.Fields(line); i > 0 && len(fields) > 0 {
			out = append(out, fields[0])
		}
	}
	return out
}

func csiNodeConfig(cfg config.Config, limit int, ok bool) string {
	if !ok || !clustercindercsi.NodeLocalLimits(cfg.Shared.KubeVersion) {
		return ""
	}
	return fmt.Sprintf("[BlockStorage]\nnode-volume-attach-limit=%d\n", limit)
}

// ensureCSINodePluginLimit restarts the local node plugin while its CSINode
// does not publish limit: kubelet reads the limit only at plugin registration.
// The kubelet identity may read its own CSINode and delete pods on its node.
func ensureCSINodePluginLimit(cfg config.Config, executor *host.Executor, limit int) (*host.Change, error) {
	const kubectl = "/srv/magnum/bin/kubectl"
	const kubeconfig = "/etc/kubernetes/admin.conf"
	node := cfg.Shared.InstanceName
	if node == "" {
		return nil, nil
	}
	for _, path := range []string{kubectl, kubeconfig} {
		if _, err := os.Stat(path); err != nil {
			return nil, nil
		}
	}
	base := []string{"--kubeconfig=" + kubeconfig, "--request-timeout=30s"}
	out, err := executor.RunCapture(kubectl, append(base, "get", "csinode", node, "-o", "json", "--ignore-not-found")...)
	if err != nil {
		return nil, err
	}
	stale, err := clustercindercsi.NodePluginStale([]byte(out), limit)
	if err != nil || !stale {
		return nil, err
	}
	if err := executor.Run(kubectl, append(base, "-n", "kube-system", "delete", "pod", "-l", clustercindercsi.NodePluginSelector,
		"--field-selector", "spec.nodeName="+node, "--wait=false", "--ignore-not-found")...); err != nil {
		return nil, err
	}
	return &host.Change{Action: host.ActionRestart, Path: "pod/cinder-csi-nodeplugin",
		Summary: fmt.Sprintf("restart cinder-csi node plugin to publish volume attach limit %d", limit)}, nil
}
