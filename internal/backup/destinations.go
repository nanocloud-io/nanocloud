//go:build !windows

package backup

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"time"
)

// ThisDisk names the destination that is always there: a folder inside the
// state directory, the one place the systemd unit may write.
const ThisDisk = "this-disk"

// TypeFolder is the only kind of destination a user can add.
const TypeFolder = "folder"

// NonLocalMessage is what a user is told when a folder is refused for needing
// encryption, which this version cannot do.
const NonLocalMessage = "This disk can be carried away or is shared over the network, so its backups must be encrypted. Nano Cloud can't encrypt backups yet in this version."

var (
	// ErrDestExists means the name, or the folder, is already a destination.
	ErrDestExists = errors.New("backup: that destination already exists")
	// ErrDestUnknown means no destination has that name.
	ErrDestUnknown = errors.New("backup: no destination has that name")
	// ErrDestBuiltIn means the request would change This disk, which is fixed.
	ErrDestBuiltIn = errors.New("backup: This disk is always there and cannot be changed or removed")

	destNamePattern = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,30}[a-z0-9])?$`)

	// credentialFields lists, per destination type, the fields that hold a
	// credential. They live in State.Keys as "dest/<name>/<field>" and are
	// reported as set or not set, never read back. A folder has none; a type
	// that needs one adds it here.
	credentialFields = map[string][]string{TypeFolder: nil}
)

// FolderRefused says why a folder cannot be a destination, in words for the
// person who chose it.
type FolderRefused struct{ Reason string }

func (e FolderRefused) Error() string { return e.Reason }

// InUseError means policies still send their backups to a destination.
type InUseError struct {
	Name  string
	Users []string
}

func (e *InUseError) Error() string {
	return fmt.Sprintf("Used by %d schedules: %s. Move them first.", len(e.Users), strings.Join(e.Users, ", "))
}

// DestRecord is a destination as backups.json keeps it. This disk has one
// only once it has been tested.
type DestRecord struct {
	Type string `json:"type"`
	Path string `json:"path,omitempty"`
	// Dev is the folder's st_dev when it was saved, so a job can tell the disk
	// is still the one behind it.
	Dev  uint64      `json:"dev,omitempty"`
	Test *TestResult `json:"last_test,omitempty"`
}

// TestResult is what testing a destination found. A failed test is a result,
// not an error: the person is told plainly what is wrong.
type TestResult struct {
	OK         bool   `json:"ok"`
	Message    string `json:"message"`
	AtUnix     int64  `json:"at_unix"`
	Level      int    `json:"level"`
	LevelWord  string `json:"level_word"`
	NonLocal   bool   `json:"non_local"`
	FreeBytes  int64  `json:"free_bytes"`
	TotalBytes int64  `json:"total_bytes"`
	SpaceKnown bool   `json:"space_known"`
}

// DestinationView is one destination as the API shows it.
type DestinationView struct {
	Name       string `json:"name"`
	Type       string `json:"type"`
	Path       string `json:"path"`
	Level      int    `json:"level"`
	LevelWord  string `json:"level_word"`
	NonLocal   bool   `json:"non_local"`
	FreeBytes  int64  `json:"free_bytes"`
	TotalBytes int64  `json:"total_bytes"`
	// SpaceKnown is false where the destination cannot tell, and the two
	// byte counts are then zero.
	SpaceKnown bool `json:"space_known"`
	// Problem is why the destination cannot be used right now, if it cannot.
	Problem string `json:"problem,omitempty"`
	// UsedBy names the subjects whose policy sends backups here.
	UsedBy []string `json:"used_by"`
	// Secrets maps each credential field to "set" or "not set". The value is
	// never in it.
	Secrets  map[string]string `json:"secrets"`
	LastTest *TestResult       `json:"last_test,omitempty"`
}

// CatalogConfig is what a Catalog needs.
type CatalogConfig struct {
	Store *Store
	// ThisDisk is the built-in destination and ThisDiskPath the folder behind it.
	ThisDisk     Destination
	ThisDiskPath string
	// Pools returns the VM disk pools as they are now, since they can be
	// changed while the daemon runs; nil means none.
	Pools    func() []string
	StateDir string
	// Probe and Reserve are passed to every folder; see FolderSpec.
	Probe   func(dir string) Evidence
	Reserve func(total int64) int64
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// Catalog knows the destinations backups can go to: This disk, and the
// folders a person added. It keeps nothing in memory, so what it says is
// always what backups.json says.
type Catalog struct{ cfg CatalogConfig }

// NewCatalog returns a Catalog.
func NewCatalog(cfg CatalogConfig) (*Catalog, error) {
	if cfg.Store == nil || cfg.ThisDisk == nil {
		return nil, errors.New("backup: a catalog needs a store and This disk")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Catalog{cfg: cfg}, nil
}

// CheckDestName reports whether name may be given to a destination.
func CheckDestName(name string) error {
	if !destNamePattern.MatchString(name) {
		return errors.New("a destination name is lowercase letters, digits and '-', starting with a letter, up to 32 long")
	}
	return nil
}

func (c *Catalog) build(rec DestRecord) (*Folder, error) {
	if rec.Type != TypeFolder {
		return nil, fmt.Errorf("backup: unknown destination type %q", rec.Type)
	}
	var pools []string
	if c.cfg.Pools != nil {
		pools = c.cfg.Pools()
	}
	f, err := NewFolder(FolderSpec{Root: rec.Path, Dev: rec.Dev, Pools: pools, StateDir: c.cfg.StateDir, Probe: c.cfg.Probe})
	if errors.Is(err, ErrNonLocalFolder) {
		return nil, err
	}
	if err != nil {
		return nil, FolderRefused{Reason: strings.TrimPrefix(err.Error(), "backup: ")}
	}
	if c.cfg.Reserve != nil {
		f.reserve = c.cfg.Reserve
	}
	return f, nil
}

// Get returns the destination called name, built from what is saved now.
func (c *Catalog) Get(name string) (Destination, error) {
	if name == ThisDisk {
		return c.cfg.ThisDisk, nil
	}
	st, err := c.cfg.Store.Load()
	if err != nil {
		return nil, err
	}
	rec, ok := st.Destinations[name]
	if !ok {
		return nil, ErrDestUnknown
	}
	return c.build(rec)
}

// Usable returns every destination that can be built right now, by name.
// One that cannot, such as a folder that has since become non-local, is left
// out, so recovery does not sweep a disk it cannot vouch for.
func (c *Catalog) Usable() map[string]Destination {
	out := map[string]Destination{ThisDisk: c.cfg.ThisDisk}
	st, err := c.cfg.Store.Load()
	if err != nil {
		return out
	}
	for name, rec := range st.Destinations {
		if f, err := c.build(rec); err == nil && name != ThisDisk {
			out[name] = f
		}
	}
	return out
}

// usedBy names the subjects whose policy writes to dest.
func usedBy(st State, dest string) []string {
	users := []string{}
	for key, raw := range st.Policies {
		var p Policy
		if json.Unmarshal(raw, &p) == nil && p.Destination == dest {
			_, name, _ := strings.Cut(key, "/")
			users = append(users, name)
		}
	}
	sort.Strings(users)
	return users
}

// List returns This disk first, then the folders by name.
func (c *Catalog) List(ctx context.Context) ([]DestinationView, error) {
	st, err := c.cfg.Store.Load()
	if err != nil {
		return nil, err
	}
	names := []string{}
	for n := range st.Destinations {
		if n != ThisDisk {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	out := make([]DestinationView, 0, len(names)+1)
	for _, n := range append([]string{ThisDisk}, names...) {
		out = append(out, c.view(ctx, st, n))
	}
	return out, nil
}

func (c *Catalog) view(ctx context.Context, st State, name string) DestinationView {
	rec := st.Destinations[name]
	v := DestinationView{Name: name, Type: rec.Type, Path: rec.Path, LastTest: rec.Test,
		UsedBy: usedBy(st, name), Secrets: map[string]string{}}
	var d Destination
	if name == ThisDisk {
		v.Type, v.Path, d = ThisDisk, c.cfg.ThisDiskPath, c.cfg.ThisDisk
	} else if f, err := c.build(rec); err != nil {
		v.Problem = problemText(err)
	} else {
		d = f
	}
	for _, field := range credentialFields[v.Type] {
		v.Secrets[field] = "not set"
		if len(st.Keys["dest/"+name+"/"+field]) > 0 {
			v.Secrets[field] = "set"
		}
	}
	if d == nil {
		return v
	}
	p := d.Locate()
	v.Level, v.NonLocal = p.Level, p.NonLocal
	v.LevelWord, _ = LevelWord(p.Level)
	free, total, known, err := d.Space(ctx)
	if err != nil {
		v.Problem = problemText(err)
	}
	if known {
		v.FreeBytes, v.TotalBytes, v.SpaceKnown = free, total, true
	}
	return v
}

// SaveFolder adds the folder at path as destination name, or with create
// false moves an existing destination to path. Only the path is checked here;
// that the service may write there is the caller's test.
func (c *Catalog) SaveFolder(ctx context.Context, name, path string, create bool) (DestinationView, error) {
	if err := CheckDestName(name); err != nil {
		return DestinationView{}, err
	}
	if name == ThisDisk {
		if create {
			return DestinationView{}, fmt.Errorf("%w: %q is taken", ErrDestExists, name)
		}
		return DestinationView{}, ErrDestBuiltIn
	}
	dev, err := FolderDev(path)
	if err != nil {
		return DestinationView{}, FolderRefused{Reason: "that folder cannot be read: " + err.Error()}
	}
	rec := DestRecord{Type: TypeFolder, Path: path, Dev: dev}
	if _, err = c.build(rec); err != nil {
		return DestinationView{}, err
	}
	err = c.cfg.Store.Update(func(st *State) error {
		_, exists := st.Destinations[name]
		switch {
		case create && exists:
			return fmt.Errorf("%w: %q is taken", ErrDestExists, name)
		case !create && !exists:
			return ErrDestUnknown
		case path == c.cfg.ThisDiskPath:
			return fmt.Errorf("%w: that folder is %s", ErrDestExists, ThisDisk)
		}
		for other, o := range st.Destinations {
			if other != name && o.Path == path {
				return fmt.Errorf("%w: %q already uses that folder", ErrDestExists, other)
			}
		}
		if st.Destinations == nil {
			st.Destinations = map[string]DestRecord{}
		}
		st.Destinations[name] = rec
		return nil
	})
	if err != nil {
		return DestinationView{}, err
	}
	st, err := c.cfg.Store.Load()
	if err != nil {
		return DestinationView{}, err
	}
	return c.view(ctx, st, name), nil
}

// Remove forgets a destination. It never touches the backups in it, and it
// refuses while a policy still sends backups there.
func (c *Catalog) Remove(name string) error {
	if name == ThisDisk {
		return ErrDestBuiltIn
	}
	return c.cfg.Store.Update(func(st *State) error {
		if _, ok := st.Destinations[name]; !ok {
			return ErrDestUnknown
		}
		if users := usedBy(*st, name); len(users) > 0 {
			return &InUseError{Name: name, Users: users}
		}
		delete(st.Destinations, name)
		for k := range st.Keys {
			if strings.HasPrefix(k, "dest/"+name+"/") {
				delete(st.Keys, k)
			}
		}
		return nil
	})
}

// Test checks a saved destination and keeps the result for the list.
func (c *Catalog) Test(ctx context.Context, name string) (TestResult, error) {
	d, err := c.Get(name)
	var res TestResult
	switch {
	case errors.Is(err, ErrDestUnknown):
		return res, err
	case err != nil:
		res = failed(problemText(err), c.cfg.Now())
	default:
		res = RunTest(ctx, d, c.cfg.Store.BoxID(), c.cfg.Now())
	}
	err = c.cfg.Store.Update(func(st *State) error {
		rec, ok := st.Destinations[name]
		if !ok && name != ThisDisk {
			return nil // removed while it was being tested
		}
		if name == ThisDisk {
			rec.Type = ThisDisk
		}
		rec.Test = &res
		if st.Destinations == nil {
			st.Destinations = map[string]DestRecord{}
		}
		st.Destinations[name] = rec
		return nil
	})
	return res, err
}

// TestFolder checks a folder that is not saved. Nothing is kept.
func (c *Catalog) TestFolder(ctx context.Context, path string) (TestResult, error) {
	dev, err := FolderDev(path)
	if err != nil {
		return failed("That folder cannot be read: "+err.Error(), c.cfg.Now()), nil
	}
	f, err := c.build(DestRecord{Type: TypeFolder, Path: path, Dev: dev})
	if err != nil {
		return failed(problemText(err), c.cfg.Now()), nil
	}
	return RunTest(ctx, f, c.cfg.Store.BoxID(), c.cfg.Now()), nil
}

func failed(msg string, now time.Time) TestResult {
	return TestResult{Message: msg, AtUnix: now.Unix()}
}

// problemText turns a destination error into a sentence for the screen.
func problemText(err error) string {
	switch {
	case errors.Is(err, ErrNonLocalFolder):
		return NonLocalMessage
	case errors.Is(err, ErrNotMounted):
		return "The folder is there but the disk behind it isn't mounted. Nothing was written."
	case errors.Is(err, ErrBelowReserve):
		return "Not enough free space: Nano Cloud keeps 5 GB, or 5%, free for your VMs."
	}
	return strings.TrimPrefix(err.Error(), "backup: ")
}

// RunTest writes a small object under a throwaway key, reads it back and
// removes it, which is all a destination has to do for a backup to work.
func RunTest(ctx context.Context, d Destination, box string, now time.Time) (res TestResult) {
	res = failed("", now)
	p := d.Locate()
	res.Level, res.NonLocal = p.Level, p.NonLocal
	res.LevelWord, _ = LevelWord(p.Level)
	free, total, known, err := d.Space(ctx)
	if err != nil {
		res.Message = problemText(err)
		return res
	}
	res.FreeBytes, res.TotalBytes, res.SpaceKnown = free, total, known

	// A name no subject can have, and a file name no manifest uses, so a
	// leftover is never read as a backup.
	key, err := NewKey(box, "service", "nanocloud-test", NewID(now), "dump.sql.gz")
	if err != nil {
		res.Message = problemText(err)
		return res
	}
	probe := make([]byte, 1024)
	_, _ = rand.Read(probe) // never fails since Go 1.24
	if _, err = d.Put(ctx, key, bytes.NewReader(probe)); err != nil {
		res.Message = "Couldn't write a test file: " + problemText(err)
		return res
	}
	defer func() {
		if derr := d.Delete(ctx, key); derr != nil && res.OK {
			res.OK, res.Message = false, "Wrote a test file but couldn't remove it: "+problemText(derr)
		}
	}()
	r, err := d.Get(ctx, key)
	if err != nil {
		res.Message = "Wrote a test file but couldn't read it back: " + problemText(err)
		return res
	}
	defer r.Close() //nolint:errcheck // read-only handle
	got, err := io.ReadAll(r)
	if err != nil || !bytes.Equal(got, probe) {
		res.Message = "Wrote a test file but read back something else."
		return res
	}
	res.OK, res.Message = true, "Wrote, read back and removed a test file."
	return res
}
