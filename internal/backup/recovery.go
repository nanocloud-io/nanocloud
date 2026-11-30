package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"time"
)

// jobIDPattern is what Submit makes a job id of. Staging is found from it, so
// a record cannot name a directory of its own.
var jobIDPattern = regexp.MustCompile(`^j-[0-9a-f]{8}$`)

// Hypervisor is what recovery asks of a VM backend about a VM backup that was
// running. Neither call may fail for a VM that is not frozen or has no job.
type Hypervisor interface {
	// Thaw releases the guest's filesystems if a freeze was left in place.
	Thaw(ctx context.Context, vm string) error
	// AbortBackup ends a libvirt backup job on vm. QEMU outlives the daemon,
	// so one can still be writing into staging.
	AbortBackup(ctx context.Context, vm string) error
}

// sweeper is a destination that can find what a dead job left in it.
type sweeper interface {
	Sweep(ctx context.Context, box string) (int, error)
}

// RecoverConfig is what Recover needs.
type RecoverConfig struct {
	Store      *Store
	StagingDir string
	// Dests are the destinations by the name a record gives them.
	Dests map[string]Destination
	// Hypervisor is nil while nothing can back up a VM, and then a VM record
	// has no job to end.
	Hypervisor Hypervisor
	Events     func(Event)
	Now        func() time.Time
}

// Recover cleans up after a daemon that stopped while a job ran. It must run
// before the runner takes its first job, because it sweeps destinations and a
// live job's folder has no manifest yet. For each record in backups.json, in
// this order: thaw the guest and abort its libvirt job, delete the job's
// staging, then sweep the destination for folders without a manifest. A step
// that fails leaves the record, and what it protects, for the next start: a
// job that may still be writing is never deleted from under.
//
// The interrupted run is noted in the status without touching the last good
// backup or the last run time, so the run it would have been is still owed.
func Recover(ctx context.Context, c RecoverConfig) error {
	st, err := c.Store.Load()
	if err != nil {
		return err
	}
	red := NewRedactor()
	red.Seed(st)
	logf := func(format string, args ...any) { log.Print(red.String(fmt.Sprintf(format, args...))) }

	type pending struct {
		id  string
		rec InflightRecord
	}
	var work []pending
	held := map[string]bool{} // destinations that must not be swept this start
	ids := make([]string, 0, len(st.Inflight))
	for id := range st.Inflight {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		var rec InflightRecord
		if uerr := json.Unmarshal(st.Inflight[id], &rec); uerr != nil {
			logf("backup: recovery: record %s is unreadable, leaving it: %v", id, uerr)
			continue
		}
		if cerr := c.endJob(ctx, id, rec); cerr != nil {
			logf("backup: recovery: job %s (%s/%s) could not be cleaned up: %v", id, rec.Kind, rec.Subject, cerr)
			held[rec.Destination] = true
			continue
		}
		work = append(work, pending{id, rec})
	}

	swept := map[string]error{}
	for _, w := range work {
		name := w.rec.Destination
		if _, done := swept[name]; done || held[name] {
			continue
		}
		d, ok := c.Dests[name]
		if !ok {
			swept[name] = nil // gone for good: nothing reachable left to clean
			continue
		}
		if sw, ok := d.(sweeper); ok {
			_, swept[name] = sw.Sweep(ctx, c.Store.BoxID())
		} else {
			swept[name] = nil
		}
		if swept[name] != nil {
			logf("backup: recovery: destination %q could not be swept: %v", name, swept[name])
		}
	}

	var cleared []string
	for _, w := range work {
		if held[w.rec.Destination] || swept[w.rec.Destination] != nil {
			continue
		}
		// A test restore of an old backup is not a night that failed.
		if w.rec.Phase == StepVerify {
			cleared = append(cleared, w.id)
			continue
		}
		// A restore cut short may have left the database half done, which only
		// its owner can look at; what is cleaned up is the staged copy.
		if w.rec.Phase == StepRestore {
			if c.Events != nil {
				c.Events(Event{Level: LevelWarn, Kind: KindInterrupted, Subject: w.rec.Subject,
					Message: "restore was interrupted. Check the database; Undo restore puts back the copy taken before it"})
			}
			cleared = append(cleared, w.id)
			continue
		}
		now := c.Now()
		err = setStatus(c.Store, w.rec.Kind, w.rec.Subject, func(r *StatusRecord) {
			r.LastFailedUnix = now.Unix()
			r.LastError = "the daemon stopped while this backup was running; it was cleaned up"
		})
		if err != nil {
			logf("backup: recovery: could not note the interruption of %s/%s: %v", w.rec.Kind, w.rec.Subject, err)
		}
		if c.Events != nil {
			c.Events(Event{Level: LevelWarn, Kind: KindInterrupted, Subject: w.rec.Subject, Message: "backup was interrupted and cleaned up"})
		}
		cleared = append(cleared, w.id)
	}
	if len(cleared) == 0 {
		return nil
	}
	return c.Store.Update(func(st *State) error {
		for _, id := range cleared {
			delete(st.Inflight, id)
		}
		return nil
	})
}

// endJob does the part of recovery that is per job: the guest, the libvirt
// job, then the job's staging.
func (c RecoverConfig) endJob(ctx context.Context, id string, rec InflightRecord) error {
	if rec.Kind == "vm" && c.Hypervisor != nil {
		terr := c.Hypervisor.Thaw(ctx, rec.Subject)
		// A failed thaw is no reason to leave the job running.
		if err := errors.Join(terr, c.Hypervisor.AbortBackup(ctx, rec.Subject)); err != nil {
			return err
		}
	}
	if !jobIDPattern.MatchString(id) {
		return nil
	}
	return os.RemoveAll(filepath.Join(c.StagingDir, id))
}
