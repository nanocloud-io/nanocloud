package backup

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"strings"
	"testing"
)

func TestRedact_ScrubsSeededValues(t *testing.T) {
	const pw = "s3cr3t-Pa55w0rd"
	r := NewRedactor([]byte(pw))
	got := r.String("psql: password authentication failed for " + pw + " (again: " + pw + ")")
	if strings.Contains(got, pw) {
		t.Errorf("redacted line still carries the secret: %s", got)
	}
	if !strings.Contains(got, "password authentication failed") {
		t.Errorf("redaction ate the message: %s", got)
	}
	if r.String("nothing to hide") != "nothing to hide" {
		t.Error("a line with no secret was changed")
	}
}

func TestRedact_ScrubsEncodings(t *testing.T) {
	raw := []byte("k\x00\xffey/+bytes=with\"quote")
	forms := map[string]string{
		"hex":       hex.EncodeToString(raw),
		"base64":    base64.StdEncoding.EncodeToString(raw),
		"base64url": base64.URLEncoding.EncodeToString(raw),
		"rawb64":    base64.RawStdEncoding.EncodeToString(raw),
		"query":     url.QueryEscape(string(raw)),
	}
	r := NewRedactor(raw)
	for name, form := range forms {
		if got := r.String("failed: " + form); strings.Contains(got, form) {
			t.Errorf("%s form survived: %s", name, got)
		}
	}
}

func TestRedact_ScrubsJSONEscapedValues(t *testing.T) {
	const pw = `pa"ss\word<1>`
	body, err := json.Marshal(map[string]string{"error": "bad " + pw})
	if err != nil {
		t.Fatal(err)
	}
	if got := NewRedactor([]byte(pw)).String(string(body)); strings.Contains(got, `pa\"ss`) {
		t.Errorf("the JSON-escaped secret survived: %s", got)
	}
}

func TestRedact_ScrubsURLCredentials(t *testing.T) {
	r := NewRedactor() // nothing seeded: these must go by shape alone
	for _, in := range []string{
		"Get https://AKIAEXAMPLE:wJalrXUtn@s3.example.com/bucket: 403",
		"dial: sftp://backup:hunter2@nas.lan:22/x",
		"GET /b?X-Amz-Signature=deadbeef&prefix=a",
		"GET /b?prefix=a&secret=hunter2",
		"GET /b?Password=hunter2#frag",
	} {
		got := r.String(in)
		for _, leak := range []string{"wJalrXUtn", "AKIAEXAMPLE", "hunter2", "deadbeef"} {
			if strings.Contains(got, leak) {
				t.Errorf("%q still carries %q: %s", in, leak, got)
			}
		}
	}
	// What is not a credential stays readable.
	if got := r.String("Get https://s3.example.com/bucket?prefix=a: 403"); !strings.Contains(got, "s3.example.com/bucket?prefix=a") {
		t.Errorf("a plain URL was mangled: %s", got)
	}
}

func TestRedact_ErrorScrubsAndKeepsTheChain(t *testing.T) {
	const pw = "s3cr3t-Pa55w0rd"
	r := NewRedactor([]byte(pw))
	inner := fmt.Errorf("pg_dump said %s: %w", pw, fs.ErrPermission)
	got := r.Error(fmt.Errorf("backup db: %w", inner))
	if strings.Contains(got.Error(), pw) {
		t.Errorf("error text carries the secret: %v", got)
	}
	if !errors.Is(got, fs.ErrPermission) {
		t.Error("redaction cut the error chain, so callers can no longer errors.Is it")
	}
	if r.Error(nil) != nil {
		t.Error("Error(nil) is not nil")
	}
	clean := errors.New("disk full")
	if r.Error(clean) != clean {
		t.Error("an error with nothing to hide was rewrapped")
	}
}

func TestRedact_IgnoresValuesTooShortToProtectAnything(t *testing.T) {
	r := NewRedactor(nil, []byte(""), []byte("ab"))
	const line = "database backup of tab"
	if got := r.String(line); got != line {
		t.Errorf("a short or empty secret rewrote the line: %q", got)
	}
}

func TestRedact_SeedsFromTheStore(t *testing.T) {
	s := openStore(t)
	if err := s.Update(func(st *State) error {
		st.Keys = map[string]secret{"s3": secret("store-held-secret-value")}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	st, err := s.Load()
	if err != nil {
		t.Fatal(err)
	}
	r := NewRedactor()
	r.Seed(st)
	if got := r.String("x store-held-secret-value y"); strings.Contains(got, "store-held-secret-value") {
		t.Errorf("a stored key was not redacted: %s", got)
	}
}
