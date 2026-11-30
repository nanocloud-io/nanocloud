//go:build linux

package backup

import (
	"os"
	"path/filepath"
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
	for ; p != root; p = filepath.Dir(p) {
		b, err := os.ReadFile(filepath.Join(p, "removable"))
		if err != nil {
			continue
		}
		switch strings.TrimSpace(string(b)) {
		case "0":
			return MediaFixed
		case "1":
			return MediaRemovable
		}
		return MediaUnknown
	}
	return MediaUnknown
}
