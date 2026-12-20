package backup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"time"
)

// DrillTimeout is the longest the scratch restore may run. A restore that
// outlives it is a failed drill, not a hung job.
const DrillTimeout = 30 * time.Minute

const (
	// scratchSuffix names the throwaway database: <database>_nc_verify.
	scratchSuffix = "_nc_verify"
	// maxVerifyBytes bounds a verify.json read back from a share others can write to.
	maxVerifyBytes = 64 << 10
	// verifyFile is the drill's record, kept beside the manifest.
	verifyFile = "verify.json"
)

// MaxDatabaseName is the longest database name a backup supports: the longest
// that leaves a copy's name (see NewCopyName) under both engines' 63-byte
// identifier limit. The recipes' own name patterns may admit no more.
const MaxDatabaseName = 36

// scratchBase is what the database name must look like before a scratch name
// is built from it: the name reaches a guest script.
var scratchBase = regexp.MustCompile(`^[A-Za-z0-9_]{1,` + strconv.Itoa(MaxDatabaseName) + `}$`)

// ErrRestoredWithWarnings is what RestoreCopy returns, wrapped, when the data
// went in but something optional (an extension only a superuser may create)
// did not. The drill still counts the copy; it is not a failed restore.
var ErrRestoredWithWarnings = errors.New("restored with warnings")

// Restorer is how the runner proves a dump restores. Like Dumper it is
// satisfied by an adapter around the services manager.
type Restorer interface {
	// Recipe says what kind of service this is, such as "postgres".
	Recipe(service string) (string, error)
	// Free reports the guest's free space and the database's size, in bytes,
	// so a drill that would fill the guest's disk can be skipped.
	Free(ctx context.Context, service string) (guestFree, dbSize int64, err error)
	// RestoreCopy streams a dump into a scratch database it creates, never
	// touching the live one. intoDB has passed scratchBase.
	RestoreCopy(ctx context.Context, service, intoDB string, r io.Reader) error
	// Counts reports the tables and estimated rows now in db.
	Counts(ctx context.Context, service, db string) (Counts, error)
	// DropCopy removes db and succeeds when it is already gone, because the
	// runner drops before a drill as well as after it.
	DropCopy(ctx context.Context, service, db string) error
}

// VerifyResult is the outcome of a drill.
type VerifyResult string

// The outcomes. Only VerifyVerified may ever be shown as verified.
const (
	VerifyVerified    VerifyResult = "verified"
	VerifyNotVerified VerifyResult = "not_verified" // the drill did not run
	VerifyFailed      VerifyResult = "failed"       // the drill ran and the restore was wrong
)

// Verify is verify.json: what the restore drill of one backup found. It holds
// numbers and a redacted sentence, never a credential. A backup with no
// verify.json has not been checked yet.
type Verify struct {
	Format       int          `json:"format"`
	Result       VerifyResult `json:"result"`
	Reason       string       `json:"reason,omitempty"`
	Counts       *Counts      `json:"counts,omitempty"`
	VerifiedUnix int64        `json:"verified_unix"`
	DurationMS   int64        `json:"duration_ms"`
}

// Good reports whether retention may count the backup: its drill passed or
// did not run. A failed drill, or a result this binary does not know, is not
// good, so a backup is never trusted on a record it cannot read.
func (v Verify) Good() bool {
	return v.Result == VerifyVerified || v.Result == VerifyNotVerified
}

// ReadVerify returns a backup's verify.json, or ErrNotFound when it has none.
func ReadVerify(ctx context.Context, d Destination, box, kind, name, id string) (Verify, error) {
	key, err := NewKey(box, kind, name, id, verifyFile)
	if err != nil {
		return Verify{}, err
	}
	rc, err := d.Get(ctx, key)
	if err != nil {
		return Verify{}, err
	}
	defer rc.Close() //nolint:errcheck // read side; nothing to act on
	data, err := io.ReadAll(io.LimitReader(rc, maxVerifyBytes+1))
	if err != nil {
		return Verify{}, err
	}
	if len(data) > maxVerifyBytes {
		return Verify{}, errors.New("backup: verify.json is too large")
	}
	var v Verify
	if err = json.Unmarshal(data, &v); err != nil {
		return Verify{}, fmt.Errorf("backup: parse verify.json: %w", err)
	}
	if v.Format != 1 {
		return Verify{}, fmt.Errorf("backup: unsupported verify.json format %d", v.Format)
	}
	switch v.Result {
	case VerifyVerified, VerifyNotVerified, VerifyFailed:
		return v, nil
	}
	return Verify{}, fmt.Errorf("backup: verify.json has an unknown result %q", v.Result)
}

// countsMatch compares what the dump held with what the copy holds. Tables
// must agree exactly; rows are estimates on both sides, so they may differ by a
// tenth.
func countsMatch(want, got Counts) bool {
	d := got.RowsEstimate - want.RowsEstimate
	if d < 0 {
		d = -d
	}
	return want.Tables == got.Tables && d <= want.RowsEstimate/10
}

func sizeText(n int64) string {
	if n >= 1<<30 {
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	}
	return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
}

// drill restores the staged dump into a scratch database inside the guest,
// counts what is there and drops it again. A returned error means there is no
// verdict, because the job was cancelled or staging could not be read; a drill
// that ran and found a bad restore is a Verify with VerifyFailed instead.
func (r *Runner) drill(ctx context.Context, j *job, info DumpInfo, staged string) (Verify, error) {
	rs := r.cfg.Restorer
	start := r.cfg.Now()
	verdict := func(res VerifyResult, reason string, found *Counts) Verify {
		now := r.cfg.Now()
		// A clock stepped back must not record a negative duration.
		return Verify{Format: 1, Result: res, Reason: cleanText(r.red, reason), Counts: found,
			VerifiedUnix: now.Unix(), DurationMS: max(0, now.Sub(start).Milliseconds())}
	}

	db := info.Spec.Params["database"]
	if !scratchBase.MatchString(db) {
		return verdict(VerifyFailed, "the dump names no database a scratch copy can be made from", nil), nil
	}
	if info.Counts == nil {
		return verdict(VerifyNotVerified, "the dump came with no table counts to compare against", nil), nil
	}
	scratch := db + scratchSuffix

	free, need, err := rs.Free(ctx, j.Subject)
	if ctx.Err() != nil {
		return Verify{}, ctx.Err()
	}
	if err != nil {
		return verdict(VerifyNotVerified, "the VM's free space could not be checked: "+err.Error(), nil), nil
	}
	if free < need {
		return verdict(VerifyNotVerified, fmt.Sprintf("the VM has %s free and the database needs ~%s", sizeText(free), sizeText(need)), nil), nil
	}

	drop := func() {
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		if derr := rs.DropCopy(c, j.Subject, scratch); derr != nil {
			r.logf("backup: job %s: could not drop the scratch database: %v", j.ID, derr)
		}
	}
	// A scratch left by an earlier run that died would make this restore fail.
	drop()
	defer drop()

	f, err := os.Open(staged)
	if err != nil {
		return Verify{}, err
	}
	defer f.Close() //nolint:errcheck // read-only

	dctx, cancel := context.WithTimeout(ctx, r.drillTimeout())
	defer cancel()
	err = rs.RestoreCopy(dctx, j.Subject, scratch, f)
	note := ""
	if errors.Is(err, ErrRestoredWithWarnings) {
		note, err = err.Error(), nil
	}
	var found Counts
	if err == nil {
		found, err = rs.Counts(dctx, j.Subject, scratch)
	}
	switch {
	case ctx.Err() != nil:
		return Verify{}, ctx.Err()
	case errors.Is(dctx.Err(), context.DeadlineExceeded):
		return verdict(VerifyFailed, fmt.Sprintf("the test restore timed out after %s", r.drillTimeout()), nil), nil
	case err != nil:
		return verdict(VerifyFailed, "the test restore failed: "+err.Error(), nil), nil
	case !countsMatch(*info.Counts, found):
		return verdict(VerifyFailed, fmt.Sprintf("the copy holds %d tables and ~%d rows, the dump had %d and ~%d",
			found.Tables, found.RowsEstimate, info.Counts.Tables, info.Counts.RowsEstimate), &found), nil
	}
	return verdict(VerifyVerified, note, &found), nil
}

func (r *Runner) drillTimeout() time.Duration {
	if r.cfg.DrillTimeout != 0 {
		return r.cfg.DrillTimeout
	}
	return DrillTimeout
}

func (r *Runner) setVerify(j *job, res VerifyResult) {
	r.mu.Lock()
	j.Verify = res
	r.mu.Unlock()
}

// storeVerify writes the drill's record beside the manifest, replacing any
// older one.
func (r *Runner) storeVerify(ctx context.Context, j *job, id string, v Verify) error {
	key, err := NewKey(r.cfg.Store.BoxID(), "service", j.Subject, id, verifyFile)
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	_, err = j.req.Dest.Put(ctx, key, bytes.NewReader(data))
	return err
}

// putVerify stores the drill's record of a new backup. The backup is complete
// without it, so a failure is logged and the backup reads as not yet checked.
func (r *Runner) putVerify(ctx context.Context, j *job, id string, v Verify) {
	if err := r.storeVerify(ctx, j, id, v); err != nil {
		r.logf("backup: job %s: could not store the test restore's result: %v", j.ID, err)
	}
}
