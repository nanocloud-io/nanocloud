package backup

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Every key part comes from a request or from a manifest on a share others
// can write to, so each one is matched whole before anything is joined.
var (
	boxPattern = regexp.MustCompile(`^b-[0-9a-f]{6}$`)
	idPattern  = regexp.MustCompile(`^\d{8}T\d{6}Z-[0-9a-f]{4}$`)

	// Copies of the patterns the api and services packages create names
	// with; importing either from here would be a cycle once they call in.
	namePatterns = map[string]*regexp.Regexp{
		"vm":      regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,62}$`),
		"service": regexp.MustCompile(`^[a-z]([a-z0-9-]{0,38}[a-z0-9])?$`),
	}
	filePatterns = map[string]*regexp.Regexp{
		"vm":      regexp.MustCompile(`^(vd[a-z]\.qcow2|seed\.iso|nvram\.fd)(\.age)?$`),
		"service": regexp.MustCompile(`^(dump\.pgdump|dump\.sql\.gz)(\.age)?$`),
	}
)

// idLayout is UTC and fixed-width, so ids sort by the time they were taken.
const idLayout = "20060102T150405Z"

// NewID returns a backup id for a job started at t. The random suffix keeps
// two jobs in the same second apart without listing the destination first.
func NewID(t time.Time) string {
	b := make([]byte, 2)
	_, _ = rand.Read(b) // never fails since Go 1.24
	return t.UTC().Format(idLayout) + "-" + hex.EncodeToString(b)
}

// ValidID reports whether id is a backup id.
func ValidID(id string) bool { return idPattern.MatchString(id) }

// idTime is when the job that made id started.
func idTime(id string) (time.Time, bool) {
	if !ValidID(id) {
		return time.Time{}, false
	}
	t, err := time.Parse(idLayout, id[:len(idLayout)])
	return t, err == nil
}

// CheckName reports whether name is a valid subject name for kind.
func CheckName(kind, name string) error {
	p, ok := namePatterns[kind]
	if !ok {
		return fmt.Errorf("backup: unknown kind %q", kind)
	}
	if !p.MatchString(name) {
		return fmt.Errorf("backup: invalid %s name %q", kind, name)
	}
	return nil
}

// CheckFile reports whether name may be a data file in a backup of kind.
func CheckFile(kind, name string) error {
	p, ok := filePatterns[kind]
	if !ok {
		return fmt.Errorf("backup: unknown kind %q", kind)
	}
	if !p.MatchString(name) {
		return fmt.Errorf("backup: file %q is not allowed in a %s backup", name, kind)
	}
	return nil
}

// Key returns the slash-separated location of file inside a destination:
// nanocloud/<box>/<kind>/<name>/<id>/<file>. Besides the kind's data files,
// file may be manifest.json or verify.json.
func Key(box, kind, name, id, file string) (string, error) {
	if !boxPattern.MatchString(box) {
		return "", fmt.Errorf("backup: invalid box id %q", box)
	}
	if err := CheckName(kind, name); err != nil {
		return "", err
	}
	if !ValidID(id) {
		return "", fmt.Errorf("backup: invalid backup id %q", id)
	}
	if file != "manifest.json" && file != SigFile && file != "verify.json" {
		if err := CheckFile(kind, file); err != nil {
			return "", err
		}
	}
	return strings.Join([]string{"nanocloud", box, kind, name, id, file}, "/"), nil
}
