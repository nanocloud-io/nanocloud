package backup

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"time"

	"github.com/nanocloud-io/nanocloud/internal/storage"
)

// ErrNotReplaced is wrapped by a Replacer's error when its script failed in a
// way that left the old database where it was, which only an engine that
// swaps the new one in can promise.
var ErrNotReplaced = errors.New("the database was not replaced")

// ErrCopyExists is wrapped by RestoreCopy's error when a database of that name
// already existed, so nothing was created and nothing may be dropped.
var ErrCopyExists = errors.New("a database with that name already exists")

// Replacer puts a dump in place of a service's live database. Like Restorer it
// is satisfied by the services manager.
type Replacer interface {
	// Restore replaces the live database with the dump on r. It does not
	// check the dump: the caller must have verified it, because a dump is
	// code the guest runs. A failure that provably left the old database
	// alone wraps ErrNotReplaced; ErrRestoredWithWarnings means it is in.
	Restore(ctx context.Context, service string, r io.Reader) error
	// Swaps says whether Restore builds the new database beside the old and
	// swaps them, so that a failure keeps the old one. Without a swap the
	// database is gone from the moment a restore starts until it ends.
	Swaps(service string) (bool, error)
}

// UndoRecord is what a restore leaves so it can be taken back: the backup it
// made of the database it replaced. It is written before the database is
// touched, and kept when the restore fails unless it is known to have changed
// nothing, because a restore with no swap that fails midway is mended by
// exactly this.
type UndoRecord struct {
	// BackupID is the before-restore backup, held in Destination.
	BackupID    string `json:"backup_id"`
	Destination string `json:"destination"`
	// RestoredID is the backup that was put in, and AtUnix when that began.
	RestoredID string `json:"restored_id"`
	AtUnix     int64  `json:"at_unix"`
}

// copyNamePattern is <database>_restored_<month and day>_<12 hex digits>. The
// suffix is random so that a name is, but for 48 bits of chance, one that does
// not exist, and a database name of up to MaxDatabaseName characters leaves the
// whole under the engines' 63-byte limit.
var copyNamePattern = regexp.MustCompile(`^([A-Za-z0-9_]{1,` + strconv.Itoa(MaxDatabaseName) + `})_restored_[0-9]{4}_[0-9a-f]{12}$`)

// NewCopyName names a copy of database db made at t.
func NewCopyName(db string, t time.Time) string {
	var b [6]byte
	_, _ = rand.Read(b[:]) // never fails since Go 1.24
	return fmt.Sprintf("%s_restored_%s_%s", db, t.Format("0102"), hex.EncodeToString(b[:]))
}

// ValidCopyName reports whether name could have been made by NewCopyName, so
// that a request to drop a database cannot name the live one.
func ValidCopyName(name string) bool { return copyNamePattern.MatchString(name) }

// checkKind refuses a backup of one kind of service for a service of another.
// The restore scripts belong to the service's recipe: run over a dump they do
// not understand they empty the database first and only then fail.
func checkKind(rs Restorer, service string, m Manifest) error {
	if m.Spec.ServiceSpec == nil {
		return errors.New("this backup's record is not one a restore can use")
	}
	have, err := rs.Recipe(service)
	if err != nil {
		return fmt.Errorf("couldn't tell what kind of service %s is, so nothing was changed: %w", service, err)
	}
	if want := m.Spec.Recipe; have != want {
		return fmt.Errorf("this backup is of a %s service; %s is a %s service", want, service, have)
	}
	return nil
}

// checkRestore refuses a restore request that could never be run.
func (r *Runner) checkRestore(req Request) error {
	switch {
	case req.RestoreID == "":
		return nil
	case req.VerifyID != "":
		return errors.New("backup: a job tests a backup or restores one, not both")
	case !ValidID(req.RestoreID):
		return fmt.Errorf("backup: %q is not a backup id", req.RestoreID)
	case req.Kind != "service":
		return errors.New("backup: there is no way to restore a " + req.Kind + " yet")
	case req.Mode == ModeCopy:
		if !ValidCopyName(req.CopyName) {
			return fmt.Errorf("backup: %q is not a name for a copy", req.CopyName)
		}
	case req.Mode == ModeReplace || req.Mode == ModeUndo:
		if r.cfg.Replacer == nil {
			return errors.New("backup: restoring over a database is not available")
		}
		if req.CopyName != "" {
			return errors.New("backup: only a copy has a name")
		}
	default:
		return fmt.Errorf("backup: unknown restore mode %q", req.Mode)
	}
	return nil
}

func (r *Runner) setNote(j *job, note string) {
	r.mu.Lock()
	j.Note = note
	r.mu.Unlock()
}

// runRestore puts one stored backup back. Nothing is touched until the
// manifest's signature is good and the dump has been copied into staging
// under its hash; from then on the staged bytes, not the destination's, are
// what is restored. It never starts or stops anything: the service keeps
// running, and an app connected to it is only disconnected by the swap.
func (r *Runner) runRestore(j *job) (err error) {
	ctx, d, id := j.ctx, j.req.Dest, j.req.RestoreID
	st, err := r.cfg.Store.Load()
	if err != nil {
		return err
	}
	r.red.Seed(st)
	pub, err := r.cfg.Store.PublicKey()
	if err != nil {
		return err
	}
	box := r.cfg.Store.BoxID()
	m, err := readSigned(ctx, d, pub, box, j.Kind, j.Subject, id)
	if err != nil {
		return err
	}
	if len(m.Files) != 1 || m.Spec.ServiceSpec == nil {
		return errors.New("this backup's record is not one a restore can use")
	}
	if err = checkKind(r.cfg.Restorer, j.Subject, m); err != nil {
		return err
	}
	file := m.Files[0]
	if file.Encrypted {
		return errors.New("an encrypted backup cannot be restored yet")
	}
	db := m.Spec.Params["database"]
	if j.Mode == ModeCopy {
		if sub := copyNamePattern.FindStringSubmatch(j.req.CopyName); sub == nil || sub[1] != db {
			return errors.New("that is not a name for a copy of this backup's database")
		}
	} else if v, verr := ReadVerify(ctx, d, box, j.Kind, j.Subject, id); verr == nil && v.Result == VerifyFailed {
		// A copy may still be opened to look at; replacing a live database with
		// a dump that already failed its test restore is not worth the risk.
		return errors.New("this backup failed its test restore, so it won't replace the live database. Open it as a copy instead")
	}
	key, err := NewKey(box, j.Kind, j.Subject, id, file.Name)
	if err != nil {
		return err
	}

	dir := filepath.Join(r.cfg.StagingDir, j.ID)
	if err = r.setInflight(j, StepRestore, r.cfg.Now(), dir); err != nil {
		return err
	}
	defer func() {
		cerr := os.RemoveAll(dir)
		if cerr == nil {
			cerr = r.clearInflight(j)
		}
		if cerr != nil {
			err = errors.Join(err, fmt.Errorf("cleanup failed: %w", cerr))
		}
	}()

	r.setStep(j, StepFetch)
	if err = os.MkdirAll(dir, storage.DirMode); err != nil {
		return err
	}
	staged := filepath.Join(dir, "dump.partial")
	guard, err := r.guardStaging(dir, file.Bytes)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(staged, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	guard.w = f
	serr := Stage(func() (io.ReadCloser, error) { return d.Get(ctx, key) }, progress{guard, j}, file)
	if err = errors.Join(serr, f.Close()); err != nil {
		return err
	}
	if err = r.checkRoom(j); err != nil {
		return err
	}
	if j.Mode == ModeCopy {
		return r.restoreCopy(j, staged)
	}
	return r.replace(j, staged)
}

// checkRoom refuses a restore the guest's disk cannot be shown to hold. A
// restore builds a whole database beside the live one, and a full disk would
// break the live one too.
func (r *Runner) checkRoom(j *job) error {
	free, need, err := r.cfg.Restorer.Free(j.ctx, j.Subject)
	switch {
	case j.ctx.Err() != nil:
		return j.ctx.Err()
	case err != nil:
		return fmt.Errorf("the VM's free space could not be checked, so nothing was changed: %w", err)
	case free < need:
		return fmt.Errorf("the VM has %s free and the restore needs ~%s, so nothing was changed", sizeText(free), sizeText(need))
	}
	return nil
}

// restoreCopy restores the staged dump into a new database beside the live one.
func (r *Runner) restoreCopy(j *job, staged string) error {
	in, err := os.Open(staged)
	if err != nil {
		return err
	}
	defer in.Close() //nolint:errcheck // read-only
	r.setStep(j, StepRestore)
	err = r.cfg.Restorer.RestoreCopy(j.ctx, j.Subject, j.req.CopyName, in)
	if errors.Is(err, ErrRestoredWithWarnings) {
		r.setNote(j, cleanText(r.red, err.Error()))
		return nil
	}
	if err != nil && !errors.Is(err, ErrCopyExists) {
		// A name that did not exist is the job's own, whatever is under it now.
		c, cancel := context.WithTimeout(context.WithoutCancel(j.ctx), cleanupTimeout)
		defer cancel()
		if derr := r.cfg.Restorer.DropCopy(c, j.Subject, j.req.CopyName); derr != nil {
			r.logf("backup: job %s: could not drop the copy: %v", j.ID, derr)
		}
	}
	return err
}

// replace backs up the live database, notes how to get it back, and only then
// puts the staged dump in its place.
func (r *Runner) replace(j *job, staged string) error {
	ctx := j.ctx
	r.setStep(j, StepBefore)
	b := &job{req: Request{Kind: j.Kind, Subject: j.Subject, Trigger: TriggerBeforeRestore, Dest: j.req.Dest, DestName: j.req.DestName}, ctx: ctx}
	b.ID, b.Kind, b.Subject, b.Trigger = newJobID(), j.Kind, j.Subject, TriggerBeforeRestore
	if err := r.runService(b); err != nil {
		return fmt.Errorf("couldn't back up the current database first, so nothing was replaced: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	key := j.Kind + "/" + j.Subject
	var prev UndoRecord
	var had bool
	err := r.cfg.Store.Update(func(st *State) error {
		if st.Undo == nil {
			st.Undo = make(map[string]UndoRecord)
		}
		prev, had = st.Undo[key]
		st.Undo[key] = UndoRecord{BackupID: b.BackupID, Destination: j.req.DestName,
			RestoredID: j.req.RestoreID, AtUnix: r.cfg.Now().Unix()}
		return nil
	})
	if err != nil {
		return fmt.Errorf("couldn't note how to undo the restore, so nothing was replaced: %w", err)
	}

	in, err := os.Open(staged)
	if err != nil {
		return err
	}
	defer in.Close() //nolint:errcheck // read-only
	r.setStep(j, StepRestore)
	// A script cut off between its statements leaves half a database where
	// there is no swap, so from here a cancel waits for it to end.
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.timeout())
	defer cancel()
	err = r.cfg.Replacer.Restore(sctx, j.Subject, in)
	switch {
	case err == nil:
	case errors.Is(err, ErrRestoredWithWarnings):
		r.setNote(j, cleanText(r.red, err.Error()))
	case errors.Is(err, ErrNotReplaced):
		// Nothing changed, so the way back from the restore before this one is
		// still the only one there is.
		if uerr := r.cfg.Store.Update(func(st *State) error {
			if had {
				st.Undo[key] = prev
			} else {
				delete(st.Undo, key)
			}
			return nil
		}); uerr != nil {
			r.logf("backup: job %s: could not put back the undo record: %v", j.ID, uerr)
		}
		return err
	default:
		return fmt.Errorf("%w. The database may have been changed: Undo restore puts back the copy taken just before", err)
	}
	return nil
}

// restoreOutcome announces a finished restore. It is not a night's backup, so
// it never touches the subject's status or schedules a retry.
func (r *Runner) restoreOutcome(s Job) {
	switch {
	case s.State == JobFailed:
		r.emit(LevelError, KindRestoreFailed, s.Subject, "restore failed", s.Error)
	case s.State != JobSucceeded:
	case s.Mode == ModeCopy:
		r.emit(LevelInfo, KindRestored, s.Subject, "backup opened as a copy", s.Copy)
	case s.Mode == ModeUndo:
		r.emit(LevelInfo, KindRestored, s.Subject, "restore undone", "")
	default:
		r.emit(LevelInfo, KindRestored, s.Subject, "database restored from a backup", "")
	}
}
