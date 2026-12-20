package backup

// Media says whether the block device under a folder can be carried away.
// The zero value is MediaUnknown, so evidence nobody filled in is the safe kind.
type Media int

const (
	// MediaUnknown is the zero value: nothing showed what the device is.
	MediaUnknown Media = iota
	// MediaFixed is a block device the OS reports as not removable.
	MediaFixed
	// MediaRemovable is a USB or flagged-removable device.
	MediaRemovable
)

// Evidence is what was learned about a destination from the OS. It is
// gathered separately from the decision so the decision can be tested with
// no host; every field left at its zero value reads as "could not tell".
type Evidence struct {
	// Dev is st_dev of the destination.
	Dev uint64
	// FS names the filesystem family ("ext4", "nfs", ...), or "" when it
	// was not one this code recognises.
	FS    string
	Media Media
}

var (
	networkFS = map[string]bool{"nfs": true, "cifs": true, "smb2": true, "fuse": true, "9p": true}
	localFS   = map[string]bool{"ext4": true, "xfs": true, "btrfs": true, "zfs": true, "f2fs": true, "apfs": true}
)

// NonLocal reports whether backups here must be encrypted: a network
// filesystem, a device that can be unplugged, or anything that cannot be
// classified, since plaintext on the wrong guess leaves the box.
func (e Evidence) NonLocal() bool {
	return networkFS[e.FS] || !localFS[e.FS] || e.Media != MediaFixed
}

// Place computes what a destination survives. sources are the st_dev of the
// subject's disk pools and the state directory. Level 4 (off-site) is never
// returned: no Phase A destination can prove it, and understating is allowed
// where overstating is not.
func Place(dest Evidence, sources []uint64) Placement {
	p := Placement{Level: 2, NonLocal: dest.NonLocal()}
	if networkFS[dest.FS] {
		p.Level = 3
	}
	// No sources, or a destination whose device is unknown, means nothing shows
	// the destination is elsewhere.
	if len(sources) == 0 || dest.Dev == 0 {
		p.Level = 1
	}
	for _, s := range sources {
		if s == dest.Dev {
			p.Level = 1
		}
	}
	return p
}

// LevelWord is the short name shown for a protection level. Level 4 has none
// in Phase A, so it can never reach the screen.
func LevelWord(level int) (string, bool) {
	w, ok := map[int]string{1: "Same disk only", 2: "Second disk", 3: "Another device"}[level]
	return w, ok
}
