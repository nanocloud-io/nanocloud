//go:build !windows

package backup

import (
	"context"
	"errors"
	"time"
)

// dropTimeout bounds one request to drop a copy.
const dropTimeout = 5 * time.Minute

// What Replace does to a database that is being replaced: swap it for the new
// one in a single step that can be rolled back, or drop it first.
const (
	ReplaceSwap   = "swap"
	ReplaceWindow = "window"
)

// ErrNoUndo means the subject has no restore to take back.
var ErrNoUndo = errors.New("backup: there is no restore to undo")

const (
	undoGoneText    = "The backup taken before that restore is gone or can't be trusted any more, so it can't be undone."
	modeUnavailable = "That way of restoring is not available in this version yet."
)

// RestoreStarted is what a restore request answers with: its job and, for a
// copy, the name the copy is being made under.
type RestoreStarted struct {
	Job  string `json:"job"`
	Copy string `json:"copy,omitempty"`
}

// find returns the destination that holds backup id of a subject with a
// manifest this box signed. A backup that is there but cannot be vouched for
// is refused in words rather than reported as missing.
func (d *Desk) find(ctx context.Context, kind, name, id string) (Destination, string, Manifest, error) {
	st, err := d.cfg.Store.Load()
	if err != nil {
		return nil, "", Manifest{}, err
	}
	var refused error
	names, dests := d.destinations()
	for _, n := range names {
		m, rerr := readSigned(ctx, dests[n], publicKey(st), d.cfg.Store.BoxID(), kind, name, id)
		switch {
		case ctx.Err() != nil:
			return nil, "", Manifest{}, ctx.Err()
		case rerr == nil:
			return dests[n], n, m, nil
		case errors.Is(rerr, ErrNotFound):
		case errors.Is(rerr, ErrFormatTooNew):
			refused = PolicyRefused{Reason: tooNewText}
		default:
			refused = PolicyRefused{Reason: untrustedText}
		}
	}
	if refused != nil {
		return nil, "", Manifest{}, refused
	}
	return nil, "", Manifest{}, ErrBackupUnknown
}

// Restore queues the restore of one finished backup, in mode ModeReplace or
// ModeCopy. A replace takes a backup of what it replaces first, which is why
// it may be asked of a token; it never waits for the job and is refused while
// the subject has another.
func (d *Desk) Restore(ctx context.Context, kind, name, id, mode string) (RestoreStarted, error) {
	if err := CheckName(kind, name); err != nil {
		return RestoreStarted{}, err
	}
	if kind == "vm" {
		return RestoreStarted{}, PolicyRefused{Reason: VMUnavailable}
	}
	if !ValidID(id) {
		return RestoreStarted{}, errors.New("backup: not a backup id")
	}
	if mode != ModeReplace && mode != ModeCopy {
		return RestoreStarted{}, PolicyRefused{Reason: modeUnavailable}
	}
	ctx, cancel := d.bound(ctx)
	defer cancel()
	dest, destName, m, err := d.find(ctx, kind, name, id)
	if err != nil {
		return RestoreStarted{}, err
	}
	if kerr := checkKind(d.r.cfg.Restorer, name, m); kerr != nil {
		return RestoreStarted{}, PolicyRefused{Reason: kerr.Error()}
	}
	req := Request{Kind: kind, Subject: name, Trigger: TriggerManual, RestoreID: id, Mode: mode,
		Dest: dest, DestName: destName, IfIdle: true}
	if mode == ModeCopy {
		if m.Spec.ServiceSpec == nil {
			return RestoreStarted{}, PolicyRefused{Reason: untrustedText}
		}
		req.CopyName = NewCopyName(m.Spec.Params["database"], d.cfg.Now())
	}
	job, err := d.r.Submit(req)
	if err != nil {
		return RestoreStarted{}, err
	}
	return RestoreStarted{Job: job, Copy: req.CopyName}, nil
}

// UndoRestore queues the restore of the backup the last restore of a subject
// took first. That is a replace like any other, so it takes its own backup and
// can be undone in turn.
func (d *Desk) UndoRestore(ctx context.Context, kind, name string) (string, error) {
	if err := CheckName(kind, name); err != nil {
		return "", err
	}
	if kind == "vm" {
		return "", PolicyRefused{Reason: VMUnavailable}
	}
	st, err := d.cfg.Store.Load()
	if err != nil {
		return "", err
	}
	rec, ok := st.Undo[kind+"/"+name]
	if !ok {
		return "", ErrNoUndo
	}
	ctx, cancel := d.bound(ctx)
	defer cancel()
	var m Manifest
	dest, err := d.Get(rec.Destination)
	if err == nil {
		m, err = readSigned(ctx, dest, publicKey(st), d.cfg.Store.BoxID(), kind, name, rec.BackupID)
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil {
		return "", PolicyRefused{Reason: undoGoneText}
	}
	if kerr := checkKind(d.r.cfg.Restorer, name, m); kerr != nil {
		return "", PolicyRefused{Reason: kerr.Error()}
	}
	return d.r.Submit(Request{Kind: kind, Subject: name, Trigger: TriggerManual, RestoreID: rec.BackupID, Mode: ModeUndo,
		Dest: dest, DestName: rec.Destination, IfIdle: true})
}

// DropCopy removes a database a restore made. Only a name NewCopyName could
// have made is accepted, so this cannot be pointed at the live database.
func (d *Desk) DropCopy(ctx context.Context, kind, name, db string) error {
	if err := CheckName(kind, name); err != nil {
		return err
	}
	if kind != "service" || !ValidCopyName(db) {
		return errors.New("backup: that is not a copy a restore made")
	}
	ctx, cancel := context.WithTimeout(ctx, dropTimeout)
	defer cancel()
	return d.r.cfg.Restorer.DropCopy(ctx, name, db)
}
