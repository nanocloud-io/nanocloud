package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"
)

// Event kinds. The daemon's feed maps these onto its own; they are defined
// here so this package imports nothing from it.
const (
	KindSucceeded     = "backup.succeeded"
	KindFailed        = "backup.failed"
	KindAtRisk        = "backup.at_risk"
	KindVerified      = "backup.verified"
	KindVerifyFailed  = "backup.verify_failed"
	KindInterrupted   = "backup.interrupted"
	KindRestored      = "backup.restored"
	KindRestoreFailed = "backup.restore_failed"
	KindDeleted       = "backup.deleted"
)

// Event levels, matching the feed's.
const (
	LevelInfo  = "info"
	LevelWarn  = "warn"
	LevelError = "error"
)

// Event is one thing the runner announces. Subject is the feed's VM chip, so
// Message is a predicate that never names it; Detail is the cause, already
// redacted.
type Event struct {
	Level   string
	Kind    string
	Subject string
	Message string
	Detail  string
}

func (r *Runner) emit(level, kind, subject, message, detail string) {
	if r.cfg.Events != nil {
		r.cfg.Events(Event{Level: level, Kind: kind, Subject: subject, Message: message, Detail: detail})
	}
}

const (
	// TriggerSchedule marks a run the scheduler started; only those are
	// retried, because anyone who asked for a backup is watching it fail.
	TriggerSchedule = "schedule"
	// TriggerManual marks a run someone asked for.
	TriggerManual = "manual"
	// AtRiskNights is how many failed nights in a row make a backup at risk.
	AtRiskNights = 3
	maxManifest  = 1 << 20
)

// defaultRetryDelays are measured from the failure of the previous attempt, so
// a night gets three tries: at once, +30 min and +2 h.
var defaultRetryDelays = []time.Duration{30 * time.Minute, 2 * time.Hour}

func (r *Runner) retryDelays() []time.Duration {
	if r.cfg.RetryDelays != nil {
		return r.cfg.RetryDelays
	}
	return defaultRetryDelays
}

// Health is how a subject's backups stand.
type Health string

// The values of Health, worst last.
const (
	HealthNone    Health = "none"
	HealthOK      Health = "ok"
	HealthStale   Health = "stale"
	HealthFailing Health = "failing"
	HealthAtRisk  Health = "at_risk"
)

// Health classifies the record. every is the policy's schedule ("day" or
// "week"), or empty for a subject without one, which is never stale. A good
// backup older than two intervals plus two hours means a night was missed with
// no failure to show for it, such as a host that was off.
func (s StatusRecord) Health(every string, now time.Time) Health {
	switch {
	case s.Failures >= AtRiskNights:
		return HealthAtRisk
	case s.Failures > 0:
		return HealthFailing
	case s.LastOKUnix == 0:
		return HealthNone
	}
	interval := map[string]time.Duration{"day": 24 * time.Hour, "week": 7 * 24 * time.Hour}[every]
	if interval > 0 && now.Sub(time.Unix(s.LastOKUnix, 0)) > 2*interval+2*time.Hour {
		return HealthStale
	}
	return HealthOK
}

// StatusOf returns what backups.json holds for one subject, or the zero value
// when nothing has been recorded.
func StatusOf(st State, kind, subject string) (StatusRecord, error) {
	var rec StatusRecord
	raw, ok := st.Status[kind+"/"+subject]
	if !ok {
		return rec, nil
	}
	if err := json.Unmarshal(raw, &rec); err != nil {
		return StatusRecord{}, fmt.Errorf("backup: parse status of %s/%s: %w", kind, subject, err)
	}
	return rec, nil
}

// ErrBusy means a job for the subject is already queued, running or waiting to
// be retried.
var ErrBusy = errors.New("backup: a job for that subject is already queued or running")

// Busy reports whether a backup of the subject is queued, running, or waiting
// to be retried. The scheduler asks before it enqueues one, since the status
// only moves on once a night has ended.
func (r *Runner) Busy(kind, subject string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.busyLocked(kind, subject, true)
}

// busyLocked reports whether a job for the subject is queued or running, or,
// with retry, waiting for its retry. The caller holds mu.
func (r *Runner) busyLocked(kind, subject string, retry bool) bool {
	if _, waiting := r.retrying[kind+"/"+subject]; retry && waiting {
		return true
	}
	for _, j := range r.jobs {
		if j.Kind == kind && j.Subject == subject && (j.State == JobQueued || j.State == JobRunning) {
			return true
		}
	}
	return false
}

// outcome records a finished job: its status, its events, and whether it
// should be tried again after the returned delay. s already holds the final
// state but is not yet visible to anyone, so a Wait that returns finds
// everything written.
func (r *Runner) outcome(s Job) (retry time.Duration) {
	switch s.State {
	case JobSucceeded:
		if s.Verify == VerifyVerified {
			r.emit(LevelInfo, KindVerified, s.Subject, "backup verified by a test restore", "")
		}
		r.emit(LevelInfo, KindSucceeded, s.Subject, "backup succeeded", "")
	case JobFailed:
		delays := r.retryDelays()
		final := s.Trigger != TriggerSchedule || s.Attempt > len(delays)
		n, err := r.recordFailure(s, final)
		if err != nil {
			r.logf("backup: job %s: could not record the failure: %v", s.ID, err)
		}
		switch {
		case s.Verify == VerifyFailed:
			// The backup exists but cannot be trusted: that is news on every try.
			r.emit(LevelError, KindVerifyFailed, s.Subject, "backup failed its test restore", s.Error)
		case final:
			msg := "backup failed"
			if s.Trigger == TriggerSchedule {
				msg = fmt.Sprintf("%s (attempt %d/%d)", msg, s.Attempt, len(delays)+1)
			}
			r.emit(LevelError, KindFailed, s.Subject, msg, s.Error)
		}
		if final && err == nil && n == AtRiskNights {
			r.emit(LevelError, KindAtRisk, s.Subject, fmt.Sprintf("backup has failed %d nights in a row", n), s.Error)
		}
		if !final {
			return delays[s.Attempt-1]
		}
	}
	return 0
}

// verifyOutcome announces a finished test restore. It is not a night's backup,
// so it never touches the subject's status or schedules a retry.
func (r *Runner) verifyOutcome(s Job) {
	switch {
	case s.Verify == VerifyFailed:
		r.emit(LevelError, KindVerifyFailed, s.Subject, "backup failed its test restore", s.Error)
	case s.State == JobSucceeded && s.Verify == VerifyVerified:
		r.emit(LevelInfo, KindVerified, s.Subject, "backup verified by a test restore", "")
	}
}

// recordFailure notes a failed attempt. A night counts once, when its last
// attempt has failed, and only then does the schedule move on: while retries
// are still due, the run stays owed.
func (r *Runner) recordFailure(s Job, final bool) (failures int, err error) {
	now := r.cfg.Now()
	started := min(now.Unix(), s.StartedUnix)
	err = r.updateStatus(s.Kind, s.Subject, func(rec *StatusRecord) {
		rec.LastFailedUnix, rec.LastError = now.Unix(), s.Error
		if final {
			rec.Failures++
			rec.LastRunUnix = started
		}
		failures = rec.Failures
	})
	return failures, err
}

func (r *Runner) updateStatus(kind, subject string, fn func(*StatusRecord)) error {
	return setStatus(r.cfg.Store, kind, subject, fn)
}

// setStatus applies fn to one subject's record in backups.json.
func setStatus(store *Store, kind, subject string, fn func(*StatusRecord)) error {
	return store.Update(func(st *State) error {
		raw, err := merge(st.Status[kind+"/"+subject], fn)
		if err != nil {
			return err
		}
		if st.Status == nil {
			st.Status = make(map[string]json.RawMessage)
		}
		st.Status[kind+"/"+subject] = raw
		return nil
	})
}

// retryLater runs the job again after d unless the daemon stops first, the
// retry is called off by a restore, or the subject got a good backup in the
// meantime.
func (r *Runner) retryLater(ctx context.Context, wg *sync.WaitGroup, failed Job, req Request, d time.Duration) {
	key := failed.Kind + "/" + failed.Subject
	r.mu.Lock()
	off := r.retrying[key]
	r.mu.Unlock()
	if off == nil { // a restore called it off before this started
		return
	}
	wg.Go(func() {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
		case <-off:
		case <-t.C:
			st, err := r.cfg.Store.Load()
			rec, _ := StatusOf(st, failed.Kind, failed.Subject) //nolint:errcheck // an unreadable status is retried below
			if err != nil || rec.LastOKUnix <= failed.FinishedUnix {
				req.Attempt = failed.Attempt + 1
				if _, err = r.Submit(req); err != nil {
					r.logf("backup: could not retry %s: %v", key, err)
				}
			}
		}
		r.mu.Lock()
		if r.retrying[key] == off {
			delete(r.retrying, key)
		}
		r.mu.Unlock()
	})
}

// cancelRetryLocked calls off the subject's waiting retry, if any. The caller
// holds mu.
func (r *Runner) cancelRetryLocked(key string) {
	if off, ok := r.retrying[key]; ok {
		close(off)
		delete(r.retrying, key)
	}
}

// prune deletes the backups of j's subject that retention drops, one at a
// time. It runs only after a good run, in the worker that took it, so no job
// is running beside it, and what it cannot delete it leaves for Sweep: it
// returns how many backups went completely. Failures are logged, never the job's.
func (r *Runner) prune(j *job) int {
	if j.req.Keep.Validate() != nil {
		return 0
	}
	r.setStep(j, StepPrune)
	ctx, d := j.ctx, j.req.Dest
	items, files, err := r.catalog(ctx, d, j.Kind, j.Subject)
	if err != nil {
		r.logf("backup: job %s: could not list backups to prune: %v", j.ID, err)
		return 0
	}
	_, drop := Retain(items, map[Subject]Rules{{j.Kind, j.Subject}: j.req.Keep}, r.cfg.Now(), r.cfg.Location)
	n := 0
	for _, it := range drop {
		if err = deleteBackup(ctx, d, files[it.ID]); err != nil {
			r.logf("backup: job %s: could not prune %s: %v", j.ID, it.ID, err)
			continue
		}
		n++
	}
	return n
}

// deleteBackup removes the manifest first: from then on the backup is
// invisible, not "complete but missing a file". If that fails nothing else is
// touched and the backup is still whole.
func deleteBackup(ctx context.Context, d Destination, keys []ObjectKey) error {
	var err error
	for i, k := range keys {
		if kerr := d.Delete(ctx, k); kerr != nil {
			if i == 0 {
				return kerr
			}
			err = errors.Join(err, kerr)
		}
	}
	return err
}

// catalog lists a subject's finished backups as retention sees them, and each
// one's files with the manifest first. A backup without a manifest is not
// listed: it is unfinished, and Sweep's to remove.
func (r *Runner) catalog(ctx context.Context, d Destination, kind, subject string) ([]Item, map[string][]ObjectKey, error) {
	box := r.cfg.Store.BoxID()
	p, err := NewPrefix(box, kind, subject)
	if err != nil {
		return nil, nil, err
	}
	objs, err := d.List(ctx, p)
	if err != nil {
		return nil, nil, err
	}
	files, manifests := groupFiles(objs)
	var items []Item
	for id, mk := range manifests {
		it := Item{Subject: Subject{kind, subject}, ID: id}
		if m, merr := readManifest(ctx, d, mk); merr == nil {
			it.Trigger = m.Trigger
		}
		// No verify.json, or one that cannot be read, means not good: a backup
		// is only trusted on a record that says so. A VM has no drill yet, so
		// none counts and none is pruned; that is the safe way round.
		if v, verr := ReadVerify(ctx, d, box, kind, subject, id); verr == nil {
			it.Good = v.Good()
		}
		items = append(items, it)
	}
	sort.Slice(items, func(a, b int) bool { return items[a].ID < items[b].ID })
	return items, files, nil
}

func readManifest(ctx context.Context, d Destination, k ObjectKey) (Manifest, error) {
	rc, err := d.Get(ctx, k)
	if err != nil {
		return Manifest{}, err
	}
	defer rc.Close() //nolint:errcheck // read side; nothing to act on
	data, err := io.ReadAll(io.LimitReader(rc, maxManifest))
	if err != nil {
		return Manifest{}, err
	}
	return Decode(data)
}

// groupFiles sorts a subject's objects by backup id, each id's manifest first,
// and picks out the manifests: only an id with one is a finished backup.
func groupFiles(objs []Object) (files map[string][]ObjectKey, manifests map[string]ObjectKey) {
	files, manifests = make(map[string][]ObjectKey), make(map[string]ObjectKey)
	for _, o := range objs {
		path, kerr := o.Key.Path()
		if kerr != nil {
			continue
		}
		parts := strings.Split(path, "/")
		id := parts[4]
		if parts[5] == "manifest.json" {
			manifests[id] = o.Key
			files[id] = append([]ObjectKey{o.Key}, files[id]...)
		} else {
			files[id] = append(files[id], o.Key)
		}
	}
	return files, manifests
}
