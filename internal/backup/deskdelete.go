//go:build !windows

package backup

import (
	"context"
	"errors"
	"fmt"
	"sort"
)

// Held is what one destination holds of one subject.
type Held struct {
	Backups int   `json:"backups"`
	Bytes   int64 `json:"bytes"`
	// OldestUnix is when the oldest finished backup was started, 0 for none.
	OldestUnix int64 `json:"oldest_unix"`
}

// DeleteResult says what DeleteSubject did.
type DeleteResult struct {
	// Deleted counts finished backups removed.
	Deleted int
	// Left names the destinations that still hold some of the subject's
	// backups, because they could not be read or a delete failed.
	Left []string
}

// DeleteSubject removes every backup of a subject from every destination,
// each manifest first. A destination that cannot be reached keeps its backups
// and is reported in Left; once none is left the subject's records go too, or
// it would list as a subject with nothing.
func (d *Desk) DeleteSubject(ctx context.Context, kind, name string) (DeleteResult, error) {
	var res DeleteResult
	if err := CheckName(kind, name); err != nil {
		return res, err
	}
	if d.r.Busy(kind, name) {
		return res, ErrBusy
	}
	prefix, err := NewPrefix(d.cfg.Store.BoxID(), kind, name)
	if err != nil {
		return res, err
	}
	ctx, cancel := d.bound(ctx)
	defer cancel()
	names, dests := d.destinations()
	for _, n := range names {
		objs, lerr := dests[n].List(ctx, prefix)
		// A listing that was cut short is deleted as far as it goes and the
		// destination is reported as left, so the rest is deleted next time
		// and the subject's records are not dropped while backups remain.
		cut := errors.Is(lerr, ErrTruncated)
		if lerr != nil && !cut {
			res.Left = append(res.Left, n)
			continue
		}
		files, manifests := groupFiles(objs)
		ids := make([]string, 0, len(files))
		for id := range files {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		failed := cut
		for _, id := range ids {
			if derr := deleteBackup(ctx, dests[n], files[id]); derr != nil {
				failed = true
				continue
			}
			if _, finished := manifests[id]; finished {
				res.Deleted++
			}
		}
		if failed {
			res.Left = append(res.Left, n)
		}
	}
	if res.Deleted > 0 {
		// The feed is the audit trail: it must say that history was deleted,
		// even when a destination kept some of it.
		noun := "backups"
		if res.Deleted == 1 {
			noun = "backup"
		}
		d.r.emit(LevelInfo, KindDeleted, name, "backups were deleted", fmt.Sprintf("%d %s", res.Deleted, noun))
	}
	if len(res.Left) > 0 {
		return res, nil
	}
	key := kind + "/" + name
	return res, d.cfg.Store.Update(func(st *State) error {
		delete(st.Status, key)
		delete(st.Undo, key)
		return nil
	})
}
