//go:build !windows

package backup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nanocloud-io/nanocloud/internal/backup/backuptest"
)

type catFixture struct {
	cat   *Catalog
	store *Store
	this  string
}

// newCatFixture builds a catalog over a real store and real folders. The
// reserve is zero so the answer does not depend on the machine's free space.
func newCatFixture(t *testing.T, probe func(string) Evidence, pools ...string) catFixture {
	t.Helper()
	if probe == nil {
		probe = localProbe
	}
	f, this := newTestFolder(t)
	store := openStore(t)
	cat, err := NewCatalog(CatalogConfig{Store: store, ThisDisk: f, ThisDiskPath: this, Probe: probe,
		Pools: func() []string { return pools }, Reserve: func(int64) int64 { return 0 }})
	if err != nil {
		t.Fatal(err)
	}
	return catFixture{cat, store, this}
}

func nasProbe(dir string) Evidence {
	dev, _ := FolderDev(dir) //nolint:errcheck // a zero Dev only makes the placement level 1
	return Evidence{Dev: dev, FS: "nfs"}
}

func usePolicy(t *testing.T, s *Store, key, dest string) {
	t.Helper()
	if err := s.Update(func(st *State) error {
		if st.Policies == nil {
			st.Policies = map[string]json.RawMessage{}
		}
		raw, err := json.Marshal(Policy{Enabled: true, Destination: dest})
		st.Policies[key] = raw
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestCatalog_ListsThisDiskFirstWithItsLevel(t *testing.T) {
	g := newCatFixture(t, nil)
	if _, err := g.cat.SaveFolder(context.Background(), "extra", t.TempDir(), true); err != nil {
		t.Fatal(err)
	}
	list, err := g.cat.List(context.Background())
	if err != nil || len(list) != 2 {
		t.Fatalf("List = %+v, %v", list, err)
	}
	if list[0].Name != ThisDisk || list[0].Path != g.this || list[0].LevelWord != "Same disk only" || !list[0].SpaceKnown {
		t.Fatalf("This disk = %+v", list[0])
	}
	if list[1].Name != "extra" || list[1].Type != TypeFolder {
		t.Fatalf("folder = %+v", list[1])
	}
}

// Placement is a fact computed from the disks, never typed in: a folder on
// another device than the pool reads as a second disk.
func TestCatalog_PlacementComesFromTheDisks(t *testing.T) {
	pool := t.TempDir()
	probe := func(dir string) Evidence {
		dev := uint64(2)
		if strings.HasPrefix(dir, pool) {
			dev = 1
		}
		return Evidence{Dev: dev, FS: "ext4", Media: MediaFixed}
	}
	g := newCatFixture(t, probe, pool)
	v, err := g.cat.SaveFolder(context.Background(), "second", t.TempDir(), true)
	if err != nil || v.Level != 2 || v.LevelWord != "Second disk" || v.NonLocal {
		t.Fatalf("view = %+v, %v", v, err)
	}
}

func TestCatalog_RefusesANonLocalFolderAndSavesNothing(t *testing.T) {
	g := newCatFixture(t, nasProbe)
	// This disk is built before the catalog and so is not affected.
	_, err := g.cat.SaveFolder(context.Background(), "nas", t.TempDir(), true)
	if !errors.Is(err, ErrNonLocalFolder) {
		t.Fatalf("err = %v", err)
	}
	if st, _ := g.store.Load(); len(st.Destinations) != 0 { //nolint:errcheck // the assertion below fails on a bad load
		t.Fatalf("a refused folder was saved: %+v", st.Destinations)
	}
}

func TestCatalog_RefusesAFolderInsideAPool(t *testing.T) {
	pool := t.TempDir()
	g := newCatFixture(t, nil, pool)
	sub := filepath.Join(pool, "backups")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := g.cat.SaveFolder(context.Background(), "inpool", sub, true)
	var refused FolderRefused
	if !errors.As(err, &refused) || !strings.Contains(refused.Reason, "disk pool") {
		t.Fatalf("err = %v", err)
	}
}

func TestCatalog_NamesAndFoldersAreUnique(t *testing.T) {
	g := newCatFixture(t, nil)
	ctx := context.Background()
	dir := t.TempDir()
	if _, err := g.cat.SaveFolder(ctx, "one", dir, true); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		name, path string
		create     bool
		want       error
	}{
		"same name":      {"one", t.TempDir(), true, ErrDestExists},
		"same folder":    {"two", dir, true, ErrDestExists},
		"this disk name": {ThisDisk, t.TempDir(), true, ErrDestExists},
		"this disk path": {"two", g.this, true, ErrDestExists},
		"edit unknown":   {"nope", t.TempDir(), false, ErrDestUnknown},
		"edit this disk": {ThisDisk, t.TempDir(), false, ErrDestBuiltIn},
	} {
		if _, err := g.cat.SaveFolder(ctx, tc.name, tc.path, tc.create); !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", name, err, tc.want)
		}
	}
	if _, err := g.cat.SaveFolder(ctx, "Bad Name", t.TempDir(), true); err == nil {
		t.Error("a name with a capital and a space was accepted")
	}
}

func TestCatalog_RemoveRefusedWhileAPolicyUsesIt(t *testing.T) {
	g := newCatFixture(t, nil)
	dir := t.TempDir()
	if _, err := g.cat.SaveFolder(context.Background(), "nas", dir, true); err != nil {
		t.Fatal(err)
	}
	usePolicy(t, g.store, "service/db", "nas")
	usePolicy(t, g.store, "vm/web", "nas")

	var inUse *InUseError
	err := g.cat.Remove("nas")
	if !errors.As(err, &inUse) || strings.Join(inUse.Users, ",") != "db,web" {
		t.Fatalf("err = %v", err)
	}
	if err.Error() != "Used by 2 schedules: db, web. Move them first." {
		t.Fatalf("message = %q", err)
	}
	if st, _ := g.store.Load(); len(st.Destinations) != 1 { //nolint:errcheck // the assertion fails on a bad load
		t.Fatal("a destination in use was removed")
	}
}

// Removing a destination forgets it. What it holds is not ours to delete.
func TestCatalog_RemoveKeepsTheBackupsAndDropsItsKeys(t *testing.T) {
	g := newCatFixture(t, nil)
	dir := t.TempDir()
	if _, err := g.cat.SaveFolder(context.Background(), "nas", dir, true); err != nil {
		t.Fatal(err)
	}
	d, err := g.cat.Get("nas")
	if err != nil {
		t.Fatal(err)
	}
	key := tKey(t, "web", "vda.qcow2")
	tPut(t, d, key, "disk")
	if err = g.store.Update(func(st *State) error {
		st.Keys = map[string]secret{"dest/nas/secret_key": secret("v-NAS-123456"), "dest/nasa/secret_key": secret("v-OTHER-1234")}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if err = g.cat.Remove("nas"); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(dir, "nanocloud", tBox, "vm", "web", tID, "vda.qcow2")); err != nil {
		t.Fatalf("the backup is gone: %v", err)
	}
	st, _ := g.store.Load() //nolint:errcheck // the assertions fail on a bad load
	if len(st.Keys["dest/nas/secret_key"]) != 0 || len(st.Keys["dest/nasa/secret_key"]) == 0 {
		t.Fatalf("keys after remove = %v: the removed one's must go and a neighbour whose name starts the same must stay", st.Keys)
	}
	if err = g.cat.Remove("nas"); !errors.Is(err, ErrDestUnknown) {
		t.Fatalf("second remove = %v", err)
	}
	if err = g.cat.Remove(ThisDisk); !errors.Is(err, ErrDestBuiltIn) {
		t.Fatalf("remove This disk = %v", err)
	}
}

// A credential is reported as set or not set and never read back.
func TestCatalog_SecretsAreWriteOnly(t *testing.T) {
	prev := credentialFields
	credentialFields = map[string][]string{TypeFolder: {"secret_key"}}
	t.Cleanup(func() { credentialFields = prev })

	c := backuptest.New(t)
	g := newCatFixture(t, nil)
	ctx := context.Background()
	for _, n := range []string{"with", "without"} {
		if _, err := g.cat.SaveFolder(ctx, n, t.TempDir(), true); err != nil {
			t.Fatal(err)
		}
	}
	planted := c.Plant("dest-secret-key")
	if err := g.store.Update(func(st *State) error {
		st.Keys = map[string]secret{"dest/with/secret_key": secret(planted)}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	list, err := g.cat.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, v := range list {
		got[v.Name] = v.Secrets["secret_key"]
	}
	if got["with"] != "set" || got["without"] != "not set" || got[ThisDisk] != "" {
		t.Fatalf("secrets = %v", got)
	}
	b, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	c.Capture("destination list", b)
	c.Check()
}

func TestCatalog_SpaceThatCannotBeKnownIsSaidSo(t *testing.T) {
	g := newCatFixture(t, nil)
	g.cat.cfg.ThisDisk = noSpace{g.cat.cfg.ThisDisk}
	list, err := g.cat.List(context.Background())
	if err != nil || list[0].SpaceKnown || list[0].FreeBytes != 0 || list[0].TotalBytes != 0 || list[0].Problem != "" {
		t.Fatalf("view = %+v, %v", list[0], err)
	}
}

type noSpace struct{ Destination }

func (noSpace) Space(context.Context) (int64, int64, bool, error) { return 0, 0, false, nil }

// The folder is there but the disk behind it is not the one that was saved.
func TestCatalog_AnUnmountedFolderIsAProblemNotAnError(t *testing.T) {
	g := newCatFixture(t, nil)
	ctx := context.Background()
	if _, err := g.cat.SaveFolder(ctx, "usb", t.TempDir(), true); err != nil {
		t.Fatal(err)
	}
	if err := g.store.Update(func(st *State) error {
		rec := st.Destinations["usb"]
		rec.Dev++
		st.Destinations["usb"] = rec
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	list, err := g.cat.List(ctx)
	if err != nil || !strings.Contains(list[1].Problem, "isn't mounted") {
		t.Fatalf("view = %+v, %v", list[1], err)
	}
	res, err := g.cat.Test(ctx, "usb")
	if err != nil || res.OK || !strings.Contains(res.Message, "isn't mounted") {
		t.Fatalf("test = %+v, %v", res, err)
	}
}

func TestCatalog_TestWritesReadsAndRemovesItsFile(t *testing.T) {
	g := newCatFixture(t, nil)
	ctx := context.Background()
	res, err := g.cat.Test(ctx, ThisDisk)
	if err != nil || !res.OK || res.LevelWord != "Same disk only" || !res.SpaceKnown {
		t.Fatalf("test = %+v, %v", res, err)
	}
	var left []string
	_ = filepath.WalkDir(g.this, func(p string, d os.DirEntry, _ error) error { //nolint:errcheck // a walk error only shortens the list
		if d != nil && d.Type().IsRegular() && !strings.HasSuffix(p, "README.txt") {
			left = append(left, p)
		}
		return nil
	})
	if len(left) != 0 {
		t.Fatalf("the test left files behind: %v", left)
	}
	// The result is kept for the list.
	list, _ := g.cat.List(ctx) //nolint:errcheck // the assertion fails on a bad load
	if list[0].LastTest == nil || !list[0].LastTest.OK {
		t.Fatalf("last test = %+v", list[0].LastTest)
	}
}

// A destination that returns different bytes than it was given has not
// stored the backup, however politely it answered.
func TestRunTest_ReadsBackWhatWasWritten(t *testing.T) {
	d := lying{NewMemDestination(Placement{Level: 1})}
	res := RunTest(context.Background(), d, tBox, time.Now())
	if res.OK || res.Message != "Wrote a test file but read back something else." {
		t.Fatalf("result = %+v", res)
	}
}

type lying struct{ *MemDestination }

func (l lying) Get(ctx context.Context, k ObjectKey) (io.ReadCloser, error) {
	r, err := l.MemDestination.Get(ctx, k)
	if err != nil {
		return nil, err
	}
	_ = r.Close() //nolint:errcheck // an in-memory reader
	return io.NopCloser(bytes.NewReader([]byte("something else"))), nil
}

func TestRunTest_FailsWhenTheDestinationWillNotTakeAFile(t *testing.T) {
	m := NewMemDestination(Placement{Level: 1})
	m.Unreachable(true)
	if res := RunTest(context.Background(), m, tBox, time.Now()); res.OK || res.Message == "" {
		t.Fatalf("result = %+v", res)
	}
	m = NewMemDestination(Placement{Level: 1})
	m.FailAfter(10)
	if res := RunTest(context.Background(), m, tBox, time.Now()); res.OK || !strings.HasPrefix(res.Message, "Couldn't write a test file") {
		t.Fatalf("result = %+v", res)
	}
}

// Testing a folder that is not saved must save nothing.
func TestCatalog_TestingADraftSavesNothing(t *testing.T) {
	g := newCatFixture(t, nil)
	res, err := g.cat.TestFolder(context.Background(), t.TempDir())
	if err != nil || !res.OK {
		t.Fatalf("test = %+v, %v", res, err)
	}
	if st, _ := g.store.Load(); len(st.Destinations) != 0 { //nolint:errcheck // the assertion fails on a bad load
		t.Fatalf("a draft test saved %+v", st.Destinations)
	}
	nas := newCatFixture(t, nasProbe)
	if res, err = nas.cat.TestFolder(context.Background(), t.TempDir()); err != nil || res.OK || res.Message != NonLocalMessage {
		t.Fatalf("non-local draft = %+v, %v", res, err)
	}
}
