//go:build !windows

package backup

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/nanocloud-io/nanocloud/internal/storage"
)

var (
	// ErrNotMounted means the folder exists but the disk it was saved on is
	// not behind it. It is an ErrUnreachable, so the job fails and nothing is
	// written to the root filesystem under the empty mountpoint.
	ErrNotMounted = fmt.Errorf("%w: not mounted, the folder is there but the disk behind it isn't", ErrUnreachable)
	// ErrBelowReserve means writing on would leave the destination with less
	// free space than the reserve kept for the guests.
	ErrBelowReserve = errors.New("backup: not enough free space left at the destination")
	// ErrTruncated is returned by List together with the objects it did read,
	// when there were more than one listing returns.
	ErrTruncated = errors.New("backup: the destination holds more objects than one listing returns")
	// ErrNonLocalFolder refuses a folder whose disk can leave this box. It
	// goes when encryption does; until then plaintext must not be put there.
	ErrNonLocalFolder = errors.New("backup: this disk can be carried away or is shared over the network, so its backups must be encrypted. Nano Cloud can't encrypt backups yet in this version")
)

const (
	// stagingDir holds files while they are written. It is outside the
	// "nanocloud/<box>" tree List walks, and on the same filesystem as it, so
	// the rename that publishes a file is atomic.
	stagingDir = ".staging"
	// maxListed is the most objects one List returns.
	maxListed = 100000
)

// folderREADME is written once, so the backups can be restored by hand.
const folderREADME = `Nano Cloud backups.

Each folder below <box-id>/vm/ or <box-id>/service/ is one backup.
manifest.json lists its files and their SHA-256. A folder without a
manifest.json is an unfinished backup and can be deleted.

To restore a Postgres dump without Nano Cloud:
  pg_restore -d <db> dump.pgdump
To boot a VM disk: it is a standalone qcow2.
  qemu-img info vda.qcow2
then attach it to any KVM VM.
Files ending .age are encrypted:
  age -d -i recovery-key.txt -o vda.qcow2 vda.qcow2.age
`

// FolderSpec says where a Folder lives.
type FolderSpec struct {
	// Root is an absolute, clean path to an existing directory.
	Root string
	// Dev is Root's st_dev as FolderDev reported it when the folder was
	// saved. Every call checks it still matches.
	Dev uint64
	// Pools are the VM disk pools, and StateDir the daemon's state
	// directory. Backups may not live in a pool or be the state directory.
	Pools    []string
	StateDir string
	// Probe reports what is known of a directory's disk; nil asks the host.
	// Tests set it so the result does not depend on the machine.
	Probe func(dir string) Evidence
	// BuiltIn marks This disk, which is local by definition: it sits beside
	// the VM disks, so encrypting it protects nothing. Only its level is measured.
	BuiltIn bool
}

// Folder is a Destination that keeps backups as plain files below a
// directory, so they can be read without Nano Cloud. It is safe for
// concurrent use; it holds no state beyond what is on disk.
type Folder struct {
	root  string
	dev   uint64
	place Placement

	// The fields below are what tests replace.
	fsync      func(r *os.Root, dir string) error
	space      func() (free, total int64, err error)
	reserve    func(total int64) int64
	checkEvery int64
	maxList    int
}

// FolderDev returns the st_dev of dir, to record when a folder is saved.
func FolderDev(dir string) (uint64, error) {
	st, err := os.Stat(dir)
	if err != nil {
		return 0, err
	}
	return devOf(st)
}

func devOf(st fs.FileInfo) (uint64, error) {
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, errors.New("backup: no device number for this file")
	}
	return uint64(sys.Dev), nil //nolint:gosec // an identity to compare, not a quantity
}

// NewFolder validates the spec and returns the destination. Only the path is
// checked here; whether the service may write there is the caller's save-time
// writability test, and whether the disk is there is checked on every call.
func NewFolder(s FolderSpec) (*Folder, error) {
	if !filepath.IsAbs(s.Root) || filepath.Clean(s.Root) != s.Root || s.Root == "/" {
		return nil, fmt.Errorf("backup: folder %q must be a clean absolute path other than /", s.Root)
	}
	if st, err := os.Stat(s.Root); err != nil || !st.IsDir() {
		return nil, fmt.Errorf("backup: folder %q is not a directory", s.Root)
	}
	// Compared after resolving links: a link inside a pool, or a pool that is
	// itself a link, leads there whatever the path says.
	realRoot, err := filepath.EvalSymlinks(s.Root)
	if err != nil {
		return nil, fmt.Errorf("backup: folder %q cannot be resolved: %w", s.Root, err)
	}
	for _, p := range s.Pools {
		realPool, err := filepath.EvalSymlinks(filepath.Clean(p))
		if err != nil {
			return nil, fmt.Errorf("backup: disk pool %q cannot be resolved: %w", p, err)
		}
		if r, err := filepath.Rel(realPool, realRoot); err == nil && r != ".." && !strings.HasPrefix(r, "../") {
			return nil, fmt.Errorf("backup: folder %q is inside the disk pool %q", s.Root, p)
		}
	}
	if s.StateDir != "" && filepath.Clean(s.StateDir) == s.Root {
		return nil, fmt.Errorf("backup: folder %q is the state directory", s.Root)
	}
	probe := s.Probe
	if probe == nil {
		probe = gatherEvidence
	}
	place := Place(probe(s.Root), sourceDevs(probe, s.Pools, s.StateDir))
	if s.BuiltIn {
		place.NonLocal = false
	} else if place.NonLocal {
		return nil, ErrNonLocalFolder
	}
	f := &Folder{root: s.Root, dev: s.Dev, place: place, fsync: syncDir, reserve: defaultReserve, checkEvery: checkEvery}
	f.space = func() (int64, int64, error) {
		free, total, err := storage.FreeSpace(f.root)
		return int64(free), int64(total), err //nolint:gosec // disk sizes fit in int64
	}
	return f, nil
}

// sourceDevs returns the st_dev of every disk the subject lives on. If any
// of them cannot be read it returns none, which Place treats as "no proof
// the folder is elsewhere".
func sourceDevs(probe func(string) Evidence, dirs []string, stateDir string) []uint64 {
	if stateDir != "" {
		dirs = append(dirs[:len(dirs):len(dirs)], stateDir)
	}
	var devs []uint64
	for _, d := range dirs {
		e := probe(d)
		if e.Dev == 0 {
			return nil
		}
		devs = append(devs, e.Dev)
	}
	return devs
}

// open returns a handle on the folder confined to it, after checking the
// disk behind it is the one that was saved. The device is read from the
// opened handle, not the path, so what is checked is what is then used.
func (f *Folder) open(ctx context.Context) (*os.Root, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r, err := os.OpenRoot(f.root)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnreachable, err)
	}
	st, err := r.Stat(".")
	if err == nil {
		var dev uint64
		if dev, err = devOf(st); err == nil && dev != f.dev {
			err = ErrNotMounted
		}
	}
	if err != nil {
		_ = r.Close() //nolint:errcheck // already failing
		return nil, err
	}
	return r, nil
}

// low returns ErrBelowReserve when free space is under the reserve.
func (f *Folder) low() error {
	free, total, err := f.space()
	if err != nil {
		return err
	}
	if free < f.reserve(total) {
		return fmt.Errorf("%w: %d bytes free", ErrBelowReserve, free)
	}
	return nil
}

// guardReader re-checks free space every `every` bytes, so a disk that fills
// while a large file is being written stops the copy instead of ending it.
type guardReader struct {
	r     io.Reader
	f     *Folder
	every int64
	since int64
}

func (g *guardReader) Read(p []byte) (int, error) {
	n, err := g.r.Read(p)
	g.since += int64(n)
	if g.since >= g.every {
		g.since = 0
		if lerr := g.f.low(); lerr != nil {
			return n, lerr
		}
	}
	return n, err
}

// prepare creates the staging directory and, on first use, the README.
func prepare(r *os.Root) error {
	if err := r.MkdirAll(stagingDir, storage.DirMode); err != nil {
		return err
	}
	if err := r.MkdirAll("nanocloud", storage.DirMode); err != nil {
		return err
	}
	w, err := r.OpenFile("nanocloud/README.txt", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err = io.WriteString(w, folderREADME); err != nil {
		_ = w.Close()                        //nolint:errcheck // already failing
		_ = r.Remove("nanocloud/README.txt") //nolint:errcheck // a partial README is worse than none
		return err
	}
	return w.Close()
}

// syncDir makes a rename into dir durable.
func syncDir(r *os.Root, dir string) error {
	d, err := r.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close() //nolint:errcheck // read-only handle
	return d.Sync()
}

// Put implements Destination. The data is written under .staging and renamed
// to its name only once the stream has ended cleanly, so a crash, a short
// read or a full disk leaves no file that looks finished.
func (f *Folder) Put(ctx context.Context, key ObjectKey, rd io.Reader) (written int64, err error) {
	path, err := key.Path()
	if err != nil {
		return 0, err
	}
	r, err := f.open(ctx)
	if err != nil {
		return 0, err
	}
	defer r.Close() //nolint:errcheck // the handle is only a directory
	if err = prepare(r); err != nil {
		return 0, err
	}
	// Refusing here, before a byte is written, is what keeps a job that can
	// never fit from filling the disk just to be rolled back.
	if err = f.low(); err != nil {
		return 0, err
	}

	var rnd [8]byte
	if _, err = rand.Read(rnd[:]); err != nil {
		return 0, err
	}
	// The box prefix lets Sweep tell this box's leftovers from another's on a
	// shared folder.
	tmp := stagingDir + "/" + strings.Split(path, "/")[1] + "." + hex.EncodeToString(rnd[:])
	w, err := r.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return 0, err
	}
	published := false
	defer func() {
		if !published {
			_ = w.Close()     //nolint:errcheck // already failing
			_ = r.Remove(tmp) //nolint:errcheck // nothing more to do if it stays
		}
	}()

	src := &guardReader{r: ctxReader{ctx, rd}, f: f, every: f.checkEvery}
	if written, err = io.Copy(w, src); err != nil {
		return written, err
	}
	if err = w.Sync(); err != nil {
		return written, err
	}
	if err = w.Close(); err != nil {
		return written, err
	}
	dir := filepath.ToSlash(filepath.Dir(path))
	if err = r.MkdirAll(dir, storage.DirMode); err != nil {
		return written, err
	}
	// Last look before publishing: a cancelled job must not appear complete.
	if err = ctx.Err(); err != nil {
		return written, err
	}
	if err = r.Rename(tmp, path); err != nil {
		return written, err
	}
	published = true
	// The rename is atomic but a power cut can still undo it, and so can it
	// undo a directory MkdirAll just made, which is an entry in its parent.
	if err = f.syncUp(r, dir); err != nil {
		// The object is already visible. Taking it back is the only way a Put
		// that reports failure leaves things as they were; a manifest left here
		// would read as a finished backup.
		return written, errors.Join(err, r.Remove(path))
	}
	return written, nil
}

// syncUp syncs dir and every directory above it, up to the root.
func (f *Folder) syncUp(r *os.Root, dir string) error {
	for {
		if err := f.fsync(r, dir); err != nil {
			return err
		}
		if dir == "." {
			return nil
		}
		dir = filepath.Dir(dir)
	}
}

// Get implements Destination. It refuses to open a symlink or anything that
// is not a regular file.
func (f *Folder) Get(ctx context.Context, key ObjectKey) (io.ReadCloser, error) {
	path, err := key.Path()
	if err != nil {
		return nil, err
	}
	r, err := f.open(ctx)
	if err != nil {
		return nil, err
	}
	defer r.Close() //nolint:errcheck // the handle is only a directory
	// O_NONBLOCK keeps open(2) on a planted FIFO from waiting for a writer; the
	// Stat below then refuses it. Regular files ignore the flag.
	file, err := r.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if missing(err) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	// A planted device or FIFO would block or misbehave under io.Copy.
	if st, err := file.Stat(); err != nil || !st.Mode().IsRegular() {
		_ = file.Close() //nolint:errcheck // already failing
		if err == nil {
			err = fmt.Errorf("backup: %s is not a regular file", path)
		}
		return nil, err
	}
	return file, nil
}

// missing reports whether err means the path is not there. A file where a
// directory should be counts: nothing can be below it.
func missing(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// List implements Destination. Only regular files whose names ParseKey
// accepts are returned: a link, a directory or any other name was put there
// by someone, not by us.
func (f *Folder) List(ctx context.Context, prefix ObjectPrefix) ([]Object, error) {
	pre, err := prefix.Path()
	if err != nil {
		return nil, err
	}
	r, err := f.open(ctx)
	if err != nil {
		return nil, err
	}
	defer r.Close() //nolint:errcheck // the handle is only a directory

	limit := f.maxList
	if limit <= 0 {
		limit = maxListed
	}
	start := strings.TrimSuffix(pre, "/")
	var out []Object
	truncated := false
	err = fs.WalkDir(r.FS(), start, func(p string, d fs.DirEntry, werr error) error {
		// A share with a great many files, or one that hangs, must not outlast
		// the caller's deadline.
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		if werr != nil {
			if p == start && missing(werr) {
				return fs.SkipAll
			}
			if p == start {
				return werr
			}
			return nil // an unreadable subtree is not a reason to list nothing
		}
		if d.IsDir() {
			// A key has six parts, so nothing below its fifth separator is one.
			if strings.Count(p, "/") >= 5 {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		k, kerr := ParseKey(p)
		if kerr != nil {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			return nil
		}
		if len(out) == limit {
			truncated = true
			return fs.SkipAll
		}
		out = append(out, Object{Key: k, Size: info.Size()})
		return nil
	})
	if err != nil {
		return nil, err
	}
	// Directory order is by component, which differs from string order when a
	// name holds "-" or "."; MemDestination sorts whole paths.
	sort.Slice(out, func(i, j int) bool { return out[i].Key.s < out[j].Key.s })
	if truncated {
		return out, ErrTruncated
	}
	return out, nil
}

// Delete implements Destination.
func (f *Folder) Delete(ctx context.Context, key ObjectKey) error {
	path, err := key.Path()
	if err != nil {
		return err
	}
	r, err := f.open(ctx)
	if err != nil {
		return err
	}
	defer r.Close() //nolint:errcheck // the handle is only a directory
	if err = r.Remove(path); err != nil && !missing(err) {
		return err
	}
	// The last file out takes its folder with it: an empty backup folder is
	// indistinguishable from one a job died in. Remove refuses a folder that
	// still holds something, which is the case to leave alone.
	_ = r.Remove(filepath.ToSlash(filepath.Dir(path)))
	return nil
}

// Space implements Destination.
func (f *Folder) Space(ctx context.Context) (free, total int64, known bool, err error) {
	r, err := f.open(ctx)
	if err != nil {
		return 0, 0, false, err
	}
	_ = r.Close() //nolint:errcheck // only the mount check was wanted
	free, total, err = f.space()
	return free, total, err == nil, err
}

// Locate implements Destination.
func (f *Folder) Locate() Placement { return f.place }

// Sweep removes what a dead job of this box left behind: its staging files,
// and backup folders that never got a manifest.json. It returns how many it
// removed. Call it only when no job is running, such as at startup, since a
// live job's folder has no manifest yet either. Other boxes sharing the
// folder are left alone.
func (f *Folder) Sweep(ctx context.Context, box string) (int, error) {
	if !boxPattern.MatchString(box) {
		return 0, fmt.Errorf("backup: invalid box id %q", box)
	}
	r, err := f.open(ctx)
	if err != nil {
		return 0, err
	}
	defer r.Close() //nolint:errcheck // the handle is only a directory
	fsys := r.FS()
	n := 0

	staged, err := fs.ReadDir(fsys, stagingDir)
	if err != nil && !missing(err) {
		return n, err
	}
	for _, e := range staged {
		if !strings.HasPrefix(e.Name(), box+".") {
			continue
		}
		if err = r.RemoveAll(stagingDir + "/" + e.Name()); err != nil {
			return n, err
		}
		n++
	}

	// <box>/<kind>/<name> holds the backup folders; anything shallower is walked.
	var sweep func(dir string) error
	sweep = func(dir string) error {
		es, err := fs.ReadDir(fsys, dir)
		if err != nil {
			if missing(err) {
				return nil
			}
			return err
		}
		for _, e := range es {
			if !e.IsDir() { // false for a link, which is never followed
				continue
			}
			p := dir + "/" + e.Name()
			if strings.Count(dir, "/") < 3 {
				if err := sweep(p); err != nil {
					return err
				}
				continue
			}
			if !ValidID(e.Name()) {
				continue
			}
			if st, err := r.Lstat(p + "/manifest.json"); err == nil && st.Mode().IsRegular() {
				continue
			}
			if err := r.RemoveAll(p); err != nil {
				return err
			}
			n++
		}
		return ctx.Err()
	}
	return n, sweep("nanocloud/" + box)
}
