//go:build linux

package backup

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// fsFamily maps statfs f_type magic numbers (linux/magic.h) to the names
// Evidence uses. Anything absent reads as unrecognised, hence non-local.
var fsFamily = map[uint64]string{
	0xEF53:     "ext4", // ext2, ext3 and ext4 share it
	0x58465342: "xfs",
	0x9123683E: "btrfs",
	0xF2F52010: "f2fs",
	0x2FC12FC1: "zfs",
	0x6969:     "nfs",
	0xFF534D42: "cifs",
	0xFE534D42: "smb2",
	0x65735546: "fuse",
	0x01021997: "9p",
}

// gatherEvidence reads what the OS says about dir. A step that fails leaves
// its field unknown rather than failing, because unknown is already the
// answer that gets the backups encrypted.
func gatherEvidence(dir string) Evidence {
	var e Evidence
	st, err := os.Stat(dir)
	if err != nil {
		return e
	}
	if dev, err := devOf(st); err == nil {
		e.Dev = dev
	}
	var sfs syscall.Statfs_t
	if err := syscall.Statfs(dir, &sfs); err == nil {
		e.FS = fsFamily[uint64(sfs.Type)&0xFFFFFFFF] //nolint:gosec // f_type is a 32-bit magic held in a signed field
	}
	e.Media = mediaOf("/sys", e.Dev)
	return e
}

// mediaOf resolves /sys/dev/block/<maj>:<min> and reads whether the device
// is removable. A partition has no `removable` file of its own, so the walk
// goes up to the disk that does. A device with no sysfs entry (tmpfs, btrfs
// and overlay report an anonymous st_dev) stays unknown.
// UNVERIFIED on real hardware: layout taken from the kernel's documented
// sysfs ABI, to be checked against a host with a USB disk attached.
func mediaOf(sysRoot string, dev uint64) Media {
	if dev == 0 {
		return MediaUnknown
	}
	root, err := filepath.EvalSymlinks(sysRoot)
	if err != nil {
		return MediaUnknown
	}
	link := filepath.Join(root, "dev", "block", strconv.FormatUint(uint64(unix.Major(dev)), 10)+":"+strconv.FormatUint(uint64(unix.Minor(dev)), 10))
	p, err := filepath.EvalSymlinks(link)
	if err != nil {
		return MediaUnknown
	}
	// The path below the sysfs root only: the root itself may sit anywhere.
	rel, err := filepath.Rel(root, p)
	if err != nil || strings.HasPrefix(rel, "..") {
		return MediaUnknown
	}
	if strings.Contains("/"+rel, "/usb") {
		return MediaRemovable
	}
	fixed := false
	for ; p != root; p = filepath.Dir(p) {
		b, err := os.ReadFile(filepath.Join(p, "removable"))
		if err != nil {
			continue
		}
		// The disk says "0"/"1"; a PCI port, where the kernel has the
		// attribute, says "fixed"/"removable"/"unknown", and a Thunderbolt
		// enclosure shows as removable only there.
		switch strings.TrimSpace(string(b)) {
		case "1", "removable":
			return MediaRemovable
		case "0", "fixed":
			fixed = true
		case "unknown":
		default:
			return MediaUnknown
		}
	}
	// A disk is only fixed on a bus known to be inside the box. Virtual
	// devices (loop, nbd) and iSCSI report "0" too, and are not.
	if fixed && internalBus(rel) {
		return MediaFixed
	}
	return MediaUnknown
}

// internalBus reports whether a path below the sysfs root runs through PCI to
// SATA, SCSI/SAS, NVMe or virtio. mmc is left out because an SD card is
// carried away. UNVERIFIED: shapes from the sysfs ABI, not a real host.
var internalBus = func() func(string) bool {
	seg := regexp.MustCompile(`^(ata\d+|host\d+|nvme|virtio\d+)$`)
	return func(rel string) bool {
		parts := strings.Split(rel, "/")
		if len(parts) < 2 || parts[0] != "devices" || !strings.HasPrefix(parts[1], "pci") {
			return false
		}
		for _, p := range parts[2:] {
			if seg.MatchString(p) {
				return true
			}
		}
		return false
	}
}()
