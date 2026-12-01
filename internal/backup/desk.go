//go:build !windows

package backup

import (
	"context"
	"crypto/ed25519"
	"errors"
	"sort"
	"strings"
	"time"
)

// MaxListed is the most backups one listing reads, newest first. A listing
// reads three files per backup from a destination that may belong to someone
// else, so it must stop somewhere.
const MaxListed = 200

// DefaultListTimeout bounds one request that reads destinations.
const DefaultListTimeout = 20 * time.Second

// VMUnavailable is what a request to back up a VM is told until VMs can be.
const VMUnavailable = "VM backups are not available in this version yet."

// ErrBackupUnknown means no destination holds a finished backup with that id.
var ErrBackupUnknown = errors.New("backup: no backup has that id")

// Sentences for a backup that cannot be vouched for. They are fixed text: what
// is wrong with it was written by whoever can write to the destination.
const (
	untrustedText = "This backup's record isn't signed by this box, or was changed after it was written. Nano Cloud won't restore it."
	tooNewText    = "This backup was made by a newer Nano Cloud. This version won't restore it."
)

// DeskConfig is what a Desk needs.
type DeskConfig struct {
	Catalog *Catalog
	Runner  *Runner
	// ListTimeout replaces DefaultListTimeout.
	ListTimeout time.Duration
}

// Desk is what the HTTP routes ask of backups: the destinations, and the
// backups in them read the way a restore would trust them, and the runner's
// queue. Everything it reads from a destination is bounded.
type Desk struct {
	*Catalog
	r       *Runner
	timeout time.Duration
}

// NewDesk returns a Desk over a catalog and the runner that shares its store.
func NewDesk(cfg DeskConfig) (*Desk, error) {
	if cfg.Catalog == nil || cfg.Runner == nil {
		return nil, errors.New("backup: a desk needs a catalog and a runner")
	}
	if cfg.ListTimeout <= 0 {
		cfg.ListTimeout = DefaultListTimeout
	}
	return &Desk{Catalog: cfg.Catalog, r: cfg.Runner, timeout: cfg.ListTimeout}, nil
}

// BackupView is one backup as the API shows it. Everything but ID, Destination
// and Problem comes from a manifest this box signed; an untrusted backup shows
// nothing else, since the rest is whatever someone put there.
type BackupView struct {
	ID          string `json:"id"`
	Destination string `json:"destination"`
	Trusted     bool   `json:"trusted"`
	// Problem is why it is not trusted.
	Problem string `json:"problem,omitempty"`
	// Good is whether retention counts it: trusted, and its test restore
	// passed or could not run. One never test-restored is not good.
	Good         bool    `json:"good"`
	StartedUnix  int64   `json:"started_unix,omitempty"`
	FinishedUnix int64   `json:"finished_unix,omitempty"`
	Trigger      string  `json:"trigger,omitempty"`
	Bytes        int64   `json:"bytes,omitempty"`
	Counts       *Counts `json:"counts,omitempty"`
	Includes     string  `json:"includes,omitempty"`
	Excludes     string  `json:"excludes,omitempty"`
	Verify       *Verify `json:"verify,omitempty"`
}

// BackupList is every backup of one subject that the destinations hold.
type BackupList struct {
	Backups []BackupView `json:"backups"`
	// Truncated is true when there were more than MaxListed.
	Truncated bool `json:"truncated"`
	// Unreachable names the destinations that could not be read.
	Unreachable []string `json:"unreachable"`
	// Replace says what replacing the live database does: ReplaceSwap keeps
	// the old one until the new is ready, ReplaceWindow leaves none for as long
	// as the restore runs. Empty when the subject cannot be replaced.
	Replace string `json:"replace"`
	// Undo is what the last restore left to take it back, if anything.
	Undo *UndoRecord `json:"undo"`
}

// SubjectRef names a subject the caller knows exists.
type SubjectRef struct{ Kind, Name string }

// SubjectView is one subject's backup state.
type SubjectView struct {
	Kind   string      `json:"kind"`
	Name   string      `json:"name"`
	Policy *PolicyView `json:"policy"`
	Health Health      `json:"health"`
	StatusRecord
	LastGood *BackupView `json:"last_good"`
	// Held is what each destination holds of it, by destination name.
	Held map[string]Held `json:"held"`
	// Busy is true while a job is queued, running or waiting to retry; Job is
	// the one queued or running.
	Busy bool `json:"busy"`
	Job  *Job `json:"job"`
}

// Summary is what a service's own listing says about its backups.
type Summary struct {
	State      Health `json:"state"`
	LastOKUnix int64  `json:"last_ok_unix"`
	// Level is the protection level of the destination its backups go to:
	// the schedule's, or This disk when there is none.
	Level int `json:"level"`
}

func (d *Desk) bound(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, d.timeout)
}

// publicKey is this box's signing key's public half, read without creating
// the key: with none, nothing can have been signed here and every backup is
// untrusted.
func publicKey(st State) ed25519.PublicKey {
	if k, err := keyOrErr(st.Keys[signingKeyName]); err == nil {
		return k.Public().(ed25519.PublicKey)
	}
	return nil
}

// destinations returns the usable ones in name order.
func (d *Desk) destinations() ([]string, map[string]Destination) {
	m := d.Usable()
	names := make([]string, 0, len(m))
	for n := range m {
		names = append(names, n)
	}
	sort.Strings(names)
	return names, m
}

// view reads one backup from one destination. ErrNotFound means it has no
// manifest there; any other failure to vouch for it is a view with a Problem,
// except a cancelled context, which is returned.
func (d *Desk) view(ctx context.Context, dest Destination, destName string, st State, red *Redactor, kind, name, id string) (BackupView, error) {
	v := BackupView{ID: id, Destination: destName}
	box := d.cfg.Store.BoxID()
	m, err := readSigned(ctx, dest, publicKey(st), box, kind, name, id)
	switch {
	case ctx.Err() != nil:
		return v, ctx.Err()
	case errors.Is(err, ErrNotFound):
		return v, err
	case errors.Is(err, ErrFormatTooNew):
		v.Problem = tooNewText
		return v, nil
	case err != nil:
		v.Problem = untrustedText
		return v, nil
	}
	v.Trusted = true
	v.StartedUnix, v.FinishedUnix, v.Trigger = m.StartedUnix, m.FinishedUnix, m.Trigger
	v.Counts, v.Includes, v.Excludes = m.Counts, m.Includes, m.Excludes
	for _, f := range m.Files {
		v.Bytes += f.Bytes
	}
	ver, err := ReadVerify(ctx, dest, box, kind, name, id)
	if ctx.Err() != nil {
		return v, ctx.Err()
	}
	if err == nil {
		// verify.json is not signed, so its words are cleaned like a guest's.
		ver.Reason = cleanText(red, ver.Reason)
		v.Verify, v.Good = &ver, ver.Good()
	}
	return v, nil
}

// Redact is s without any secret this box holds, for the HTTP layer's log
// lines. When the store cannot be read it still removes what has the shape of
// a URL credential.
func (d *Desk) Redact(s string) string {
	red := NewRedactor()
	if st, err := d.cfg.Store.Load(); err == nil {
		red.Seed(st)
	}
	return red.String(s)
}

func (d *Desk) redactor(st State) *Redactor {
	red := NewRedactor()
	red.Seed(st)
	return red
}

// BackupsOf lists the finished backups of a subject, newest first, in every
// destination that can be read. It works for a subject that no longer exists.
func (d *Desk) BackupsOf(ctx context.Context, kind, name string) (BackupList, error) {
	out := BackupList{Backups: []BackupView{}, Unreachable: []string{}}
	if err := CheckName(kind, name); err != nil {
		return out, err
	}
	ctx, cancel := d.bound(ctx)
	defer cancel()
	st, err := d.cfg.Store.Load()
	if err != nil {
		return out, err
	}
	prefix, err := NewPrefix(d.cfg.Store.BoxID(), kind, name)
	if err != nil {
		return out, err
	}

	type held struct{ dest, id string }
	var all []held
	names, dests := d.destinations()
	for _, n := range names {
		objs, lerr := dests[n].List(ctx, prefix)
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		if errors.Is(lerr, ErrTruncated) {
			// Readable, only long: what was read is shown, and it is said there is more.
			out.Truncated = true
		} else if lerr != nil {
			out.Unreachable = append(out.Unreachable, n)
			continue
		}
		for _, o := range objs {
			if p, perr := o.Key.Path(); perr == nil && strings.HasSuffix(p, "/manifest.json") {
				all = append(all, held{n, strings.Split(p, "/")[4]})
			}
		}
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].id != all[j].id {
			return all[i].id > all[j].id
		}
		return all[i].dest < all[j].dest
	})
	if len(all) > MaxListed {
		all, out.Truncated = all[:MaxListed], true
	}
	if rp := d.r.cfg.Replacer; kind == "service" && rp != nil {
		if swaps, serr := rp.Swaps(name); serr == nil {
			out.Replace = ReplaceWindow
			if swaps {
				out.Replace = ReplaceSwap
			}
		}
	}
	if rec, ok := st.Undo[kind+"/"+name]; ok {
		out.Undo = &rec
	}
	red := d.redactor(st)
	for _, h := range all {
		v, verr := d.view(ctx, dests[h.dest], h.dest, st, red, kind, name, h.id)
		if errors.Is(verr, ErrNotFound) {
			continue // deleted since it was listed
		}
		if verr != nil {
			return out, verr
		}
		out.Backups = append(out.Backups, v)
	}
	return out, nil
}

// lastGood finds backup id of a subject, trying the schedule's destination first.
func (d *Desk) lastGood(ctx context.Context, st State, red *Redactor, kind, name, id string, names []string, dests map[string]Destination) *BackupView {
	if p, ok := st.Policies[kind+"/"+name]; ok {
		names = append([]string{p.Destination}, names...)
	}
	for _, n := range names {
		dest, ok := dests[n]
		if !ok {
			continue
		}
		if v, err := d.view(ctx, dest, n, st, red, kind, name, id); err == nil {
			return &v
		}
	}
	return nil
}

// Subjects reports every subject: the ones the caller knows, those with a
// schedule or a status, and those whose backups a destination holds although
// nothing else remembers them.
func (d *Desk) Subjects(ctx context.Context, known []SubjectRef) ([]SubjectView, error) {
	ctx, cancel := d.bound(ctx)
	defer cancel()
	st, err := d.cfg.Store.Load()
	if err != nil {
		return nil, err
	}
	set := map[string]SubjectRef{}
	add := func(kind, name string) {
		if CheckName(kind, name) == nil {
			set[kind+"/"+name] = SubjectRef{kind, name}
		}
	}
	for _, k := range known {
		add(k.Kind, k.Name)
	}
	for key := range st.Policies {
		kind, name, _ := strings.Cut(key, "/")
		add(kind, name)
	}
	for key := range st.Status {
		kind, name, _ := strings.Cut(key, "/")
		add(kind, name)
	}
	held := map[string]map[string]Held{}
	whole, err := NewPrefix(d.cfg.Store.BoxID(), "", "")
	if err != nil {
		return nil, err
	}
	names, dests := d.destinations()
	for _, n := range names {
		objs, lerr := dests[n].List(ctx, whole)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if lerr != nil {
			continue
		}
		for _, o := range objs {
			p, perr := o.Key.Path()
			if perr != nil {
				continue
			}
			parts := strings.Split(p, "/")
			key := parts[2] + "/" + parts[3]
			if held[key] == nil {
				held[key] = map[string]Held{}
			}
			h := held[key][n]
			h.Bytes += o.Size
			// Only a finished backup makes a subject: a stray file of a
			// destination test or a dead job is not one, though it takes room.
			if strings.HasSuffix(p, "/manifest.json") {
				add(parts[2], parts[3])
				h.Backups++
				if at, ok := idTime(parts[4]); ok && (h.OldestUnix == 0 || at.Unix() < h.OldestUnix) {
					h.OldestUnix = at.Unix()
				}
			}
			held[key][n] = h
		}
	}

	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	jobs := d.r.Jobs()
	red := d.redactor(st)
	now := d.cfg.Now()
	out := make([]SubjectView, 0, len(keys))
	for _, key := range keys {
		ref := set[key]
		// One unreadable record must not blank the whole overview.
		rec, _ := StatusOf(st, ref.Kind, ref.Name) //nolint:errcheck // a zero record reads as "no backups yet"
		v := SubjectView{Kind: ref.Kind, Name: ref.Name, StatusRecord: rec, Held: held[key]}
		if v.Held == nil {
			v.Held = map[string]Held{}
		}
		every := ""
		if p, ok := st.Policies[key]; ok {
			pv := policyView(key, p)
			v.Policy, every = &pv, p.When.Every
		}
		v.Health = rec.Health(every, now)
		if rec.LastOKID != "" {
			v.LastGood = d.lastGood(ctx, st, red, ref.Kind, ref.Name, rec.LastOKID, names, dests)
		}
		v.Busy = d.r.Busy(ref.Kind, ref.Name)
		for _, j := range jobs {
			if j.Kind == ref.Kind && j.Subject == ref.Name && (j.State == JobQueued || j.State == JobRunning) {
				j := j
				if v.Job == nil || j.State == JobRunning {
					v.Job = &j
				}
			}
		}
		out = append(out, v)
	}
	return out, nil
}

// Summaries gives each subject's one-line state, from one read of the store.
func (d *Desk) Summaries(subjects []SubjectRef) (map[string]Summary, error) {
	st, err := d.cfg.Store.Load()
	if err != nil {
		return nil, err
	}
	now := d.cfg.Now()
	out := make(map[string]Summary, len(subjects))
	for _, s := range subjects {
		key := s.Kind + "/" + s.Name
		rec, _ := StatusOf(st, s.Kind, s.Name) //nolint:errcheck // a zero record reads as "no backups yet"
		every, dest := "", ThisDisk
		if p, ok := st.Policies[key]; ok {
			every, dest = p.When.Every, p.Destination
		}
		sum := Summary{State: rec.Health(every, now), LastOKUnix: rec.LastOKUnix}
		if dst, gerr := d.Get(dest); gerr == nil {
			sum.Level = dst.Locate().Level
		}
		out[key] = sum
	}
	return out, nil
}

// BackupNow queues a backup for someone who asked. dest names where it goes;
// empty means the subject's schedule's destination, or This disk. It never
// waits for the job and never queues a second for a subject that has one.
func (d *Desk) BackupNow(ctx context.Context, kind, name, dest string) (string, error) {
	if err := CheckName(kind, name); err != nil {
		return "", err
	}
	if kind == "vm" {
		return "", PolicyRefused{Reason: VMUnavailable}
	}
	dst, dest, err := d.pick(ctx, kind, name, dest)
	if err != nil {
		return "", err
	}
	return d.r.Submit(Request{Kind: kind, Subject: name, Trigger: TriggerManual, Dest: dst, DestName: dest, IfIdle: true})
}

// pick resolves the destination a manual job uses and proves it can be used.
func (d *Desk) pick(ctx context.Context, kind, name, dest string) (Destination, string, error) {
	if dest == "" {
		dest = ThisDisk
		st, err := d.cfg.Store.Load()
		if err != nil {
			return nil, "", err
		}
		if p, ok := st.Policies[kind+"/"+name]; ok {
			dest = p.Destination
		}
	}
	dst, err := d.Get(dest)
	if err != nil {
		return nil, "", err
	}
	if _, _, _, err = dst.Space(ctx); err != nil {
		return nil, "", FolderRefused{Reason: problemText(err)}
	}
	return dst, dest, nil
}

// Verify queues a test restore of one finished backup, wherever it is held.
func (d *Desk) Verify(ctx context.Context, kind, name, id string) (string, error) {
	if err := CheckName(kind, name); err != nil {
		return "", err
	}
	if kind == "vm" {
		return "", PolicyRefused{Reason: VMUnavailable}
	}
	if !ValidID(id) {
		return "", errors.New("backup: not a backup id")
	}
	ctx, cancel := d.bound(ctx)
	defer cancel()
	names, dests := d.destinations()
	for _, n := range names {
		ok, err := Complete(ctx, dests[n], d.cfg.Store.BoxID(), kind, name, id)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if err == nil && ok {
			return d.r.Submit(Request{Kind: kind, Subject: name, Trigger: TriggerManual, VerifyID: id,
				Dest: dests[n], DestName: n, IfIdle: true})
		}
	}
	return "", ErrBackupUnknown
}

// Jobs returns the jobs the runner still knows, oldest first.
func (d *Desk) Jobs() []Job { return d.r.Jobs() }

// Cancel stops a queued or running job.
func (d *Desk) Cancel(id string) error { return d.r.Cancel(id) }
