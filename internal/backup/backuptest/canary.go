// Package backuptest is the secrets canary: plant known secret values, run
// code that touches an output surface, and fail if a planted value shows up
// on any surface that was captured.
package backuptest

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
)

// Leak is one planted value found on one captured surface.
type Leak struct {
	Secret  string // the name it was planted under
	Surface string
	Form    string // how it appeared: raw, hex, base64, ...
}

// Canary holds one test's planted values and the output captured so far.
type Canary struct {
	errorf func(format string, args ...any)

	mu       sync.Mutex
	secrets  map[string][]byte
	surfaces map[string]*bytes.Buffer
}

// New returns a Canary that reports leaks on t.
func New(t testing.TB) *Canary {
	t.Helper()
	return &Canary{
		errorf:   t.Errorf,
		secrets:  map[string][]byte{},
		surfaces: map[string]*bytes.Buffer{},
	}
}

// Plant generates a recognisable secret, NC-CANARY-<16 hex>, and watches for
// it. Each name gets its own value, so a hit says which asset leaked.
func (c *Canary) Plant(name string) string {
	var b [8]byte
	_, _ = rand.Read(b[:]) // never fails since Go 1.24
	v := "NC-CANARY-" + hex.EncodeToString(b[:])
	c.Watch(name, []byte(v))
	return v
}

// Watch registers a value the code under test generated itself, such as a
// signing key, so that it is scanned for like a planted one.
func (c *Canary) Watch(name string, value []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.secrets[name] = append([]byte(nil), value...)
}

// Writer returns the buffer for a named surface, for log.SetOutput and
// similar. Writing to it is safe from several goroutines.
func (c *Canary) Writer(surface string) io.Writer {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.surfaces[surface] == nil {
		c.surfaces[surface] = &bytes.Buffer{}
	}
	return &lockedWriter{c: c, buf: c.surfaces[surface]}
}

type lockedWriter struct {
	c   *Canary
	buf *bytes.Buffer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.c.mu.Lock()
	defer w.c.mu.Unlock()
	return w.buf.Write(p)
}

// Capture adds output to a surface.
func (c *Canary) Capture(surface string, data []byte) {
	_, _ = c.Writer(surface).Write(data) // a buffer write cannot fail
}

// CaptureString is Capture for a string, such as an error's text.
func (c *Canary) CaptureString(surface, s string) { c.Capture(surface, []byte(s)) }

// CaptureDir adds every file under root as a surface named by its path,
// and the path itself, since a name can leak as well as a body. Entries in
// skip are slash-separated paths relative to root that are left out, for the
// stores that are meant to hold a secret.
func (c *Canary) CaptureDir(root string, skip ...string) {
	omit := map[string]bool{}
	for _, s := range skip {
		omit[s] = true
	}
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			c.errorf("canary: cannot read %s: %v", p, err)
			return nil
		}
		rel, rerr := filepath.Rel(root, p)
		if rerr != nil || rel == "." {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if omit[rel] {
			return nil
		}
		c.CaptureString(rel, rel)
		if d.Type().IsRegular() {
			if data, rerr := os.ReadFile(p); rerr == nil {
				c.Capture(rel, data)
			} else {
				c.errorf("canary: cannot read %s: %v", p, rerr)
			}
		}
		return nil
	})
}

// Leaks returns every planted value found on a captured surface, in a stable
// order.
func (c *Canary) Leaks() []Leak {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []Leak
	for sname, buf := range c.surfaces {
		for name, v := range c.secrets {
			if form := find(buf.Bytes(), v); form != "" {
				out = append(out, Leak{Secret: name, Surface: sname, Form: form})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Surface != b.Surface {
			return a.Surface < b.Surface
		}
		return a.Secret < b.Secret
	})
	return out
}

// Check fails the test once per leak.
func (c *Canary) Check() {
	for _, l := range c.Leaks() {
		c.errorf("secret %q leaked into %s (as %s)", l.Secret, l.Surface, l.Form)
	}
}

// find reports how v appears in data, or "" if it does not.
func find(data, v []byte) string {
	if len(v) == 0 {
		return ""
	}
	for _, f := range forms(v) {
		if bytes.Contains(data, f.b) {
			return f.name
		}
	}
	return ""
}

type form struct {
	name string
	b    []byte
}

// forms lists the shapes a value can take on the way out. The same bytes
// inside a larger blob encode differently at each of the three base64
// alignments, so each is tried, keeping only the characters that depend on
// the value's own bytes and not on its neighbours.
func forms(v []byte) []form {
	out := []form{{"raw", v}, {"hex", []byte(hex.EncodeToString(v))}}
	for name, enc := range map[string]*base64.Encoding{"base64": base64.RawStdEncoding, "base64url": base64.RawURLEncoding} {
		for off := range 3 {
			s := enc.EncodeToString(append(make([]byte, off), v...))
			lo, hi := 0, len(s)
			for lo < hi && 6*lo/8 < off {
				lo++
			}
			for hi > lo && (6*(hi-1)+5)/8 >= off+len(v) {
				hi--
			}
			// A shorter run would match unrelated text.
			if hi-lo >= 8 {
				out = append(out, form{name, []byte(s[lo:hi])})
			}
		}
	}
	return out
}
