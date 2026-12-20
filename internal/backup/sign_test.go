package backup

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"
)

func openStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "backups.json"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func manifestKey(t *testing.T, m Manifest) string {
	t.Helper()
	k, err := Key(m.BoxID, m.Kind, m.Subject, m.ID, "manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// signed returns a manifest, its bytes, and a signature from s.
func signed(t *testing.T, s *Store) (Manifest, []byte, []byte) {
	t.Helper()
	m := vmManifest()
	data := encodeOrFail(t, m)
	sig, err := s.Sign(data)
	if err != nil {
		t.Fatal(err)
	}
	return m, data, sig
}

func TestSign_RoundTrip(t *testing.T) {
	s := openStore(t)
	m, data, sig := signed(t, s)
	pub, err := s.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	got, err := Check(pub, data, sig, manifestKey(t, m))
	if err != nil {
		t.Fatalf("Check = %v", err)
	}
	if got.ID != m.ID {
		t.Errorf("Check returned id %q, want %q", got.ID, m.ID)
	}

	reopened, err := Open(s.file.Path())
	if err != nil {
		t.Fatal(err)
	}
	if pub2, _ := reopened.PublicKey(); !bytes.Equal(pub, pub2) {
		t.Error("the signing key changed across a reopen")
	}

	other := openStore(t)
	otherPub, _ := other.PublicKey()
	if _, err = Check(otherPub, data, sig, manifestKey(t, m)); !errors.Is(err, ErrBadSignature) {
		t.Errorf("a manifest from another box: Check = %v, want ErrBadSignature", err)
	}
}

func TestRestore_RefusesTamperedManifest(t *testing.T) {
	s := openStore(t)
	m, data, sig := signed(t, s)
	pub, _ := s.PublicKey()
	// The flip leaves the JSON valid, so only the signature can catch it.
	tampered := bytes.Replace(data, []byte("closet"), []byte("closat"), 1)
	if _, err := Decode(tampered); err != nil {
		t.Fatalf("test setup: tampered manifest no longer parses: %v", err)
	}
	if _, err := Check(pub, tampered, sig, manifestKey(t, m)); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("Check = %v, want ErrBadSignature", err)
	}
	if _, err := Check(pub, data, nil, manifestKey(t, m)); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("unsigned: Check = %v, want ErrBadSignature", err)
	}
}

func TestRestore_RefusesIDMismatch(t *testing.T) {
	s := openStore(t)
	m, data, sig := signed(t, s)
	pub, _ := s.PublicKey()
	moved := m
	moved.ID = "20261203T020012Z-aaaa"
	if _, err := Check(pub, data, sig, manifestKey(t, moved)); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("Check in another backup's folder = %v, want ErrBadSignature", err)
	}
}

// source serves a different body on each open.
func source(bodies ...string) func() (io.ReadCloser, error) {
	n := 0
	return func() (io.ReadCloser, error) {
		b := bodies[min(n, len(bodies)-1)]
		n++
		return io.NopCloser(strings.NewReader(b)), nil
	}
}

func fileOf(name, body string) File {
	sum := sha256.Sum256([]byte(body))
	return File{Name: name, Bytes: int64(len(body)), SHA256: hex.EncodeToString(sum[:])}
}

func TestRestore_RefusesSwappedFile(t *testing.T) {
	f := fileOf("vda.qcow2", "genuine disk!")
	var staged bytes.Buffer
	// Same length, so the size check cannot be what catches it.
	err := Stage(source("swapped disk!"), &staged, f)
	if !errors.Is(err, ErrDamaged) {
		t.Fatalf("Stage = %v, want ErrDamaged", err)
	}
	if !strings.Contains(err.Error(), "vda.qcow2") {
		t.Errorf("error does not name the file: %v", err)
	}
	if err = Stage(source("genuine disk!"), &staged, f); err != nil {
		t.Errorf("Stage of the right bytes = %v", err)
	}
}

func TestRestore_VerifiesTheBytesItUses(t *testing.T) {
	f := fileOf("vda.qcow2", "genuine disk!")
	var staged bytes.Buffer
	// The first read is what lands in staging; only the second is genuine.
	err := Stage(source("evil  disk!!!", "genuine disk!"), &staged, f)
	got := sha256.Sum256(staged.Bytes())
	if err == nil && hex.EncodeToString(got[:]) != f.SHA256 {
		t.Fatalf("Stage accepted %q into staging, which does not match the manifest", staged.String())
	}
}
