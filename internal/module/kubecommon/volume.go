package kubecommon

import "strings"

// virtioSerialLen is how much of a volume ID virtio-blk exposes as the disk
// serial.
const virtioSerialLen = 20

// IsVolumeDevice reports whether a /dev/disk/by-id entry belongs to the Cinder
// volume with the given ID. virtio-blk names the disk after the first 20
// characters of the ID (virtio-<id[:20]>), virtio-scsi after the whole ID
// (scsi-0QEMU_QEMU_HARDDISK_<id>). Entries are listed sorted, so the disk
// comes before its own -partN entries.
func IsVolumeDevice(name, volumeID string) bool {
	if volumeID == "" {
		return false
	}
	serial := volumeID
	if len(serial) > virtioSerialLen {
		serial = serial[:virtioSerialLen]
	}
	return strings.HasSuffix(name, serial) || strings.Contains(name, volumeID)
}
