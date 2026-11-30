package backuptest

import (
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func surfaces(ls []Leak) string {
	var s []string
	for _, l := range ls {
		s = append(s, l.Surface+":"+l.Secret+":"+l.Form)
	}
	return strings.Join(s, " ")
}

func TestSecretsCanary_DetectsAPlantedLeak(t *testing.T) {
	c := New(t)
	v := c.Plant("s3")
	if !strings.HasPrefix(v, "NC-CANARY-") || len(v) != len("NC-CANARY-")+16 {
		t.Fatalf("planted %q, want NC-CANARY-<16 hex>", v)
	}
	log.New(c.Writer("log"), "", 0).Printf("upload failed: %s", v)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "README"), []byte("x "+v), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "clean"), []byte("nothing"), 0o600); err != nil {
		t.Fatal(err)
	}
	c.CaptureDir(dir)

	got := surfaces(c.Leaks())
	for _, want := range []string{"log:s3:raw", "README:s3:raw"} {
		if !strings.Contains(got, want) {
			t.Errorf("leaks = %q, missing %q", got, want)
		}
	}
	if strings.Contains(got, "clean:") {
		t.Errorf("leaks = %q, flagged a clean file", got)
	}
}

func TestSecretsCanary_DetectsEncodedLeaks(t *testing.T) {
	raw := []byte("0123456789abcdef-key-bytes")
	forms := map[string]string{
		"hex":       hex.EncodeToString(raw),
		"base64":    base64.StdEncoding.EncodeToString(raw),
		"base64url": base64.RawURLEncoding.EncodeToString(raw),
		// A secret inside a larger blob encodes differently at each offset.
		"offset1": base64.StdEncoding.EncodeToString(append([]byte("a"), append(raw, 'z')...)),
		"offset2": base64.StdEncoding.EncodeToString(append([]byte("ab"), append(raw, 'z')...)),
		"offset3": base64.StdEncoding.EncodeToString(append([]byte("abc"), append(raw, 'z')...)),
	}
	for name, out := range forms {
		t.Run(name, func(t *testing.T) {
			c := New(t)
			c.Watch("key", raw)
			c.CaptureString("out", "prefix "+out+" suffix")
			if len(c.Leaks()) == 0 {
				t.Errorf("a leak as %s was not found in %q", name, out)
			}
		})
	}
	t.Run("clean", func(t *testing.T) {
		c := New(t)
		c.Watch("key", raw)
		c.CaptureString("out", "[redacted] and nothing else")
		if got := surfaces(c.Leaks()); got != "" {
			t.Errorf("clean output flagged: %s", got)
		}
	})
}

func TestSecretsCanary_FindsALeakInAFileName(t *testing.T) {
	c := New(t)
	v := c.Plant("s3")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "backup-"+v), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	c.CaptureDir(dir)
	if len(c.Leaks()) == 0 {
		t.Error("a secret in a file name was not found")
	}
}

func TestSecretsCanary_CheckReportsEveryLeak(t *testing.T) {
	c := New(t)
	var reports []string
	c.errorf = func(f string, a ...any) { reports = append(reports, fmt.Sprintf(f, a...)) }
	c.CaptureString("clean", "ok")
	c.Check()
	if len(reports) != 0 {
		t.Fatalf("clean run reported %v", reports)
	}
	c.CaptureString("log", c.Plant("a")+" "+c.Plant("b"))
	c.Check()
	if len(reports) != 2 {
		t.Errorf("reports = %v, want one per leak", reports)
	}
}
