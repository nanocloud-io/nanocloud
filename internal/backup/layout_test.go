package backup

import (
	"sort"
	"strings"
	"testing"
	"time"
)

const (
	testBox = "b-4c1e9a"
	testID  = "20261202T020012Z-7f3a"
)

func TestLayout_KeyForValidParts(t *testing.T) {
	got, err := Key(testBox, "vm", "web-1", testID, "vda.qcow2.age")
	want := "nanocloud/b-4c1e9a/vm/web-1/20261202T020012Z-7f3a/vda.qcow2.age"
	if err != nil || got != want {
		t.Fatalf("Key = %q, %v; want %q", got, err, want)
	}
	if _, err := Key(testBox, "service", "db", testID, "manifest.json"); err != nil {
		t.Fatalf("manifest.json refused: %v", err)
	}
	if _, err := Key(testBox, "service", "db", testID, SigFile); err != nil {
		t.Fatalf("%s refused: %v", SigFile, err)
	}
}

func TestLayout_RejectsUnsafeNamesAndIDs(t *testing.T) {
	long := strings.Repeat("a", 64)
	cases := []struct{ box, kind, name, id string }{
		{testBox, "vm", "../etc", testID},
		{testBox, "vm", "..", testID},
		{testBox, "vm", "a/../../x", testID},
		// An HTTP layer or object store may decode %2F into a slash after us.
		{testBox, "vm", "a%2F..%2Fx", testID},
		{testBox, "vm", long, testID},
		{testBox, "service", strings.Repeat("a", 41), testID},
		{testBox, "service", "Db", testID}, // a VM name, not a service name
		{testBox, "vm", "", testID},
		{testBox, "vm", "web", "../" + testID},
		{testBox, "vm", "web", testID + "/.."},
		{testBox, "vm", "web", "20261202T020012Z-7f3a%2F"},
		{testBox, "vm", "web", "20261202T020012Z-7F3A"},
		{testBox, "vm", "web", testID + long},
		{"../b-4c1e9a", "vm", "web", testID},
		{testBox, "../vm", "web", testID},
		{testBox, "template", "web", testID},
	}
	for _, c := range cases {
		if k, err := Key(c.box, c.kind, c.name, c.id, "vda.qcow2"); err == nil {
			t.Errorf("Key(%q, %q, %q, %q) = %q, want an error", c.box, c.kind, c.name, c.id, k)
		}
	}
	if err := CheckName("vm", long[:63]); err != nil {
		t.Errorf("63-character VM name refused: %v", err)
	}
}

func TestLayout_RejectsManifestFileNames(t *testing.T) {
	bad := map[string][]string{
		"vm": {"../../etc/passwd", "vda.qcow2/../x", "vda.qcow2%2F..%2Fx", "/vda.qcow2",
			"vda.qcow2/", "vdaa.qcow2", "vd1.qcow2", "dump.pgdump", "manifest.json", ""},
		"service": {"../../etc/passwd", "dump.pgdump/../x", "vda.qcow2", "dump.pgdump.age.age"},
	}
	for kind, names := range bad {
		for _, name := range names {
			if err := CheckFile(kind, name); err == nil {
				t.Errorf("CheckFile(%q, %q) accepted", kind, name)
			}
			// The folder's own manifest has a key, but a manifest may not list it as data.
			if k, err := Key(testBox, kind, "web", testID, name); err == nil && name != "manifest.json" {
				t.Errorf("Key with file %q = %q, want an error", name, k)
			}
		}
	}
	good := map[string][]string{
		"vm":      {"vda.qcow2", "vdz.qcow2.age", "seed.iso", "nvram.fd.age"},
		"service": {"dump.pgdump", "dump.sql.gz.age"},
	}
	for kind, names := range good {
		for _, name := range names {
			if err := CheckFile(kind, name); err != nil {
				t.Errorf("CheckFile(%q, %q) = %v", kind, name, err)
			}
		}
	}
}

func TestLayout_IDsSortByTime(t *testing.T) {
	base := time.Date(2026, 12, 2, 2, 0, 12, 0, time.UTC)
	// Out of order on purpose, spanning a digit-width change in every field,
	// and one taken in a zone east of UTC so local time would sort it wrong.
	east := time.FixedZone("EET", 2*3600)
	times := []time.Time{
		base.Add(48 * time.Hour), base, base.AddDate(1, 0, 0), base.Add(9 * time.Second),
		base.Add(10 * time.Second), base.Add(-time.Hour).In(east), base.AddDate(0, -11, 0),
	}
	var ids []string
	for _, tm := range times {
		id := NewID(tm)
		if !ValidID(id) {
			t.Fatalf("NewID(%v) = %q, not a valid id", tm, id)
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	sort.Slice(times, func(i, j int) bool { return times[i].Before(times[j]) })
	for i, id := range ids {
		if want := times[i].UTC().Format("20060102T150405Z"); !strings.HasPrefix(id, want) {
			t.Errorf("sorted id %d = %q, want prefix %q", i, id, want)
		}
	}
}
