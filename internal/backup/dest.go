package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"strings"
)

var (
	// ErrNotFound is what Get returns for an object that is not there.
	ErrNotFound = errors.New("backup: object not found")
	// ErrBadKey is returned for a zero ObjectKey or ObjectPrefix.
	ErrBadKey = errors.New("backup: key was not built by NewKey")
	// ErrUnreachable means the destination could not be contacted. The runner
	// fails the job on it; it never redirects the backup elsewhere.
	ErrUnreachable = errors.New("backup: destination unreachable")
)

// ObjectKey is a location inside a destination. Its only field is
// unexported, so the only way to hold a non-zero one is NewKey or ParseKey,
// both of which go through Key: no destination method can be handed a path
// that skipped validation.
type ObjectKey struct{ s string }

// NewKey builds the key for one file of one backup. See Key for the rules.
func NewKey(box, kind, name, id, file string) (ObjectKey, error) {
	s, err := Key(box, kind, name, id, file)
	return ObjectKey{s}, err
}

// ParseKey is how a destination turns a name it found back into a key. It
// rebuilds the key from its parts, so a name nobody validated, such as one
// planted on a shared share, fails here.
func ParseKey(s string) (ObjectKey, error) {
	p := strings.Split(s, "/")
	if len(p) != 6 || p[0] != "nanocloud" {
		return ObjectKey{}, fmt.Errorf("backup: %q is not a backup key", s)
	}
	return NewKey(p[1], p[2], p[3], p[4], p[5])
}

// Path returns the slash-separated key, or ErrBadKey for the zero value.
// Implementations must take the path from here and nowhere else.
func (k ObjectKey) Path() (string, error) {
	if k.s == "" {
		return "", ErrBadKey
	}
	return k.s, nil
}

// ObjectPrefix selects the objects of one box, of one kind in it, or of one
// subject. Like ObjectKey it can only be built through validation.
type ObjectPrefix struct{ s string }

// NewPrefix returns the prefix for box, narrowed to kind when it is not empty,
// and to name when that is not empty either.
func NewPrefix(box, kind, name string) (ObjectPrefix, error) {
	if !boxPattern.MatchString(box) {
		return ObjectPrefix{}, fmt.Errorf("backup: invalid box id %q", box)
	}
	s := "nanocloud/" + box + "/"
	switch {
	case kind == "" && name == "":
	case kind == "":
		return ObjectPrefix{}, errors.New("backup: a subject name needs a kind")
	case name == "":
		if _, ok := namePatterns[kind]; !ok {
			return ObjectPrefix{}, fmt.Errorf("backup: unknown kind %q", kind)
		}
		s += kind + "/"
	default:
		if err := CheckName(kind, name); err != nil {
			return ObjectPrefix{}, err
		}
		s += kind + "/" + name + "/"
	}
	return ObjectPrefix{s}, nil
}

// Path returns the prefix, always ending in "/" so one subject's prefix
// cannot match another whose name starts the same, or ErrBadKey for the zero
// value, which would match everything.
func (p ObjectPrefix) Path() (string, error) {
	if p.s == "" {
		return "", ErrBadKey
	}
	return p.s, nil
}

// Object is one stored file.
type Object struct {
	Key  ObjectKey
	Size int64
}

// Placement says what a destination survives and whether it must be
// encrypted. It is a fact about the destination, computed by the code that
// builds it, never something a user declares.
type Placement struct {
	// Level is the protection level, 1 to 3 until an off-site destination exists.
	Level int
	// NonLocal means the data can leave this box's control, so it is encrypted.
	NonLocal bool
}

// Destination is where backups are kept. The runner, manifest and retention
// code use it and never look at what is behind it.
//
// Every implementation must: refuse zero keys with ErrBadKey (take paths only
// from Path); make a failed or cancelled Put leave the object as it was before;
// return ErrNotFound from Get for a missing object; succeed at Delete for one;
// and have List return only keys ParseKey accepts, in sorted order, because on
// a shared share any other name was chosen by someone else. testDestination
// holds each of these to account.
type Destination interface {
	// Put stores r at key and returns the bytes written. A manifest.json is
	// what marks a backup complete, so the runner Puts it last.
	Put(ctx context.Context, key ObjectKey, r io.Reader) (written int64, err error)
	Get(ctx context.Context, key ObjectKey) (io.ReadCloser, error)
	List(ctx context.Context, prefix ObjectPrefix) ([]Object, error)
	Delete(ctx context.Context, key ObjectKey) error
	// Space reports free and total bytes; known is false where the
	// destination cannot tell (S3), and free and total are then zero.
	Space(ctx context.Context) (free, total int64, known bool, err error)
	Locate() Placement
}

// Complete reports whether the backup id of a subject has its manifest.json
// in d. Nothing else marks a backup as finished.
func Complete(ctx context.Context, d Destination, box, kind, name, id string) (bool, error) {
	p, err := NewPrefix(box, kind, name)
	if err != nil {
		return false, err
	}
	want, err := Key(box, kind, name, id, "manifest.json")
	if err != nil {
		return false, err
	}
	objs, err := d.List(ctx, p)
	if err != nil {
		return false, err
	}
	for _, o := range objs {
		if s, _ := o.Key.Path(); s == want {
			return true, nil
		}
	}
	return false, nil
}

// HashingWriter passes writes through to w while counting and hashing them,
// so the size and sha256 recorded in the manifest are those of the bytes
// actually sent, not of a second read of what the destination now holds.
type HashingWriter struct {
	w io.Writer
	h hash.Hash
	n int64
}

// NewHashingWriter wraps w.
func NewHashingWriter(w io.Writer) *HashingWriter {
	h := sha256.New()
	return &HashingWriter{w: io.MultiWriter(w, h), h: h}
}

// Write implements io.Writer. After an error the sum is not meaningful.
func (hw *HashingWriter) Write(p []byte) (int, error) {
	n, err := hw.w.Write(p)
	hw.n += int64(n)
	return n, err
}

// Sum returns the byte count and lowercase hex sha256 of what was written.
func (hw *HashingWriter) Sum() (int64, string) {
	return hw.n, hex.EncodeToString(hw.h.Sum(nil))
}
