package backup

import (
	"errors"
	"fmt"
	"io"

	"github.com/nanocloud-io/nanocloud/internal/storage"
)

const (
	// minReserve and the 5% below are what a job must leave free.
	minReserve = 5 << 30
	// MaxStagedBytes is the most one job stages, however much room the host
	// has: a dump bigger than this is a runaway, not a database.
	MaxStagedBytes = 1 << 40
	// checkEvery is how many bytes are written between two looks at the room
	// that is left, by Folder.Put and by staging alike.
	checkEvery = 256 << 20
)

// defaultReserve is the larger of 5 GiB and 5% of the filesystem.
func defaultReserve(total int64) int64 { return max(minReserve, total/20) }

// stageGuard is the writer a job's staged file is written through. What a
// guest dumps has no size anyone chose, and staging shares a disk with the
// VMs, so it stops the copy once the room the host has is used up, and again
// if the disk fills from some other cause while the copy runs.
type stageGuard struct {
	w       io.Writer
	space   func() (free, total int64, err error)
	reserve func(total int64) int64
	allowed int64
	every   int64
	n       int64
	since   int64
}

// guardStaging looks at the room under dir before anything is written. want is
// the size the file is known to have, or 0 when it is not known.
func (r *Runner) guardStaging(dir string, want int64) (*stageGuard, error) {
	g := &stageGuard{space: r.cfg.StagingSpace, reserve: r.cfg.StagingReserve, every: r.cfg.StageCheckEvery}
	if g.space == nil {
		g.space = func() (int64, int64, error) {
			free, total, err := storage.FreeSpace(dir)
			return int64(free), int64(total), err //nolint:gosec // disk sizes fit in int64
		}
	}
	if g.reserve == nil {
		g.reserve = defaultReserve
	}
	if g.every <= 0 {
		g.every = checkEvery
	}
	free, total, err := g.space()
	if err != nil {
		return nil, fmt.Errorf("the room on the host could not be checked, so nothing was staged: %w", err)
	}
	g.allowed = min(MaxStagedBytes, free-g.reserve(total))
	switch {
	case g.allowed <= 0:
		return nil, fmt.Errorf("the host has no room to stage a backup (%s free), so nothing was changed", sizeText(free))
	case want > g.allowed:
		return nil, fmt.Errorf("this backup is %s but the host has room to stage only %s, so nothing was changed", sizeText(want), sizeText(g.allowed))
	}
	return g, nil
}

func (g *stageGuard) Write(p []byte) (int, error) {
	if g.n+int64(len(p)) > g.allowed {
		return 0, fmt.Errorf("the backup is bigger than the room the host has for it (%s), so it was stopped", sizeText(g.allowed))
	}
	n, err := g.w.Write(p)
	g.n += int64(n)
	g.since += int64(n)
	if err != nil || g.since < g.every {
		return n, err
	}
	g.since = 0
	free, total, serr := g.space()
	switch {
	case serr != nil:
		return n, fmt.Errorf("the room on the host could not be checked, so the backup was stopped: %w", serr)
	case free < g.reserve(total):
		return n, errors.New("the host is running out of disk space (" + sizeText(free) + " free), so the backup was stopped")
	}
	return n, nil
}
