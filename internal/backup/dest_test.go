package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"testing"
)

func newMem(t *testing.T) (Destination, plantFunc) {
	t.Helper()
	m := NewMemDestination(Placement{Level: 1})
	return m, func(t *testing.T, raw string, data []byte) {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.objs[raw] = data
	}
}

func TestMemDestination_Contract(t *testing.T) { testDestination(t, newMem) }

func TestHashingWriter_MatchesSHA256(t *testing.T) {
	data := bytes.Repeat([]byte("nano-cloud "), 100000)
	d := NewMemDestination(Placement{Level: 1})
	pr, pw := io.Pipe()
	hw := NewHashingWriter(pw)
	go func() {
		// Odd chunk sizes, so the sum cannot depend on how writes are split.
		var err error
		for rest := data; len(rest) > 0 && err == nil; {
			n := min(len(rest), 4093)
			_, err = hw.Write(rest[:n])
			rest = rest[n:]
		}
		pw.CloseWithError(err)
	}()
	k := tKey(t, "web", "vda.qcow2")
	got, err := d.Put(context.Background(), k, pr)
	if err != nil {
		t.Fatal(err)
	}
	n, sum := hw.Sum()
	want := sha256.Sum256(data)
	if got != int64(len(data)) || n != got || sum != hex.EncodeToString(want[:]) {
		t.Fatalf("Put=%d writer=%d sum=%s; want %d and %x", got, n, sum, len(data), want)
	}
}

func TestMemDestination_FailAfter(t *testing.T) {
	ctx := context.Background()
	d := NewMemDestination(Placement{Level: 1})
	d.FailAfter(10)
	a, b := tKey(t, "web", "vda.qcow2"), tKey(t, "web", "vdb.qcow2")
	if _, err := d.Put(ctx, a, strings.NewReader("123456")); err != nil {
		t.Fatal(err)
	}
	n, err := d.Put(ctx, b, strings.NewReader("123456"))
	if !errors.Is(err, ErrInjected) || n != 4 {
		t.Fatalf("Put = %d, %v; want 4 and ErrInjected", n, err)
	}
	if _, err := d.Get(ctx, b); !errors.Is(err, ErrNotFound) {
		t.Errorf("the failed Put left an object: %v", err)
	}
	d.FailAfter(-1)
	if _, err := d.Put(ctx, b, strings.NewReader("123456")); err != nil {
		t.Errorf("Put after clearing the fault: %v", err)
	}
}

func TestMemDestination_Unreachable(t *testing.T) {
	ctx := context.Background()
	d := NewMemDestination(Placement{Level: 1})
	d.Unreachable(true)
	k := tKey(t, "web", "vda.qcow2")
	if _, err := d.Put(ctx, k, strings.NewReader("x")); !errors.Is(err, ErrUnreachable) {
		t.Errorf("Put = %v, want ErrUnreachable", err)
	}
	if _, _, _, err := d.Space(ctx); !errors.Is(err, ErrUnreachable) {
		t.Errorf("Space = %v, want ErrUnreachable", err)
	}
	d.Unreachable(false)
	if _, err := d.Put(ctx, k, strings.NewReader("x")); err != nil {
		t.Error(err)
	}
}

func TestMemDestination_Space(t *testing.T) {
	d := NewMemDestination(Placement{Level: 1})
	if _, _, known, _ := d.Space(context.Background()); known {
		t.Error("an unconfigured destination claims to know its free space")
	}
	d.SetSpace(7, 10)
	free, total, known, err := d.Space(context.Background())
	if err != nil || !known || free != 7 || total != 10 {
		t.Errorf("Space = %d, %d, %v, %v", free, total, known, err)
	}
}

func TestParseKey(t *testing.T) {
	good, err := Key(tBox, "vm", "web", tID, "manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	k, err := ParseKey(good)
	if err != nil {
		t.Fatal(err)
	}
	if p, _ := k.Path(); p != good {
		t.Errorf("round trip = %q, want %q", p, good)
	}
	base := "nanocloud/" + tBox + "/vm/web/" + tID
	for _, bad := range []string{
		"", good + "/", "/" + good, good + "/x", "other/" + tBox + "/vm/web/" + tID + "/manifest.json",
		base + "/../manifest.json", base + "/notes.txt", base + "/manifest.json\n",
	} {
		if _, err := ParseKey(bad); err == nil {
			t.Errorf("ParseKey(%q) accepted it", bad)
		}
	}
}

func TestComplete_NeedsManifest(t *testing.T) {
	ctx := context.Background()
	d := NewMemDestination(Placement{Level: 1})
	check := func(want bool) {
		t.Helper()
		got, err := Complete(ctx, d, tBox, "vm", "web", tID)
		if err != nil || got != want {
			t.Fatalf("Complete = %v, %v; want %v", got, err, want)
		}
	}
	check(false)
	tPut(t, d, tKey(t, "web", "vda.qcow2"), "disk")
	tPut(t, d, tKey(t, "web", "verify.json"), "{}")
	check(false) // data and a verify record are not the completion marker
	tPut(t, d, tKey(t, "web", "manifest.json"), "{}")
	check(true)
}
