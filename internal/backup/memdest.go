package backup

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sort"
	"strings"
	"sync"
)

// ErrInjected is the failure MemDestination.FailAfter produces.
var ErrInjected = errors.New("backup: injected destination failure")

// MemDestination is an in-memory Destination that can be made to fail, for
// tests of everything that writes backups. It is exported because the api
// package's tests need it too.
type MemDestination struct {
	place Placement

	mu          sync.Mutex // guards everything below
	objs        map[string][]byte
	budget      int64 // bytes Put may still accept, when limited
	limited     bool
	unreachable bool
	free, total int64
	spaceKnown  bool
}

// NewMemDestination returns an empty destination reporting place.
func NewMemDestination(place Placement) *MemDestination {
	return &MemDestination{place: place, objs: make(map[string][]byte)}
}

// FailAfter lets n more bytes be stored in total; the Put that crosses the
// line fails and stores nothing, like a disk that fills mid-backup. A
// negative n removes the limit.
func (m *MemDestination) FailAfter(n int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.budget, m.limited = n, n >= 0
}

// Unreachable makes every call fail with ErrUnreachable while on is true.
func (m *MemDestination) Unreachable(on bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.unreachable = on
}

// SetSpace makes Space report free and total instead of "unknown".
func (m *MemDestination) SetSpace(free, total int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.free, m.total, m.spaceKnown = free, total, true
}

// reach is the check at the start of every call.
func (m *MemDestination) reach(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.unreachable {
		return ErrUnreachable
	}
	return nil
}

// ctxReader stops a copy when its context ends, as a network client would.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// Put implements Destination.
func (m *MemDestination) Put(ctx context.Context, key ObjectKey, r io.Reader) (int64, error) {
	path, err := key.Path()
	if err != nil {
		return 0, err
	}
	if err = m.reach(ctx); err != nil {
		return 0, err
	}
	m.mu.Lock()
	budget, limited := m.budget, m.limited
	m.mu.Unlock()

	src := io.Reader(ctxReader{ctx, r})
	if limited {
		src = io.LimitReader(src, budget+1) // the extra byte shows the budget was crossed
	}
	var buf bytes.Buffer
	n, err := io.Copy(&buf, src)
	if err != nil {
		return n, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if limited {
		if n > budget {
			m.budget = 0
			return budget, ErrInjected
		}
		m.budget -= n
	}
	m.objs[path] = buf.Bytes()
	return n, nil
}

// Get implements Destination.
func (m *MemDestination) Get(ctx context.Context, key ObjectKey) (io.ReadCloser, error) {
	path, err := key.Path()
	if err != nil {
		return nil, err
	}
	if err = m.reach(ctx); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.objs[path]
	if !ok {
		return nil, ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

// List implements Destination.
func (m *MemDestination) List(ctx context.Context, prefix ObjectPrefix) ([]Object, error) {
	pre, err := prefix.Path()
	if err != nil {
		return nil, err
	}
	if err = m.reach(ctx); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Object
	for name, b := range m.objs {
		k, err := ParseKey(name)
		if err != nil || !strings.HasPrefix(name, pre) {
			continue
		}
		out = append(out, Object{Key: k, Size: int64(len(b))})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key.s < out[j].Key.s })
	return out, nil
}

// Delete implements Destination.
func (m *MemDestination) Delete(ctx context.Context, key ObjectKey) error {
	path, err := key.Path()
	if err != nil {
		return err
	}
	if err = m.reach(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objs, path)
	return nil
}

// Space implements Destination.
func (m *MemDestination) Space(ctx context.Context) (int64, int64, bool, error) {
	if err := m.reach(ctx); err != nil {
		return 0, 0, false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.free, m.total, m.spaceKnown, nil
}

// Locate implements Destination.
func (m *MemDestination) Locate() Placement { return m.place }
