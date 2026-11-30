//go:build linux

package backup

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestFsFamily_Magics(t *testing.T) {
	// Values from linux/magic.h; names are what Evidence expects.
	for magic, want := range map[uint64]string{
		0xEF53: "ext4", 0x58465342: "xfs", 0x6969: "nfs", 0xFF534D42: "cifs", 0xFE534D42: "smb2", 0x65735546: "fuse",
	} {
		if got := fsFamily[magic]; got != want {
			t.Errorf("fsFamily[%#x] = %q, want %q", magic, got, want)
		}
	}
	if fsFamily[0x01021997] != "9p" || fsFamily[0x1234] != "" {
		t.Error("9p must be recognised and an unlisted magic must not be")
	}
}

// fakeSysfs lays out the shape the kernel documents, NOT copied from a real
// host: UNVERIFIED until the nc-x86 spike supplies real values.
func fakeSysfs(t *testing.T, dev uint64, devPath, removable string) string {
	t.Helper()
	root := t.TempDir()
	disk := filepath.Join(root, "devices", devPath)
	part := filepath.Join(disk, "sdb1")
	if err := os.MkdirAll(part, 0o755); err != nil {
		t.Fatal(err)
	}
	if removable != "" {
		if err := os.WriteFile(filepath.Join(disk, "removable"), []byte(removable+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(root, "dev", "block"), 0o755); err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(root, "dev", "block", fmt.Sprintf("%d:%d", unix.Major(dev), unix.Minor(dev)))
	if err := os.Symlink(part, name); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestMediaOf(t *testing.T) {
	dev := unix.Mkdev(8, 17)
	for name, c := range map[string]struct {
		path, removable string
		want            Media
	}{
		"fixed disk, partition inherits":   {"pci0000:00/ata1/block/sdb", "0", MediaFixed},
		"flagged removable":                {"pci0000:00/ata1/block/sdb", "1", MediaRemovable},
		"usb in the path, flag says fixed": {"pci0000:00/usb1/1-1/block/sdb", "0", MediaRemovable},
		"no removable file":                {"pci0000:00/ata1/block/sdb", "", MediaUnknown},
		"garbage in removable":             {"pci0000:00/ata1/block/sdb", "maybe", MediaUnknown},
	} {
		if got := mediaOf(fakeSysfs(t, dev, c.path, c.removable), dev); got != c.want {
			t.Errorf("%s: mediaOf = %v, want %v", name, got, c.want)
		}
	}
	if mediaOf(t.TempDir(), dev) != MediaUnknown || mediaOf(t.TempDir(), 0) != MediaUnknown {
		t.Error("a device with no sysfs entry must stay unknown")
	}
}
