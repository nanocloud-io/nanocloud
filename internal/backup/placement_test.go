package backup

import "testing"

func fixed(dev uint64) Evidence { return Evidence{Dev: dev, FS: "ext4", Media: MediaFixed} }

func TestPlacement_Levels(t *testing.T) {
	usb := Evidence{Dev: 7, FS: "ext4", Media: MediaRemovable}
	cases := []struct {
		name    string
		dest    Evidence
		sources []uint64
		want    Placement
	}{
		{"same device", fixed(5), []uint64{9, 5}, Placement{Level: 1}},
		{"different local disk", fixed(6), []uint64{5}, Placement{Level: 2}},
		{"nfs", Evidence{Dev: 40, FS: "nfs"}, []uint64{5}, Placement{Level: 3, NonLocal: true}},
		{"cifs", Evidence{Dev: 40, FS: "cifs"}, []uint64{5}, Placement{Level: 3, NonLocal: true}},
		{"smb2", Evidence{Dev: 40, FS: "smb2"}, []uint64{5}, Placement{Level: 3, NonLocal: true}},
		{"fuse", Evidence{Dev: 40, FS: "fuse"}, []uint64{5}, Placement{Level: 3, NonLocal: true}},
		{"9p", Evidence{Dev: 40, FS: "9p"}, []uint64{5}, Placement{Level: 3, NonLocal: true}},
		// A disk that is carried away is non-local, but plugged into this
		// host a PSU surge takes it too.
		{"usb disk", usb, []uint64{5}, Placement{Level: 2, NonLocal: true}},
		{"usb disk holding the pool", Evidence{Dev: 5, FS: "ext4", Media: MediaRemovable}, []uint64{5}, Placement{Level: 1, NonLocal: true}},
		// Without proof of separation the claim is the one that cannot be false.
		{"unknown evidence", Evidence{Dev: 6}, []uint64{5}, Placement{Level: 2, NonLocal: true}},
		{"nothing to compare", fixed(6), nil, Placement{Level: 1}},
	}
	for _, c := range cases {
		if got := Place(c.dest, c.sources); got != c.want {
			t.Errorf("%s: Place = %+v, want %+v", c.name, got, c.want)
		}
	}
}

// Level 4 is reserved for a destination that leaves the building, which no
// Phase A destination can be.
func TestPlacement_NeverAboveLevel3(t *testing.T) {
	for _, fs := range []string{"", "ext4", "nfs", "cifs", "smb2", "fuse", "9p", "weirdfs"} {
		for _, m := range []Media{MediaUnknown, MediaFixed, MediaRemovable} {
			for _, dev := range []uint64{0, 5, 6} {
				p := Place(Evidence{Dev: dev, FS: fs, Media: m}, []uint64{5})
				if p.Level < 1 || p.Level > 3 {
					t.Errorf("Place(%q, %v, dev %d).Level = %d", fs, m, dev, p.Level)
				}
			}
		}
	}
	for l := 1; l <= 3; l++ {
		if _, ok := LevelWord(l); !ok {
			t.Errorf("LevelWord(%d) has no word", l)
		}
	}
	for _, l := range []int{-1, 0, 4, 5} {
		if w, ok := LevelWord(l); ok {
			t.Errorf("LevelWord(%d) = %q, want none: level 4 never renders in Phase A", l, w)
		}
	}
}

// What cannot be classified is encrypted: calling it local would put
// plaintext on a disk that can leave the box.
func TestPlacement_UnknownIsEncrypted(t *testing.T) {
	for name, e := range map[string]Evidence{
		"zero value":              {},
		"unrecognised fs":         {Dev: 1, FS: "weirdfs", Media: MediaFixed},
		"local fs, media unknown": {Dev: 1, FS: "ext4"},
		"no fs, fixed media":      {Dev: 1, Media: MediaFixed},
	} {
		if !e.NonLocal() || !Place(e, []uint64{2}).NonLocal {
			t.Errorf("%s classified as local", name)
		}
	}
	if fixed(1).NonLocal() {
		t.Error("a fixed ext4 disk was classified as non-local")
	}
}

// A destination whose device number is unknown cannot be shown to be elsewhere.
func TestPlacement_UnknownDeviceIsLevel1(t *testing.T) {
	got := Place(Evidence{FS: "ext4", Media: MediaFixed}, []uint64{5})
	if got.Level != 1 {
		t.Errorf("Place with Dev 0 = %+v, want level 1", got)
	}
}
