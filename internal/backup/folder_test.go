//go:build !windows

package backup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/nanocloud-io/nanocloud/internal/storage"
)

// localProbe stands in for the host: a fixed ext4 disk, so tests do not
// depend on what the machine running them keeps its temp directory on.
func localProbe(dir string) Evidence {
	dev, _ := FolderDev(dir) //nolint:errcheck // a zero Dev only makes the placement level 1
	return Evidence{Dev: dev, FS: "ext4", Media: MediaFixed}
}

func newTestFolder(t *testing.T) (*Folder, string) {
	t.Helper()
	root := t.TempDir()
	dev, err := FolderDev(root)
	if err != nil {
		t.Fatal(err)
	}
	f, err := NewFolder(FolderSpec{Root: root, Dev: dev, Probe: localProbe})
	if err != nil {
		t.Fatal(err)
	}
	// A CI disk may hold less than the real 5 GiB reserve.
	f.reserve = func(int64) int64 { return 0 }
	return f, root
}

func TestFolder_Contract(t *testing.T) {
	testDestination(t, func(t *testing.T) (Destination, plantFunc) {
		f, root := newTestFolder(t)
		return f, func(t *testing.T, raw string, data []byte) {
			t.Helper()
			p := filepath.Join(root, filepath.FromSlash(raw))
			if err := os.MkdirAll(filepath.Dir(p), 0o755); errors.Is(err, syscall.ENOTDIR) {
				return // "a.qcow2/x" cannot exist beside the file "a.qcow2"
			} else if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, data, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	})
}

// A backup is whatever has a manifest, so a manifest that is visible while
// half written, or data files left by a dead job, would pass for one.
func TestFolder_IncompleteBackupIsInvisible(t *testing.T) {
	ctx := context.Background()
	f, root := newTestFolder(t)
	complete := func() bool {
		t.Helper()
		ok, err := Complete(ctx, f, tBox, "vm", "web", tID)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}

	// The runner Puts data files first, so a job that dies after them leaves
	// exactly this state.
	tPut(t, f, tKey(t, "web", "vda.qcow2"), "disk")
	if complete() {
		t.Fatal("data files alone read as a complete backup")
	}

	// Hold a manifest Put open mid-stream: the bytes are arriving but the
	// stream has not ended, so nothing may exist at the final name yet.
	mk := tKey(t, "web", "manifest.json")
	mp, _ := mk.Path()
	pr, pw := io.Pipe()
	done := make(chan error, 1)
	go func() { _, err := f.Put(ctx, mk, pr); done <- err }()
	if _, err := pw.Write([]byte(`{"format":`)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(root, mp)); err == nil {
		t.Error("a manifest being written is already at its final name")
	}
	if complete() {
		t.Error("a half-written manifest reads as a complete backup")
	}
	_ = pw.CloseWithError(errors.New("link dropped")) //nolint:errcheck // CloseWithError always returns nil
	if err := <-done; err == nil {
		t.Fatal("Put of an interrupted stream succeeded")
	}
	if complete() {
		t.Error("an interrupted manifest left a complete backup")
	}

	// A dead job's leftovers are removed by the sweep, and only this box's.
	// Staging files carry the box id, so a folder shared by two boxes is swept
	// per box; the other box's job may be running right now.
	stale := filepath.Join(root, stagingDir, tBox+".dead")
	other := filepath.Join(root, stagingDir, "b-ffffff.other")
	if err := os.WriteFile(stale, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(other, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	otherBox, err := NewKey("b-ffffff", "vm", "web", tID, "vda.qcow2")
	if err != nil {
		t.Fatal(err)
	}
	tPut(t, f, otherBox, "theirs")

	n, err := f.Sweep(ctx, tBox)
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("Sweep removed %d, want 2 (the manifest-less backup and the staging file)", n)
	}
	if got := tList(t, f, tPrefix(t, "", "")); len(got) != 0 {
		t.Errorf("Sweep left %v", got)
	}
	if _, err := os.Lstat(other); err != nil {
		t.Errorf("Sweep touched another box's staging file: %v", err)
	}
	if _, err := f.Get(ctx, otherBox); err != nil {
		t.Errorf("Sweep touched another box's backup: %v", err)
	}

	tPut(t, f, tKey(t, "web", "vda.qcow2"), "disk")
	tPut(t, f, mk, "{}")
	if !complete() {
		t.Fatal("a finished backup is not complete")
	}
	if n, err := f.Sweep(ctx, tBox); err != nil || n != 0 {
		t.Errorf("Sweep of a complete backup = %d, %v; want 0, nil", n, err)
	}
}

// Writing under an unmounted mountpoint would fill the root disk while the
// destination card claims a second disk.
func TestFolder_RefusesUnmountedMountpoint(t *testing.T) {
	ctx := context.Background()
	f, root := newTestFolder(t)
	// An empty mountpoint is a real directory on the root filesystem, so only
	// its device number tells it from the disk that belongs there.
	f.dev++ // the disk the folder was saved on is not what is there now
	k := tKey(t, "web", "vda.qcow2")

	if _, err := f.Put(ctx, k, strings.NewReader("x")); !errors.Is(err, ErrNotMounted) {
		t.Errorf("Put = %v, want ErrNotMounted", err)
	}
	if _, err := f.Get(ctx, k); !errors.Is(err, ErrNotMounted) {
		t.Errorf("Get = %v, want ErrNotMounted", err)
	}
	if _, err := f.List(ctx, tPrefix(t, "", "")); !errors.Is(err, ErrNotMounted) {
		t.Errorf("List = %v, want ErrNotMounted", err)
	}
	if err := f.Delete(ctx, k); !errors.Is(err, ErrNotMounted) {
		t.Errorf("Delete = %v, want ErrNotMounted", err)
	}
	if _, _, _, err := f.Space(ctx); !errors.Is(err, ErrNotMounted) {
		t.Errorf("Space = %v, want ErrNotMounted", err)
	}
	if !errors.Is(ErrNotMounted, ErrUnreachable) {
		t.Error("ErrNotMounted must be an ErrUnreachable so the job fails without a fallback")
	}
	if es, err := os.ReadDir(root); err != nil || len(es) != 0 {
		t.Errorf("a refused folder was written to: %v, %v", es, err)
	}
}

func TestFolder_AbortsBelowReserve(t *testing.T) {
	ctx := context.Background()
	k := tKey(t, "web", "vda.qcow2")
	data := bytes.Repeat([]byte("x"), 8<<10)

	// The disk filling during a long copy is the case a start-only check misses.
	t.Run("DropsMidStream", func(t *testing.T) {
		f, root := newTestFolder(t)
		f.reserve = func(int64) int64 { return 100 }
		f.checkEvery = 1 << 10
		var calls atomic.Int32
		f.space = func() (int64, int64, error) {
			if calls.Add(1) == 1 {
				return 1000, 10000, nil // fine when the job starts
			}
			return 50, 10000, nil // something else filled the disk
		}
		if _, err := f.Put(ctx, k, bytes.NewReader(data)); !errors.Is(err, ErrBelowReserve) {
			t.Fatalf("Put = %v, want ErrBelowReserve", err)
		}
		if _, err := f.Get(ctx, k); !errors.Is(err, ErrNotFound) {
			t.Errorf("an aborted Put left an object: %v", err)
		}
		if es, _ := os.ReadDir(filepath.Join(root, stagingDir)); len(es) != 0 {
			t.Errorf("an aborted Put left staging files: %v", es)
		}
	})

	t.Run("AlreadyBelowAtStart", func(t *testing.T) {
		f, _ := newTestFolder(t)
		f.reserve = func(int64) int64 { return 100 }
		f.space = func() (int64, int64, error) { return 99, 10000, nil }
		if _, err := f.Put(ctx, k, strings.NewReader("x")); !errors.Is(err, ErrBelowReserve) {
			t.Fatalf("Put = %v, want ErrBelowReserve", err)
		}
	})

	t.Run("DefaultReserve", func(t *testing.T) {
		for _, c := range []struct{ total, want int64 }{
			{100 << 30, 5 << 30},   // 5% is 5 GiB
			{1000 << 30, 50 << 30}, // 5% beats the floor
			{10 << 30, 5 << 30},    // the floor beats 5%
		} {
			if got := defaultReserve(c.total); got != c.want {
				t.Errorf("defaultReserve(%d) = %d, want %d", c.total, got, c.want)
			}
		}
	})
}

// Backups hold guest disks and database dumps; only the owner reads them.
func TestBackupFilesArePrivate(t *testing.T) {
	f, root := newTestFolder(t)
	k := tKey(t, "web", "manifest.json")
	tPut(t, f, k, "{}")
	// Directories keep the search bit pools use; a umask may only remove more.
	p, _ := k.Path()

	for rel := filepath.Dir(p); rel != "."; rel = filepath.Dir(rel) {
		st, err := os.Lstat(filepath.Join(root, rel))
		if err != nil {
			t.Fatal(err)
		}
		if perm := st.Mode().Perm(); perm&0o700 != 0o700 || perm&^storage.DirMode != 0 {
			t.Errorf("%s is %o, want owner-only or %o", rel, perm, storage.DirMode)
		}
	}
	st, err := os.Lstat(filepath.Join(root, p))
	if err != nil {
		t.Fatal(err)
	}
	if perm := st.Mode().Perm(); perm&0o077 != 0 {
		t.Errorf("backup file is %o, want no group or other access", perm)
	}
	// The README holds nothing secret and is meant to be read without us.
	rs, err := os.Lstat(filepath.Join(root, "nanocloud", "README.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if perm := rs.Mode().Perm(); perm&0o044 != 0 && perm&0o004 == 0 {
		t.Errorf("README is %o, want it world-readable", perm)
	}
}

func TestFolder_WritesREADMEOnce(t *testing.T) {
	f, root := newTestFolder(t)
	tPut(t, f, tKey(t, "web", "vda.qcow2"), "1")
	p := filepath.Join(root, "nanocloud", "README.txt")
	got, err := os.ReadFile(p)
	if err != nil || string(got) != folderREADME {
		t.Fatalf("README = %q, %v", got, err)
	}
	if err := os.WriteFile(p, []byte("edited"), 0o644); err != nil {
		t.Fatal(err)
	}
	tPut(t, f, tKey(t, "web", "vdb.qcow2"), "1")
	if got, _ := os.ReadFile(p); string(got) != "edited" {
		t.Errorf("a later Put rewrote the README: %q", got)
	}
}

// Someone with write access to a share can plant a link in the tree; no
// operation may leave the root through it.
func TestFolder_DoesNotFollowSymlinkOutOfRoot(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	root, outside := filepath.Join(base, "root"), filepath.Join(base, "outside")
	for _, d := range []string{root, outside} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	dev, err := FolderDev(root)
	if err != nil {
		t.Fatal(err)
	}
	f, err := NewFolder(FolderSpec{Root: root, Dev: dev, Probe: localProbe})
	if err != nil {
		t.Fatal(err)
	}
	f.reserve = func(int64) int64 { return 0 }

	k := tKey(t, "web", "vda.qcow2")
	secret := filepath.Join(outside, tID, "vda.qcow2")
	if err := os.MkdirAll(filepath.Dir(secret), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secret, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	// The link is one level too deep to stay inside: nanocloud/<box>/vm is
	// three below the root, so four ".." land beside it, at outside.
	link := filepath.Join(root, "nanocloud", tBox, "vm", "web")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../../../outside", link); err != nil {
		t.Fatal(err)
	}

	if rc, err := f.Get(ctx, k); err == nil {
		got, _ := io.ReadAll(rc)
		_ = rc.Close() //nolint:errcheck // test read
		t.Errorf("Get followed a link out of the root and read %q", got)
	}
	if _, err := f.Put(ctx, k, strings.NewReader("pwned")); err == nil {
		t.Error("Put through an escaping link succeeded")
	}
	if got, _ := os.ReadFile(secret); string(got) != "secret" {
		t.Errorf("a write went through the link: %q", got)
	}
	if err := f.Delete(ctx, k); err == nil {
		t.Error("Delete through an escaping link succeeded")
	}
	if _, err := os.Lstat(secret); err != nil {
		t.Errorf("Delete removed a file outside the root: %v", err)
	}
	if got := tList(t, f, tPrefix(t, "", "")); len(got) != 0 {
		t.Errorf("List returned %v through an escaping link", got)
	}
	if es, _ := os.ReadDir(outside); len(es) != 1 {
		t.Errorf("outside the root now holds %v", es)
	}
}

func TestNewFolder_RefusesBadRoots(t *testing.T) {
	d := t.TempDir()
	file := filepath.Join(d, "f")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	pool := filepath.Join(d, "pool")
	if err := os.MkdirAll(filepath.Join(pool, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Each of these would make backups land somewhere they must not, or
	// somewhere the cwd decides.
	for name, s := range map[string]FolderSpec{
		"relative":   {Root: "backups"},
		"unclean":    {Root: d + "/../" + filepath.Base(d)},
		"slash":      {Root: "/"},
		"missing":    {Root: filepath.Join(d, "nope")},
		"a file":     {Root: file},
		"the pool":   {Root: pool, Pools: []string{pool}},
		"in a pool":  {Root: filepath.Join(pool, "sub"), Pools: []string{pool}},
		"state dir":  {Root: pool, StateDir: pool},
		"empty root": {},
	} {
		if _, err := NewFolder(s); err == nil {
			t.Errorf("%s: NewFolder accepted %+v", name, s)
		}
	}
	// Beside a pool, or below the state dir, is fine.
	if _, err := NewFolder(FolderSpec{Root: d, Pools: []string{pool}, StateDir: filepath.Dir(d), Probe: localProbe}); err != nil {
		t.Errorf("NewFolder refused a good root: %v", err)
	}
}

// A link to a real key must not list twice, and a directory named like a
// file is not an object.
func TestFolder_ListSkipsEntriesThatAreNotRegularFiles(t *testing.T) {
	f, root := newTestFolder(t)
	good := tKey(t, "web", "vda.qcow2")
	tPut(t, f, good, "1")
	dir := filepath.Join(root, "nanocloud", tBox, "vm", "web", tID)
	if err := os.Symlink("vda.qcow2", filepath.Join(dir, "vdb.qcow2")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "vdc.qcow2"), 0o755); err != nil {
		t.Fatal(err)
	}
	gp, _ := good.Path()
	if got := tList(t, f, tPrefix(t, "", "")); len(got) != 1 || got[0] != gp {
		t.Errorf("List = %v, want only %s", got, gp)
	}
}

// Until encryption exists, plaintext must not be written anywhere that can
// leave the box, so a non-local folder is refused when it is saved.
func TestFolder_RefusesNonLocalBeforeEncryption(t *testing.T) {
	for name, e := range map[string]Evidence{
		"nfs share":    {Dev: 99, FS: "nfs"},
		"usb disk":     {Dev: 99, FS: "ext4", Media: MediaRemovable},
		"cannot tell":  {},
		"unknown disk": {Dev: 99, FS: "weirdfs", Media: MediaFixed},
	} {
		_, err := NewFolder(FolderSpec{Root: t.TempDir(), Probe: func(string) Evidence { return e }})
		if !errors.Is(err, ErrNonLocalFolder) {
			t.Errorf("%s: NewFolder err = %v, want ErrNonLocalFolder", name, err)
		}
	}
}

// This disk is local whatever its device looks like: a cloud VM's disk sits
// on a bus the classifier does not know (Hyper-V's VMBus), and refusing it
// left backups off on every such host.
func TestFolder_BuiltInIsLocalOnAnUnknownDisk(t *testing.T) {
	f, err := NewFolder(FolderSpec{Root: t.TempDir(), BuiltIn: true, Probe: func(string) Evidence { return Evidence{} }})
	if err != nil || f.Locate().NonLocal {
		t.Fatalf("NewFolder = %+v, %v; want a local folder", f, err)
	}
}

// Locate reports what was computed from the disks, not a fixed claim.
func TestFolder_LocateReportsPlacement(t *testing.T) {
	root, pool := t.TempDir(), t.TempDir()
	dev, err := FolderDev(root)
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		poolDev uint64
		want    Placement
	}{
		"pool on the same device": {dev, Placement{Level: 1}},
		"pool on another device":  {dev + 1, Placement{Level: 2}},
	} {
		f, err := NewFolder(FolderSpec{Root: root, Pools: []string{pool}, Probe: func(d string) Evidence {
			if d == pool {
				return Evidence{Dev: c.poolDev}
			}
			return localProbe(d)
		}})
		if err != nil {
			t.Fatal(err)
		}
		if got := f.Locate(); got != c.want {
			t.Errorf("%s: Locate = %+v, want %+v", name, got, c.want)
		}
	}
}

// Anyone with write access to the share can plant a FIFO at a backup's name;
// open(2) on one waits for a writer that never comes.
func TestFolder_GetRefusesAFIFOWithoutBlocking(t *testing.T) {
	ctx := context.Background()
	f, root := newTestFolder(t)
	k := tKey(t, "web", "manifest.json")
	p, _ := k.Path()
	full := filepath.Join(root, p)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(full, 0o600); err != nil {
		t.Fatal(err)
	}
	// A regressed Get is parked in open(2); a writer lets it go, so the
	// regression fails this test instead of hanging the suite.
	t.Cleanup(func() {
		if w, err := os.OpenFile(full, os.O_RDWR|syscall.O_NONBLOCK, 0); err == nil {
			_ = w.Close() //nolint:errcheck // only releasing a blocked reader
		}
	})

	got := make(chan error, 1)
	go func() {
		rc, err := f.Get(ctx, k)
		if rc != nil {
			_ = rc.Close() //nolint:errcheck // test read
		}
		got <- err
	}()
	select {
	case err := <-got:
		if err == nil {
			t.Error("Get returned a FIFO as if it were a backup file")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Get blocked on a FIFO")
	}

	type result struct {
		ok  bool
		err error
	}
	done := make(chan result, 1)
	go func() {
		ok, err := Complete(ctx, f, tBox, "vm", "web", tID)
		done <- result{ok, err}
	}()
	select {
	case r := <-done:
		if r.err != nil || r.ok {
			t.Errorf("Complete = %v, %v; a FIFO is not a manifest", r.ok, r.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Complete blocked on a FIFO")
	}
}

// Directories Put created are entries in their parents, which a power cut
// can undo unless each parent is synced too.
func TestFolder_PutSyncsEveryDirectoryAboveTheFile(t *testing.T) {
	f, _ := newTestFolder(t)
	k := tKey(t, "web", "vda.qcow2")
	var synced []string
	f.fsync = func(r *os.Root, dir string) error {
		synced = append(synced, dir)
		return syncDir(r, dir)
	}
	tPut(t, f, k, "disk")

	// The call order is checked, not durability: a power cut cannot be tested.
	want := []string{
		"nanocloud/" + tBox + "/vm/web/" + tID,
		"nanocloud/" + tBox + "/vm/web",
		"nanocloud/" + tBox + "/vm",
		"nanocloud/" + tBox,
		"nanocloud",
		".",
	}
	if strings.Join(synced, "\n") != strings.Join(want, "\n") {
		t.Errorf("synced %q, want %q", synced, want)
	}
}

// A Put that returns an error must leave nothing published: a manifest left
// behind would read as a finished backup the job believes it never made.
func TestFolder_PutUndoesItselfWhenTheFinalSyncFails(t *testing.T) {
	f, root := newTestFolder(t)
	boom := errors.New("disk said no")
	f.fsync = func(*os.Root, string) error { return boom }
	k := tKey(t, "web", "manifest.json")

	if _, err := f.Put(context.Background(), k, strings.NewReader("{}")); !errors.Is(err, boom) {
		t.Fatalf("Put = %v, want the sync error", err)
	}
	f.fsync = syncDir
	if _, err := f.Get(context.Background(), k); !errors.Is(err, ErrNotFound) {
		t.Errorf("a failed Put left its object published: %v", err)
	}
	if ok, err := Complete(context.Background(), f, tBox, "vm", "web", tID); err != nil || ok {
		t.Errorf("Complete = %v, %v after a failed manifest Put", ok, err)
	}
	if es, _ := os.ReadDir(filepath.Join(root, stagingDir)); len(es) != 0 {
		t.Errorf("a failed Put left staging files: %v", es)
	}
}

// A link inside a pool leads into it, whatever the path says.
func TestNewFolder_RefusesARootThatResolvesIntoAPool(t *testing.T) {
	d := t.TempDir()
	pool := filepath.Join(d, "pool")
	if err := os.MkdirAll(filepath.Join(pool, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(d, "elsewhere")
	if err := os.Symlink(filepath.Join(pool, "sub"), link); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFolder(FolderSpec{Root: link, Pools: []string{pool}, Probe: localProbe}); err == nil {
		t.Error("NewFolder accepted a root that is a link into a pool")
	}
	// The pool itself may be the link.
	plink := filepath.Join(d, "poollink")
	if err := os.Symlink(pool, plink); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFolder(FolderSpec{Root: filepath.Join(pool, "sub"), Pools: []string{plink}, Probe: localProbe}); err == nil {
		t.Error("NewFolder accepted a root below a pool named by a link")
	}
	if _, err := NewFolder(FolderSpec{Root: d, Pools: []string{filepath.Join(d, "gone")}, Probe: localProbe}); err == nil {
		t.Error("NewFolder accepted a pool it could not resolve")
	}
}

func TestFolder_DeletingTheLastFileRemovesTheBackupFolder(t *testing.T) {
	ctx := context.Background()
	f, root := newTestFolder(t)
	var keys []ObjectKey
	for _, file := range []string{"vda.qcow2", "manifest.json"} {
		k, err := NewKey(tBox, "vm", "web", tID, file)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.Put(ctx, k, strings.NewReader("x")); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, k)
	}
	dir := filepath.Join(root, "nanocloud", tBox, "vm", "web", tID)
	for i, k := range keys {
		if err := f.Delete(ctx, k); err != nil {
			t.Fatal(err)
		}
		_, err := os.Stat(dir)
		if gone := errors.Is(err, os.ErrNotExist); gone != (i == len(keys)-1) {
			t.Fatalf("after deleting %d of %d files the folder is gone = %t", i+1, len(keys), gone)
		}
	}
}

// Testing a destination writes under a subject no real one can be named, and
// its delete leaves that subject's empty directory behind. It must be seen by
// nothing that lists or sweeps: it is not a deleted service's backups.
func TestRunTest_LeavesNothingThatListsOrSweeps(t *testing.T) {
	ctx := context.Background()
	f, _ := newTestFolder(t)
	if res := RunTest(ctx, f, tBox, time.Now()); !res.OK {
		t.Fatalf("test = %+v", res)
	}
	for _, kind := range []string{"", "service"} {
		p, err := NewPrefix(tBox, kind, "")
		if err != nil {
			t.Fatal(err)
		}
		if objs, lerr := f.List(ctx, p); lerr != nil || len(objs) != 0 {
			t.Errorf("listing %q after a test = %v (%v)", kind, objs, lerr)
		}
	}
	if n, err := f.Sweep(ctx, tBox); err != nil || n != 0 {
		t.Errorf("sweeping after a test removed %d (%v)", n, err)
	}
}

// plantBackups writes n finished-looking backups of one service straight to
// disk, which is much faster than n Puts.
func plantBackups(t *testing.T, root string, n int) {
	t.Helper()
	for i := range n {
		dir := filepath.Join(root, "nanocloud", tBox, "service", "db", fmt.Sprintf("20261202T040000Z-%04x", i))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// dyingCtx reports itself cancelled after Err has been asked after times.
type dyingCtx struct {
	context.Context
	after int64
	asked atomic.Int64
}

func (c *dyingCtx) Err() error {
	if c.asked.Add(1) > c.after {
		return context.Canceled
	}
	return nil
}

// A listing is bounded by its context, or the desk's 20 seconds bound
// nothing on a share with a great many files or one that hangs.
func TestFolder_ListStopsWhenItsContextEnds(t *testing.T) {
	f, root := newTestFolder(t)
	plantBackups(t, root, 500)
	p, err := NewPrefix(tBox, "", "")
	if err != nil {
		t.Fatal(err)
	}
	ctx := &dyingCtx{Context: context.Background(), after: 20}
	if objs, err := f.List(ctx, p); !errors.Is(err, context.Canceled) {
		t.Fatalf("List listed %d objects, err %v; want it to stop with the context's error", len(objs), err)
	}
}

func TestFolder_ListStopsAtItsCapAndSaysSo(t *testing.T) {
	f, root := newTestFolder(t)
	f.maxList = 10
	plantBackups(t, root, 30)
	p, err := NewPrefix(tBox, "", "")
	if err != nil {
		t.Fatal(err)
	}
	objs, err := f.List(context.Background(), p)
	if !errors.Is(err, ErrTruncated) || len(objs) != 10 {
		t.Fatalf("listed %d objects, err %v; want 10 and ErrTruncated", len(objs), err)
	}
	f.maxList = 30
	if objs, err = f.List(context.Background(), p); err != nil || len(objs) != 30 {
		t.Fatalf("a listing of exactly the cap: %d objects, err %v", len(objs), err)
	}
}
