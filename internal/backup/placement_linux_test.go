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

		// Fixed is a positive claim: internal-bus paths only. These layouts are
		// UNVERIFIED, written from the documented sysfs ABI and not yet checked
		// against a real host.
		"nvme":                      {"pci0000:00/0000:00:1d.0/0000:3b:00.0/nvme/nvme0/nvme0n1", "0", MediaFixed},
		"virtio disk":               {"pci0000:00/0000:00:04.0/virtio2/block/vda", "0", MediaFixed},
		"sata through scsi host":    {"pci0000:00/0000:00:1f.2/ata1/host0/target0:0:0/0:0:0:0/block/sda", "0", MediaFixed},
		"loop device":               {"virtual/block/loop0", "0", MediaUnknown},
		"nbd device":                {"virtual/block/nbd0", "0", MediaUnknown},
		"iscsi lun":                 {"platform/host3/session1/target3:0:0/3:0:0:0/block/sdb", "0", MediaUnknown},
		"pci device of unknown bus": {"pci0000:00/0000:00:1c.0/0000:05:00.0/block/sdb", "0", MediaUnknown},
		"sd card in an mmc host":    {"pci0000:00/0000:00:1a.0/mmc_host/mmc0/mmc0:0001/block/mmcblk0", "0", MediaUnknown},
	} {
		if got := mediaOf(fakeSysfs(t, dev, c.path, c.removable), dev); got != c.want {
			t.Errorf("%s: mediaOf = %v, want %v", name, got, c.want)
		}
	}
	if mediaOf(t.TempDir(), dev) != MediaUnknown || mediaOf(t.TempDir(), 0) != MediaUnknown {
		t.Error("a device with no sysfs entry must stay unknown")
	}
}

// An external enclosure on an internal-looking bus (Thunderbolt NVMe) is only
// told apart by the PCI port saying so. UNVERIFIED layout, as above.
func TestMediaOf_PCIPortSaysRemovable(t *testing.T) {
	dev := unix.Mkdev(259, 1)
	for value, want := range map[string]Media{
		"removable": MediaRemovable,
		"fixed":     MediaFixed,
		"unknown":   MediaFixed, // the usual answer, and no evidence against
	} {
		root := fakeSysfs(t, dev, "pci0000:00/0000:00:1c.0/0000:05:00.0/nvme/nvme1/nvme1n1", "0")
		port := filepath.Join(root, "devices", "pci0000:00/0000:00:1c.0/0000:05:00.0")
		if err := os.WriteFile(filepath.Join(port, "removable"), []byte(value+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := mediaOf(root, dev); got != want {
			t.Errorf("port says %q: mediaOf = %v, want %v", value, got, want)
		}
	}
}
