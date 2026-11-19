package kubeosconfig

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ventus-ag/magnum-bootstrap/internal/config"
)

var cfg135 = config.Config{Shared: config.SharedConfig{KubeVersion: "v1.35.2"}}

const dockerVolumeID = "917bf34f-77f7-4ea0-8dfd-0123456789ab"

type sysfs struct {
	t    *testing.T
	root string
}

func newSysfs(t *testing.T) sysfs {
	t.Helper()
	return sysfs{t: t, root: t.TempDir()}
}

func (s sysfs) write(rel, content string) {
	s.t.Helper()
	path := filepath.Join(s.root, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		s.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		s.t.Fatal(err)
	}
}

func (s sysfs) link(rel, target string) {
	s.t.Helper()
	path := filepath.Join(s.root, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		s.t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(s.root, target), path); err != nil {
		s.t.Fatal(err)
	}
}

func (s sysfs) pci(dev, vendor, device string) {
	s.write(filepath.Join("bus/pci/devices", dev, "vendor"), vendor+"\n")
	s.write(filepath.Join("bus/pci/devices", dev, "device"), device+"\n")
}

func (s sysfs) rootPort(dev string, bus int) {
	s.pci(dev, "0x1b36", "0x000c")
	s.write(filepath.Join("bus/pci/devices", dev, "secondary_bus_number"), fmt.Sprintf("%d\n", bus))
}

// disk creates /sys/block/<name> under the given device path plus its
// /sys/class/block entries; parts adds partitions.
func (s sysfs) disk(name, devPath, serial string, parts ...string) {
	node := filepath.Join("devices", devPath, "block", name)
	if serial != "" {
		s.write(filepath.Join(node, "serial"), serial+"\n")
	} else {
		s.write(filepath.Join(node, "size"), "1\n")
	}
	s.link(filepath.Join("block", name), node)
	s.link(filepath.Join("class/block", name), node)
	for _, p := range parts {
		s.write(filepath.Join(node, p, "partition"), "1\n")
		s.link(filepath.Join("class/block", p), filepath.Join(node, p))
	}
}

// i440fx lays out the base devices seen on a ventus FCoS worker: slots 00-06
// plus the virtio-blk root disk at 04.
func (s sysfs) i440fx() {
	for _, dev := range []string{"0000:00:00.0", "0000:00:01.0", "0000:00:01.1", "0000:00:01.2", "0000:00:01.3", "0000:00:02.0", "0000:00:03.0", "0000:00:05.0", "0000:00:06.0"} {
		s.pci(dev, "0x8086", "0x0000")
	}
	s.pci("0000:00:04.0", "0x1af4", "0x1001")
	s.disk("vda", "pci0000:00/0000:00:04.0/virtio1", "", "vda3", "vda4")
}

func (s sysfs) virtioBlk(slot int, name, serial string) {
	dev := fmt.Sprintf("0000:00:%02x.0", slot)
	s.pci(dev, "0x1af4", "0x1001")
	s.disk(name, fmt.Sprintf("pci0000:00/%s/virtio%d", dev, slot), serial)
}

func baseMounts() []mountPoint {
	return []mountPoint{
		{Source: "composefs", Target: "/"},
		{Source: "/dev/vda4", Target: "/sysroot"},
		{Source: "/dev/vda3", Target: "/boot"},
		{Source: "/dev/vdb", Target: "/var/lib/containerd"},
	}
}

func probe(s sysfs, mounts []mountPoint) csiLimitProbe {
	return csiLimitProbe{sysRoot: s.root, mounts: mounts, ownedSerials: []string{dockerVolumeID}}
}

func diskName(i int) string { return "vd" + string(rune('c'+i)) }

func TestCSILimit(t *testing.T) {
	cases := []struct {
		name   string
		build  func(sysfs) []mountPoint
		swaps  []string
		want   int
		wantOK bool
	}{
		{
			name: "i440fx with containerd volume",
			build: func(s sysfs) []mountPoint {
				s.i440fx()
				s.virtioBlk(7, "vdb", dockerVolumeID[:20])
				return baseMounts()
			},
			want: 24, wantOK: true,
		},
		{
			name: "i440fx without containerd volume",
			build: func(s sysfs) []mountPoint {
				s.i440fx()
				return baseMounts()[:3]
			},
			want: 25, wantOK: true,
		},
		{
			name: "i440fx full with 24 csi volumes stays stable",
			build: func(s sysfs) []mountPoint {
				s.i440fx()
				s.virtioBlk(7, "vdb", dockerVolumeID[:20])
				mounts := baseMounts()
				for i := range 24 {
					name := diskName(i)
					s.virtioBlk(8+i, name, fmt.Sprintf("csi-%02d-aaaa-bbbb-ccc", i))
					if i%2 == 0 {
						mounts = append(mounts, mountPoint{Source: "/dev/" + name, Target: kubeletDir + "/plugins/kubernetes.io/csi/x/globalmount"})
					}
				}
				return mounts
			},
			want: 24, wantOK: true,
		},
		{
			name: "first boot containerd volume not mounted yet",
			build: func(s sysfs) []mountPoint {
				s.i440fx()
				s.virtioBlk(7, "vdb", dockerVolumeID[:20])
				return baseMounts()[:3]
			},
			want: 24, wantOK: true,
		},
		{
			name: "unmounted disk without serial is not csi",
			build: func(s sysfs) []mountPoint {
				s.i440fx()
				s.virtioBlk(7, "vdb", "")
				return baseMounts()[:3]
			},
			want: 24, wantOK: true,
		},
		{
			name: "swap and lvm-held disks are not csi",
			build: func(s sysfs) []mountPoint {
				s.i440fx()
				s.virtioBlk(7, "vdb", dockerVolumeID[:20])
				s.virtioBlk(8, "vdc", "swap-0000-aaaa-bbbb-c")
				s.virtioBlk(9, "vdd", "lvm-0000-aaaa-bbbb-cc")
				s.write("devices/pci0000:00/0000:00:09.0/virtio9/block/vdd/holders/dm-1/dev", "253:1\n")
				return baseMounts()
			},
			swaps: []string{"/dev/vdc"},
			want:  22, wantOK: true,
		},
		{
			name: "dm root spanning two disks marks both non-csi",
			build: func(s sysfs) []mountPoint {
				s.i440fx()
				s.virtioBlk(7, "vdb", "root2-000-aaaa-bbbb-c")
				s.write("class/block/dm-0/dev", "253:0\n")
				s.link("class/block/dm-0/slaves/vda4", "class/block/vda4")
				s.link("class/block/dm-0/slaves/vdb", "class/block/vdb")
				return []mountPoint{{Source: "/dev/dm-0", Target: "/sysroot"}}
			},
			want: 24, wantOK: true,
		},
		{
			name: "root on virtio-scsi",
			build: func(s sysfs) []mountPoint {
				s.pci("0000:00:04.0", "0x1af4", "0x1004")
				s.disk("sda", "pci0000:00/0000:00:04.0/virtio1/host2/target2:0:0/2:0:0:0", "", "sda4")
				return []mountPoint{{Source: "/dev/sda4", Target: "/sysroot"}}
			},
			want: virtioSCSIVolumeLimit, wantOK: true,
		},
		{
			name: "q35 virtio-blk root counts free root ports",
			build: func(s sysfs) []mountPoint {
				for i := range 7 {
					s.rootPort(fmt.Sprintf("0000:00:02.%d", i), i+1)
				}
				for bus := 1; bus <= 5; bus++ {
					s.pci(fmt.Sprintf("0000:%02x:00.0", bus), "0x1af4", "0x1041")
				}
				s.disk("vda", "pci0000:00/0000:00:02.3/0000:04:00.0/virtio2", "", "vda4")
				s.pci("0000:06:00.0", "0x1af4", "0x1042")
				s.disk("vdb", "pci0000:00/0000:00:02.5/0000:06:00.0/virtio5", "csi-0000-aaaa-bbbb-ccc")
				return []mountPoint{{Source: "/dev/vda4", Target: "/sysroot"}}
			},
			want: 2, wantOK: true,
		},
		{
			name: "unknown root falls back",
			build: func(s sysfs) []mountPoint {
				s.i440fx()
				return []mountPoint{{Source: "overlay", Target: "/"}}
			},
			wantOK: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newSysfs(t)
			p := probe(s, tc.build(s))
			p.swaps = tc.swaps
			got, ok := p.limit()
			if ok != tc.wantOK || (ok && got != tc.want) {
				t.Fatalf("limit() = %d, %v; want %d, %v", got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestCSINodeConfig(t *testing.T) {
	if got := csiNodeConfig(cfg135, 24, true); got != "[BlockStorage]\nnode-volume-attach-limit=24\n" {
		t.Fatalf("unexpected config %q", got)
	}
	if got := csiNodeConfig(cfg135, 0, false); got != "" {
		t.Fatalf("unknown topology must not write a config, got %q", got)
	}
	old := config.Config{Shared: config.SharedConfig{KubeVersion: "v1.31.6"}}
	if got := csiNodeConfig(old, 24, true); got != "" {
		t.Fatalf("charts < 2.33 cannot read the node file, got %q", got)
	}
}

func TestReadSwaps(t *testing.T) {
	path := filepath.Join(t.TempDir(), "swaps")
	content := "Filename\tType\tSize\tUsed\tPriority\n/dev/vdc partition 1 0 -2\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := readSwaps(path); len(got) != 1 || got[0] != "/dev/vdc" {
		t.Fatalf("readSwaps = %v", got)
	}
}

func TestReadMounts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mounts")
	content := strings.Join([]string{
		"/dev/vda4 /sysroot xfs rw 0 0",
		"/dev/vdb /var/lib/containerd xfs rw 0 0",
	}, "\n")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	got := readMounts(path)
	if len(got) != 2 || got[1] != (mountPoint{Source: "/dev/vdb", Target: "/var/lib/containerd"}) {
		t.Fatalf("readMounts = %+v", got)
	}
}

func BenchmarkCSILimit(b *testing.B) {
	s := sysfs{t: &testing.T{}, root: b.TempDir()}
	s.i440fx()
	s.virtioBlk(7, "vdb", dockerVolumeID[:20])
	mounts := baseMounts()
	for i := range 24 {
		s.virtioBlk(8+i, diskName(i), fmt.Sprintf("csi-%02d-aaaa-bbbb-ccc", i))
	}
	p := probe(s, mounts)
	for b.Loop() {
		if n, ok := p.limit(); !ok || n != 24 {
			b.Fatalf("limit = %d, %v", n, ok)
		}
	}
}
