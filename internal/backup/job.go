package backup

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// DumpTimeout is the longest a database dump may run before it is aborted,
// failed and cleaned up.
const DumpTimeout = 2 * time.Hour

// maxJobError caps the error text a job records. Part of it can be guest
// output, and it ends up in the events feed.
const maxJobError = 4096

// JobState is where a job is in its life.
type JobState string

// The states of a job. The last three are final.
const (
	JobQueued    JobState = "queued"
	JobRunning   JobState = "running"
	JobSucceeded JobState = "succeeded"
	JobFailed    JobState = "failed"
	JobCancelled JobState = "cancelled"
)

// The steps of a service backup, in the order they run. The signature is
// written before the manifest, which is written last.
const (
	StepDump   = "dump"
	StepUpload = "upload"
	StepSign   = "sign"
	StepCommit = "commit"
	StepVerify = "verify"
	// StepPrune follows a good run when its policy keeps a limited history.
	StepPrune = "prune"
	// StepFetch brings a stored dump back into staging to be checked.
	StepFetch = "fetch"
	// StepBefore is the backup a restore takes of what it is about to replace.
	StepBefore = "before"
	// StepRestore puts a stored dump into a database.
	StepRestore = "restore"
)

// What a job does. Kind and Subject say to what.
const (
	ActionBackup  = "backup"
	ActionVerify  = "verify"
	ActionRestore = "restore"
)

// How a restore puts a backup back. A replace and an undo are the same act on
// the database; only the story told about them differs.
const (
	ModeReplace = "replace"
	ModeCopy    = "copy"
	ModeUndo    = "undo"
)

// Request asks for one backup.
type Request struct {
	Kind    string // "service" or "vm"
	Subject string
	Trigger string // TriggerSchedule, TriggerManual or TriggerBeforeRestore
	// VerifyID, when set, makes this a test restore of that existing backup
	// rather than a new backup; Keep is then unused.
	VerifyID string
	// RestoreID, when set, makes this a restore of that existing backup, in
	// Mode. CopyName is the database a copy is restored into.
	RestoreID string
	Mode      string
	CopyName  string
	// IfIdle refuses the request with ErrBusy while a job for the subject is
	// queued, running or waiting to retry, deciding it under the same lock
	// that queues it so two requests cannot both pass.
	IfIdle bool
	// Keep is the policy's retention. The zero value prunes nothing.
	Keep Rules
	// Attempt is 1 for a first try; the runner raises it on a retry.
	Attempt int
	// Dest is where the backup goes; DestName is what recovery calls it.
	Dest     Destination
	DestName string
	// Size is a size estimate in bytes. It only orders VMs, smallest first.
	Size int64
}

// Job is a snapshot of one job, safe to hand to the API.
type Job struct {
	ID           string   `json:"id"`
	Kind         string   `json:"kind"`
	Action       string   `json:"action"`
	Subject      string   `json:"subject"`
	Trigger      string   `json:"trigger"`
	State        JobState `json:"state"`
	Steps        []string `json:"steps"`
	Step         string   `json:"step,omitempty"`
	Bytes        int64    `json:"bytes"`
	Attempt      int      `json:"attempt"`
	BackupID     string   `json:"backup_id,omitempty"`
	Error        string   `json:"error,omitempty"`
	QueuedUnix   int64    `json:"queued_unix"`
	StartedUnix  int64    `json:"started_unix,omitempty"`
	FinishedUnix int64    `json:"finished_unix,omitempty"`
	// RetryAtUnix is set on a failed job that will be tried again.
	RetryAtUnix int64 `json:"retry_at_unix,omitempty"`
	// Pruned is how many older backups the run removed.
	Pruned int `json:"pruned,omitempty"`

	// Verify is the restore drill's outcome, once there is one.
	Verify VerifyResult `json:"verify,omitempty"`

	// Mode and Copy are set on a restore: how it puts the backup back, and
	// the name of the database a copy was made in.
	Mode string `json:"mode,omitempty"`
	Copy string `json:"copy,omitempty"`
	// Note is what a restore that worked has to add, such as an extension
	// that could not be created.
	Note string `json:"note,omitempty"`
}

// job is the runner's own record of a Job. Runner.mu guards the embedded Job,
// ctx and stop; bytes is atomic because a dump writes to it unlocked.
type job struct {
	Job
	req   Request
	seq   int
	bytes atomic.Int64
	ctx   context.Context //nolint:containedctx // one job's lifetime, set when it starts
	stop  context.CancelFunc
}

func (j *job) snapshot() Job {
	s := j.Job
	s.Steps = append([]string(nil), j.Steps...)
	s.Bytes = j.bytes.Load()
	return s
}

// before orders the queue: databases first, then VMs smallest first, and
// otherwise first come first served.
func (j *job) before(o *job) bool {
	if a, b := j.class(), o.class(); a != b {
		return a < b
	}
	if j.Kind == "vm" && j.req.Size != o.req.Size {
		return j.req.Size < o.req.Size
	}
	return j.seq < o.seq
}

func (j *job) class() int {
	if j.Kind == "service" {
		return 0
	}
	return 1
}

// InflightRecord is what backups.json keeps of the one job that is running,
// so a start after a crash knows what to clean up.
type InflightRecord struct {
	Kind        string `json:"kind"`
	Subject     string `json:"subject"`
	BackupID    string `json:"backup_id"`
	Destination string `json:"destination,omitempty"`
	Staging     string `json:"staging"`
	// Phase is StepDump while only staging exists, and StepUpload once the
	// destination may hold files too.
	Phase       string `json:"phase"`
	StartedUnix int64  `json:"started_unix"`
}

// StatusRecord is what backups.json keeps of a subject: its last good backup
// and how the nights since have gone. Failures counts nights, not attempts,
// and the last two fields are never omitted so that clearing them is written.
// LastError is redacted.
type StatusRecord struct {
	LastOKUnix     int64  `json:"last_ok_unix"`
	LastOKID       string `json:"last_ok_id"`
	LastRunUnix    int64  `json:"last_run_unix"`
	LastFailedUnix int64  `json:"last_failed_unix"`
	LastError      string `json:"last_error"`
	Failures       int    `json:"failures"`
}

// merge applies fn to the record in raw and returns the result with every
// other field kept, since later stories add fields to the same record.
func merge(raw json.RawMessage, fn func(*StatusRecord)) (json.RawMessage, error) {
	fields := map[string]json.RawMessage{}
	var rec StatusRecord
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &fields); err != nil {
			return nil, fmt.Errorf("backup: parse status: %w", err)
		}
		if err := json.Unmarshal(raw, &rec); err != nil {
			return nil, fmt.Errorf("backup: parse status: %w", err)
		}
	}
	fn(&rec)
	b, err := json.Marshal(rec)
	if err != nil {
		return nil, err
	}
	var set map[string]json.RawMessage
	if err = json.Unmarshal(b, &set); err != nil {
		return nil, err
	}
	for k, v := range set {
		fields[k] = v
	}
	return json.Marshal(fields)
}

// cleanText makes s fit to record: control characters are dropped, since the
// guest can write any byte it likes into an error, and known secrets are
// redacted after that so they cannot be hidden by splitting them with one.
func cleanText(r *Redactor, s string) string {
	s = strings.Map(func(c rune) rune {
		if c == '\n' || c == '\t' || (c >= 0x20 && c != 0x7f) {
			return c
		}
		return -1
	}, s)
	s = r.String(strings.ToValidUTF8(s, ""))
	if len(s) > maxJobError {
		s = s[:maxJobError]
		for !utf8.ValidString(s) {
			s = s[:len(s)-1]
		}
		s += "…"
	}
	return s
}
