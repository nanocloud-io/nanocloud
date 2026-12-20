package backup

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/nanocloud-io/nanocloud/internal/storage"
)

// workers is how many jobs run at once. The host's disks and the guests'
// memory are shared, so a second dump slows every other one down, and the
// order in which jobs start is the only scheduling there is.
const workers = 1

const (
	cleanupTimeout = time.Minute
	// ShutdownWait is how long Run waits, once told to stop, for a restore
	// that is replacing a database and so cannot be cancelled.
	ShutdownWait = 2 * time.Minute
	// keepJobs is how many finished jobs Jobs still reports.
	keepJobs = 50
)

// ErrNoJob is returned for a job id that is unknown or already finished.
var ErrNoJob = errors.New("backup: no such job, or it already finished")

// Config is what a Runner needs. Nothing in it changes after New.
type Config struct {
	Store *Store
	// StagingDir is <state>/backups/.staging; each job gets a directory in it.
	StagingDir string
	Dumper     Dumper
	// Restorer runs the restore drill that follows every database backup.
	Restorer Restorer
	// Replacer puts a backup in place of a live database; nil means restoring
	// over one is not available.
	Replacer Replacer
	// Redactor scrubs every log line and recorded error. It is seeded from
	// the store before each job; nil means a new one.
	Redactor *Redactor
	// Hostname and Version are provenance written into manifests.
	Hostname string
	Version  string
	Now      func() time.Time
	// Timeout replaces DumpTimeout, and DrillTimeout replaces its namesake, for tests.
	Timeout      time.Duration
	DrillTimeout time.Duration
	// StagingSpace reports the free and total bytes of the filesystem staging
	// lives on, and StagingReserve how much of it must stay free; nil asks the
	// host and keeps the destination folder's reserve. StageCheckEvery is how
	// many staged bytes pass between two looks at it, and ShutdownWait how long
	// Run waits for a job that cannot be cut off; zero means the defaults. All
	// four are for tests.
	StagingSpace    func() (free, total int64, err error)
	StagingReserve  func(total int64) int64
	StageCheckEvery int64
	ShutdownWait    time.Duration
	// RetryDelays are the waits before each retry of a scheduled run; nil
	// means 30 minutes, then 2 hours.
	RetryDelays []time.Duration
	// Events receives what the runner announces, called from the worker; nil
	// drops them.
	Events func(Event)
	// Location is the box's clock, which decides what a "day" of retention is.
	Location *time.Location
}

// Runner runs backup jobs one at a time. It never starts or stops a VM: the
// reconcile loop owns power state, and a backup works on a subject as it is.
//
// Call nothing that sweeps a destination, such as Folder.Sweep, while a job
// runs: a live job's folder has no manifest yet and would be taken for a
// dead one's.
type Runner struct {
	cfg Config
	red *Redactor

	mu   sync.Mutex // guards everything below, and is cond's lock
	cond *sync.Cond
	jobs []*job // oldest first
	seq  int
	// retrying holds the subjects whose failed run is waiting for its retry;
	// closing a channel calls that retry off.
	retrying map[string]chan struct{}
}

// New returns a Runner; start it with Run.
func New(cfg Config) (*Runner, error) {
	if cfg.Store == nil || cfg.StagingDir == "" || cfg.Dumper == nil || cfg.Restorer == nil {
		return nil, errors.New("backup: runner needs a store, a staging directory, a dumper and a restorer")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Redactor == nil {
		cfg.Redactor = NewRedactor()
	}
	if cfg.Location == nil {
		cfg.Location = time.Local
	}
	r := &Runner{cfg: cfg, red: cfg.Redactor, retrying: make(map[string]chan struct{})}
	r.cond = sync.NewCond(&r.mu)
	return r, nil
}

func (r *Runner) logf(format string, args ...any) {
	log.Print(r.red.String(fmt.Sprintf(format, args...)))
}

// Submit queues a backup and returns its job id.
func (r *Runner) Submit(req Request) (string, error) {
	if err := CheckName(req.Kind, req.Subject); err != nil {
		return "", err
	}
	if req.Dest == nil {
		return "", errors.New("backup: a backup needs a destination")
	}
	// Encryption comes with the first off-site destination; until it exists a
	// plaintext copy must not leave the box.
	if req.Dest.Locate().NonLocal {
		return "", errors.New("backup: backups to another device are not available yet, because they must be encrypted")
	}
	if req.VerifyID != "" && !ValidID(req.VerifyID) {
		return "", fmt.Errorf("backup: %q is not a backup id", req.VerifyID)
	}
	if err := r.checkRestore(req); err != nil {
		return "", err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// A retry only waits for its timer, and a failed night is when a restore
	// is wanted, so it blocks everything but a restore, which calls it off:
	// the retry must not dump the database while the restore replaces it.
	restoring := req.RestoreID != ""
	if req.IfIdle && r.busyLocked(req.Kind, req.Subject, !restoring) {
		return "", ErrBusy
	}
	if restoring {
		r.cancelRetryLocked(req.Kind + "/" + req.Subject)
	}
	r.seq++
	j := &job{req: req, seq: r.seq}
	j.ID = newJobID()
	j.Kind, j.Subject, j.Trigger = req.Kind, req.Subject, req.Trigger
	j.Attempt = max(1, req.Attempt)
	j.Action, j.State = ActionBackup, JobQueued
	switch {
	case req.VerifyID != "":
		j.Action, j.BackupID, j.Steps = ActionVerify, req.VerifyID, []string{StepFetch, StepVerify}
	case req.RestoreID != "":
		j.Action, j.BackupID, j.Mode, j.Copy = ActionRestore, req.RestoreID, req.Mode, req.CopyName
		j.Steps = []string{StepFetch, StepBefore, StepRestore}
		if req.Mode == ModeCopy {
			j.Steps = []string{StepFetch, StepRestore}
		}
	default:
		j.Steps = []string{StepDump, StepUpload, StepSign, StepCommit}
		if req.Kind == "service" {
			j.Steps = append(j.Steps, StepVerify)
			if req.Keep.Validate() == nil {
				j.Steps = append(j.Steps, StepPrune)
			}
		}
	}
	j.QueuedUnix = r.cfg.Now().Unix()
	r.jobs = append(r.jobs, j)
	r.trim()
	r.cond.Broadcast()
	return j.ID, nil
}

func newJobID() string {
	var b [4]byte
	_, _ = rand.Read(b[:]) // never fails since Go 1.24
	return "j-" + hex.EncodeToString(b[:])
}

// trim forgets the oldest finished jobs beyond keepJobs. The caller holds mu.
func (r *Runner) trim() {
	done := 0
	for _, j := range r.jobs {
		if j.State != JobQueued && j.State != JobRunning {
			done++
		}
	}
	kept := r.jobs[:0]
	for _, j := range r.jobs {
		if done > keepJobs && j.State != JobQueued && j.State != JobRunning {
			done--
			continue
		}
		kept = append(kept, j)
	}
	r.jobs = kept
}

// Jobs returns every job the runner still knows, oldest first.
func (r *Runner) Jobs() []Job {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Job, len(r.jobs))
	for i, j := range r.jobs {
		out[i] = j.snapshot()
	}
	return out
}

// Cancel stops a job: a queued one never runs, a running one is aborted and
// cleaned up. Cancelling returns at once; Wait for the result.
func (r *Runner) Cancel(id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, j := range r.jobs {
		if j.ID != id {
			continue
		}
		switch j.State {
		case JobQueued:
			j.State, j.Error = JobCancelled, "cancelled"
			j.FinishedUnix = r.cfg.Now().Unix()
			r.cond.Broadcast()
			return nil
		case JobRunning:
			j.stop()
			return nil
		}
	}
	return ErrNoJob
}

// Wait blocks until the job has finished and returns it.
func (r *Runner) Wait(ctx context.Context, id string) (Job, error) {
	defer context.AfterFunc(ctx, r.wake)()
	r.mu.Lock()
	defer r.mu.Unlock()
	for {
		found := false
		for _, j := range r.jobs {
			if j.ID == id {
				found = true
				if j.State != JobQueued && j.State != JobRunning {
					return j.snapshot(), nil
				}
			}
		}
		if !found {
			return Job{}, ErrNoJob
		}
		if err := ctx.Err(); err != nil {
			return Job{}, err
		}
		r.cond.Wait()
	}
}

func (r *Runner) wake() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cond.Broadcast()
}

// Run works through the queue until ctx is done, then returns once the job in
// progress has been aborted and cleaned up. A swap that is already running is
// not cut off, so Run stops waiting for it after ShutdownWait: the daemon must
// be able to stop, and the next start finds the job's in-flight record.
func (r *Runner) Run(ctx context.Context) {
	defer context.AfterFunc(ctx, r.wake)()
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for j := r.next(ctx); j != nil; j = r.next(ctx) {
				if s, d := r.execute(j); d > 0 {
					r.retryLater(ctx, &wg, s, j.req, d)
				}
			}
		})
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
		return
	case <-ctx.Done():
	}
	wait := r.cfg.ShutdownWait
	if wait == 0 {
		wait = ShutdownWait
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
		r.logf("backup: stopped waiting after %s for a job that cannot be cut off; its restore may still be running", wait)
	}
}

// next blocks for the job that should run next and marks it running; nil
// means ctx is done.
func (r *Runner) next(ctx context.Context) *job {
	r.mu.Lock()
	defer r.mu.Unlock()
	for ctx.Err() == nil {
		var best *job
		for _, j := range r.jobs {
			if j.State == JobQueued && (best == nil || j.before(best)) {
				best = j
			}
		}
		if best != nil {
			timeout := r.cfg.Timeout
			if timeout == 0 {
				timeout = DumpTimeout
			}
			// Created here, under the lock that Cancel takes, so a job that
			// is running always has something to cancel.
			best.ctx, best.stop = context.WithTimeout(ctx, timeout)
			best.State = JobRunning
			best.StartedUnix = r.cfg.Now().Unix()
			r.cond.Broadcast()
			return best
		}
		r.cond.Wait()
	}
	return nil
}

// execute runs j, records how it went and publishes the result. It returns the
// finished job and, when the run should be tried again, how long to wait.
func (r *Runner) execute(j *job) (Job, time.Duration) {
	defer j.stop()
	var err error
	switch {
	case j.Kind != "service":
		err = fmt.Errorf("backup: there is no way to back up a %s yet", j.Kind)
	case j.Action == ActionVerify:
		err = r.runVerify(j)
	case j.Action == ActionRestore:
		err = r.runRestore(j)
	default:
		err = r.runService(j)
	}
	ctxErr := j.ctx.Err()

	// Only a backup that ended well prunes, and it is not over until it has.
	pruned := 0
	if err == nil && j.Action == ActionBackup {
		pruned = r.prune(j)
	}

	r.mu.Lock()
	s := j.snapshot()
	r.mu.Unlock()
	s.Step, s.Pruned = "", pruned
	s.FinishedUnix = r.cfg.Now().Unix()
	switch {
	case err == nil:
		s.State = JobSucceeded
	case errors.Is(ctxErr, context.DeadlineExceeded):
		s.State, s.Error = JobFailed, fmt.Sprintf("timed out after %s", r.timeout())
	case errors.Is(ctxErr, context.Canceled):
		s.State, s.Error = JobCancelled, "cancelled"
	default:
		s.State, s.Error = JobFailed, cleanText(r.red, err.Error())
	}
	// Status and events are written before the job reads as finished, so
	// whoever waits for it finds them.
	var retry time.Duration
	switch j.Action {
	case ActionVerify:
		r.verifyOutcome(s)
	case ActionRestore:
		r.restoreOutcome(s)
	default:
		retry = r.outcome(s)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	j.Step, j.Pruned, j.FinishedUnix, j.State, j.Error = s.Step, s.Pruned, s.FinishedUnix, s.State, s.Error
	if retry > 0 {
		j.RetryAtUnix = r.cfg.Now().Add(retry).Unix()
		r.retrying[j.Kind+"/"+j.Subject] = make(chan struct{})
	}
	s.RetryAtUnix = j.RetryAtUnix
	r.logf("backup: job %s %s/%s %s %s", j.ID, j.Kind, j.Subject, j.State, j.Error)
	r.cond.Broadcast()
	return s, retry
}

func (r *Runner) timeout() time.Duration {
	if r.cfg.Timeout != 0 {
		return r.cfg.Timeout
	}
	return DumpTimeout
}

func (r *Runner) setStep(j *job, step string) {
	r.mu.Lock()
	j.Step = step
	r.mu.Unlock()
}

func (r *Runner) setBackupID(j *job, id string) {
	r.mu.Lock()
	j.BackupID = id
	r.mu.Unlock()
}

// setInflight mirrors the running job into backups.json. It is written
// before anything is created, so a crash always leaves a record of what to
// remove.
func (r *Runner) setInflight(j *job, phase string, started time.Time, dir string) error {
	rec, err := json.Marshal(InflightRecord{
		Kind: j.Kind, Subject: j.Subject, BackupID: j.BackupID, Destination: j.req.DestName,
		Staging: dir, Phase: phase, StartedUnix: started.Unix(),
	})
	if err != nil {
		return err
	}
	return r.cfg.Store.Update(func(st *State) error {
		if st.Inflight == nil {
			st.Inflight = make(map[string]json.RawMessage)
		}
		st.Inflight[j.ID] = rec
		return nil
	})
}

func (r *Runner) clearInflight(j *job) error {
	return r.cfg.Store.Update(func(st *State) error {
		delete(st.Inflight, j.ID)
		return nil
	})
}

// recordOK stores that the subject has a good backup. last_run is the start
// of the run, held to no later than now: a run dated ahead of the clock would
// otherwise stay "in the future" and keep the next one from ever falling due.
func (r *Runner) recordOK(j *job, id string, started time.Time) error {
	now := r.cfg.Now()
	last := started
	if last.After(now) {
		last = now
	}
	return r.updateStatus(j.Kind, j.Subject, func(rec *StatusRecord) {
		rec.LastOKUnix, rec.LastOKID, rec.LastRunUnix = now.Unix(), id, last.Unix()
		rec.Failures, rec.LastError = 0, ""
	})
}

// progress counts bytes into a job as they are written.
type progress struct {
	w io.Writer
	j *job
}

func (p progress) Write(b []byte) (int, error) {
	n, err := p.w.Write(b)
	p.j.bytes.Add(int64(n))
	return n, err
}

// runService takes one database backup. The dump goes to staging first, so a
// dump that fails touches nothing but staging. Then the data file, the
// signature and, last of all, manifest.json are put in the destination: a
// backup exists exactly when its manifest does, and every failure removes
// what was put before it.
func (r *Runner) runService(j *job) (err error) {
	ctx := j.ctx
	st, err := r.cfg.Store.Load()
	if err != nil {
		return err
	}
	r.red.Seed(st)

	started := r.cfg.Now()
	id := NewID(started)
	r.setBackupID(j, id)
	box := r.cfg.Store.BoxID()
	dir := filepath.Join(r.cfg.StagingDir, j.ID)
	if err = r.setInflight(j, StepDump, started, dir); err != nil {
		return err
	}

	var put []ObjectKey
	defer func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		var cerr error
		if err != nil {
			for i := len(put) - 1; i >= 0; i-- {
				cerr = errors.Join(cerr, j.req.Dest.Delete(cctx, put[i]))
			}
		}
		cerr = errors.Join(cerr, os.RemoveAll(dir))
		// With anything left behind the record stays, for startup to act on.
		if cerr == nil {
			cerr = r.clearInflight(j)
		}
		if cerr == nil {
			return
		}
		if err == nil {
			r.logf("backup: job %s: the backup was written but cleanup failed: %v", j.ID, cerr)
			return
		}
		err = fmt.Errorf("%w (cleanup also failed: %v)", err, cerr)
	}()

	r.setStep(j, StepDump)
	if err = os.MkdirAll(dir, storage.DirMode); err != nil {
		return err
	}
	staged := filepath.Join(dir, "dump.partial")
	f, err := os.OpenFile(staged, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	guard, err := r.guardStaging(dir, 0)
	if err != nil {
		return errors.Join(err, f.Close())
	}
	guard.w = f
	hw := NewHashingWriter(progress{guard, j})
	info, derr := r.cfg.Dumper.Dump(ctx, j.Subject, hw)
	if err = errors.Join(derr, f.Close()); err != nil {
		return fmt.Errorf("dump: %w", err)
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	size, sum := hw.Sum()
	if size == 0 {
		return errors.New("dump: the service produced no data")
	}

	// Naming the keys is what applies the allowlist: Key refuses any file a
	// service backup may not hold.
	dataKey, err := NewKey(box, "service", j.Subject, id, info.File)
	if err != nil {
		return err
	}
	sigKey, err := NewKey(box, "service", j.Subject, id, SigFile)
	if err != nil {
		return err
	}
	manKey, err := NewKey(box, "service", j.Subject, id, "manifest.json")
	if err != nil {
		return err
	}
	manifest, err := Encode(Manifest{
		Kind: "service", Subject: j.Subject, ID: id, BoxID: box,
		Hostname: r.cfg.Hostname, Version: r.cfg.Version,
		StartedUnix: started.Unix(), FinishedUnix: r.cfg.Now().Unix(),
		Trigger: j.Trigger, Consistency: "application", SourceState: "running",
		Files:  []File{{Name: info.File, Bytes: size, SHA256: sum}},
		Spec:   Spec{ServiceSpec: &info.Spec},
		Counts: info.Counts, Includes: info.Includes, Excludes: info.Excludes,
	})
	if err != nil {
		return err
	}
	// A manifest is signed, public and never rewritten, so a secret that got
	// into one could not be taken back.
	if r.red.String(string(manifest)) != string(manifest) {
		return errors.New("manifest would carry a secret value, so nothing was stored")
	}
	sig, err := r.cfg.Store.Sign(manifest)
	if err != nil {
		return err
	}

	r.setStep(j, StepUpload)
	if err = r.setInflight(j, StepUpload, started, dir); err != nil {
		return err
	}
	src, err := os.Open(staged)
	if err != nil {
		return err
	}
	n, err := j.req.Dest.Put(ctx, dataKey, src)
	put = append(put, dataKey)
	if err = errors.Join(err, src.Close()); err != nil {
		return fmt.Errorf("upload: %w", err)
	}
	if n != size {
		return fmt.Errorf("upload: the destination stored %d of %d bytes", n, size)
	}

	r.setStep(j, StepSign)
	if _, err = j.req.Dest.Put(ctx, sigKey, bytes.NewReader(sig)); err != nil {
		return fmt.Errorf("upload: %w", err)
	}
	put = append(put, sigKey)

	r.setStep(j, StepCommit)
	if _, err = j.req.Dest.Put(ctx, manKey, bytes.NewReader(manifest)); err != nil {
		return fmt.Errorf("upload: %w", err)
	}
	put = append(put, manKey)

	// A drill that is cancelled or cannot read staging has no verdict, so the
	// job fails like any other and takes the backup with it.
	r.setStep(j, StepVerify)
	v, err := r.drill(ctx, j, info, staged)
	if err != nil {
		return err
	}
	// A verdict, even a bad one, keeps the backup: it may still be the best
	// copy there is. It just must not count as good.
	put = nil
	r.setVerify(j, v.Result)
	r.putVerify(ctx, j, id, v)
	if v.Result == VerifyFailed {
		return fmt.Errorf("the backup was kept but failed its test restore: %s", v.Reason)
	}

	// The backup is complete from here, so a failure to note it must not
	// undo it. One taken only so a restore can be undone is not the night's.
	if j.Trigger == TriggerBeforeRestore {
		return nil
	}
	if rerr := r.recordOK(j, id, started); rerr != nil {
		r.logf("backup: job %s: could not record the backup: %v", j.ID, rerr)
	}
	return nil
}
