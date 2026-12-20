package backup

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
)

// minSecretLen is the shortest value that is redacted. A one-letter needle
// would rewrite every line it touches, and nothing that short protects
// anything.
const minSecretLen = 4

var (
	// userinfo is the user:password in scheme://user:password@host.
	userinfo = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://)[^/\s@]+@`)
	// credQuery is a query parameter whose value signs or authenticates.
	credQuery = regexp.MustCompile(`(?i)([?&](?:[a-z0-9_-]*(?:password|passwd|secret|token|signature|credential|api[_-]?key|access[_-]?key)[a-z0-9_-]*|key|sig)=)[^&\s"'#]*`)
)

// Redactor scrubs known secret values, in the shapes they take on the way
// out, and credential-bearing URL pieces, from any string that leaves the
// backup code. It is safe for concurrent use.
//
// shortcut: it can only remove what it was seeded with or what has the shape
// of a URL credential; a secret that was never registered is not found. The
// typed secret and the canary are the other two layers.
type Redactor struct {
	mu sync.RWMutex
	r  *strings.Replacer // nil until a value is seeded
	// seen avoids rebuilding the replacer for a value already registered.
	seen map[string]bool
}

// NewRedactor returns a redactor seeded with values.
func NewRedactor(values ...[]byte) *Redactor {
	r := &Redactor{seen: map[string]bool{}}
	r.Add(values...)
	return r
}

// Seed registers every key in st, so a key added later is covered by seeding
// again after the store changes.
func (r *Redactor) Seed(st State) {
	for _, k := range st.Keys {
		r.Add(k)
	}
}

// Add registers values; those shorter than minSecretLen are ignored.
func (r *Redactor) Add(values ...[]byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	changed := false
	for _, v := range values {
		if len(v) < minSecretLen || r.seen[string(v)] {
			continue
		}
		r.seen[string(v)] = true
		changed = true
	}
	if !changed {
		return
	}
	var needles []string
	for v := range r.seen {
		needles = append(needles, shapes([]byte(v))...)
	}
	// Longest first: the replacer takes the earlier pair at the same
	// position, so a value that contains another is removed whole.
	sort.Slice(needles, func(i, j int) bool {
		if len(needles[i]) != len(needles[j]) {
			return len(needles[i]) > len(needles[j])
		}
		return needles[i] < needles[j]
	})
	pairs := make([]string, 0, 2*len(needles))
	for _, n := range needles {
		pairs = append(pairs, n, redacted)
	}
	r.r = strings.NewReplacer(pairs...)
}

// shapes lists the ways a value may appear in text: as is, in hex and base64
// (what a key becomes when something prints its bytes), and escaped for a
// URL or a JSON string.
func shapes(v []byte) []string {
	s := string(v)
	out := []string{
		s, hex.EncodeToString(v),
		base64.StdEncoding.EncodeToString(v), base64.URLEncoding.EncodeToString(v),
		base64.RawStdEncoding.EncodeToString(v), base64.RawURLEncoding.EncodeToString(v),
		url.QueryEscape(s), url.PathEscape(s),
	}
	if j, err := json.Marshal(s); err == nil && len(j) > 2 {
		out = append(out, string(j[1:len(j)-1]))
	}
	return out
}

// String returns s with seeded values and URL credentials replaced by
// [redacted].
func (r *Redactor) String(s string) string {
	r.mu.RLock()
	rep := r.r
	r.mu.RUnlock()
	if rep != nil {
		s = rep.Replace(s)
	}
	s = userinfo.ReplaceAllString(s, "${1}"+redacted+"@")
	return credQuery.ReplaceAllString(s, "${1}"+redacted)
}

// Error returns err with its text redacted, still matching errors.Is and As
// against what it wraps. An error with nothing to hide is returned as is.
//
// The original stays reachable through Unwrap, so a caller must not print
// what it unwraps.
func (r *Redactor) Error(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if clean := r.String(msg); clean != msg {
		return &redactedError{msg: clean, err: err}
	}
	return err
}

type redactedError struct {
	msg string
	err error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.err }
