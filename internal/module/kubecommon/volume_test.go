package kubecommon

import "testing"

func TestIsVolumeDevice(t *testing.T) {
	const volume = "0a1b2c3d-4e5f-6071-8293-a4b5c6d7e8f9"
	cases := []struct {
		name   string
		volume string
		want   bool
	}{
		{"virtio-0a1b2c3d-4e5f-6071-8", volume, true},
		{"scsi-0QEMU_QEMU_HARDDISK_0a1b2c3d-4e5f-6071-8293-a4b5c6d7e8f9", volume, true},
		{"scsi-SQEMU_QEMU_HARDDISK_0a1b2c3d-4e5f-6071-8293-a4b5c6d7e8f9", volume, true},
		{"scsi-0QEMU_QEMU_HARDDISK_0a1b2c3d-4e5f-6071-8293-a4b5c6d7e8f9-part1", volume, true},
		{"virtio-ffffffff-4e5f-6071-8", volume, false},
		{"scsi-0QEMU_QEMU_HARDDISK_ffffffff-4e5f-6071-8293-a4b5c6d7e8f9", volume, false},
		{"virtio-short", "short", true},
		{"virtio-0a1b2c3d-4e5f-6071-8", "", false},
	}
	for _, tc := range cases {
		if got := IsVolumeDevice(tc.name, tc.volume); got != tc.want {
			t.Errorf("IsVolumeDevice(%q, %q) = %v, want %v", tc.name, tc.volume, got, tc.want)
		}
	}
}
