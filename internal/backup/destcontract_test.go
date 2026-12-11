package backup

import (
	"bytes"
	"context"
	"errors"
	"io"
	"reflect"
	"testing"
)

const (
	tBox = "b-0a1b2c"
	tID  = "20260101T000000Z-abcd"
)

// plantFunc puts raw, which need not be a valid key, where the destination
// would hold it, as someone with write access to a shared share could.
type plantFunc func(t *testing.T, raw string, data []byte)

func tKey(t *testing.T, name, file string) ObjectKey {
	t.Helper()
	k, err := NewKey(tBox, "vm", name, tID, file)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func tPrefix(t *testing.T, kind, name string) ObjectPrefix {
	t.Helper()
	p, err := NewPrefix(tBox, kind, name)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func tList(t *testing.T, d Destination, p ObjectPrefix) []string {
	t.Helper()
	objs, err := d.List(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, 0, len(objs))
	for _, o := range objs {
		s, err := o.Key.Path()
		if err != nil {
			t.Fatalf("List returned an unusable key: %v", err)
		}
		out = append(out, s)
	}
	return out
}

func tPut(t *testing.T, d Destination, k ObjectKey, data string) {
	t.Helper()
	if _, err := d.Put(context.Background(), k, bytes.NewReader([]byte(data))); err != nil {
		t.Fatal(err)
	}
}

type failingReader struct {
	data []byte
	err  error
}

func (r *failingReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, r.err
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

// testDestination is the contract every Destination must meet; the folder
// and S3 destinations run it too, so none can pass with weaker rules than
// the in-memory one the runner is tested against.
func testDestination(t *testing.T, newDest func(t *testing.T) (Destination, plantFunc)) {
	ctx := context.Background()

	t.Run("PutGetRoundTrip", func(t *testing.T) {
		d, _ := newDest(t)
		k := tKey(t, "web", "vda.qcow2")
		n, err := d.Put(ctx, k, bytes.NewReader([]byte("hello")))
		if err != nil || n != 5 {
			t.Fatalf("Put = %d, %v; want 5, nil", n, err)
		}
		tPut(t, d, k, "second") // a second Put replaces
		rc, err := d.Get(ctx, k)
		if err != nil {
			t.Fatal(err)
		}
		defer rc.Close() //nolint:errcheck // test read
		got, _ := io.ReadAll(rc)
		if string(got) != "second" {
			t.Fatalf("Get = %q, want second", got)
		}
	})

	t.Run("MissingObject", func(t *testing.T) {
		d, _ := newDest(t)
		k := tKey(t, "web", "vda.qcow2")
		if _, err := d.Get(ctx, k); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Get missing = %v, want ErrNotFound", err)
		}
		if err := d.Delete(ctx, k); err != nil {
			t.Fatalf("Delete missing = %v, want nil", err)
		}
		tPut(t, d, k, "x")
		if err := d.Delete(ctx, k); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Get(ctx, k); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Get after Delete = %v, want ErrNotFound", err)
		}
	})

	// The types are what make a key reachable only through Key(); the zero
	// values are the one way around that, so each method must refuse them.
	t.Run("ZeroValuesRefused", func(t *testing.T) {
		d, _ := newDest(t)
		var k ObjectKey
		if _, err := d.Put(ctx, k, bytes.NewReader([]byte("x"))); !errors.Is(err, ErrBadKey) {
			t.Errorf("Put(zero key) = %v, want ErrBadKey", err)
		}
		if _, err := d.Get(ctx, k); !errors.Is(err, ErrBadKey) {
			t.Errorf("Get(zero key) = %v, want ErrBadKey", err)
		}
		if err := d.Delete(ctx, k); !errors.Is(err, ErrBadKey) {
			t.Errorf("Delete(zero key) = %v, want ErrBadKey", err)
		}
		// A zero prefix would match everything, including names nobody validated.
		if _, err := d.List(ctx, ObjectPrefix{}); !errors.Is(err, ErrBadKey) {
			t.Errorf("List(zero prefix) = %v, want ErrBadKey", err)
		}
	})

	t.Run("FailedPutLeavesNothing", func(t *testing.T) {
		d, _ := newDest(t)
		fresh, old := tKey(t, "web", "vda.qcow2"), tKey(t, "web", "vdb.qcow2")
		tPut(t, d, old, "old")
		boom := errors.New("boom")
		if _, err := d.Put(ctx, fresh, &failingReader{data: []byte("part"), err: boom}); !errors.Is(err, boom) {
			t.Fatalf("Put = %v, want the reader's error", err)
		}
		if _, err := d.Put(ctx, old, &failingReader{data: []byte("part"), err: boom}); err == nil {
			t.Fatal("overwriting Put with a failing reader succeeded")
		}
		if _, err := d.Get(ctx, fresh); !errors.Is(err, ErrNotFound) {
			t.Errorf("a failed Put left an object: %v", err)
		}
		rc, err := d.Get(ctx, old)
		if err != nil {
			t.Fatal(err)
		}
		defer rc.Close() //nolint:errcheck // test read
		if got, _ := io.ReadAll(rc); string(got) != "old" {
			t.Errorf("a failed overwrite changed the object to %q", got)
		}
	})

	t.Run("CancelledContext", func(t *testing.T) {
		d, _ := newDest(t)
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		k := tKey(t, "web", "vda.qcow2")
		if _, err := d.Put(cctx, k, bytes.NewReader([]byte("x"))); err == nil {
			t.Error("Put with a cancelled context succeeded")
		}
		if _, err := d.Get(ctx, k); !errors.Is(err, ErrNotFound) {
			t.Errorf("a cancelled Put left an object: %v", err)
		}
	})

	t.Run("ListIsScopedAndSorted", func(t *testing.T) {
		d, _ := newDest(t)
		tPut(t, d, tKey(t, "web", "vdb.qcow2"), "1")
		tPut(t, d, tKey(t, "web", "vda.qcow2"), "1")
		tPut(t, d, tKey(t, "web2", "vda.qcow2"), "1")
		sk, err := NewKey(tBox, "service", "pg", tID, "dump.pgdump")
		if err != nil {
			t.Fatal(err)
		}
		tPut(t, d, sk, "1")

		pre := "nanocloud/" + tBox + "/vm/"
		// "web" must not match "web2": the prefix ends at a separator.
		want := []string{pre + "web/" + tID + "/vda.qcow2", pre + "web/" + tID + "/vdb.qcow2"}
		if got := tList(t, d, tPrefix(t, "vm", "web")); !reflect.DeepEqual(got, want) {
			t.Errorf("List(web) = %v, want %v", got, want)
		}
		if got := tList(t, d, tPrefix(t, "", "")); len(got) != 4 {
			t.Errorf("List(box) = %v, want all 4", got)
		}
		if got := tList(t, d, tPrefix(t, "service", "")); len(got) != 1 {
			t.Errorf("List(service) = %v, want 1", got)
		}
	})

	// On a shared share anyone with write access picks the names, so List
	// must hand back only what Key() could have produced.
	t.Run("ListHidesNamesItDidNotMake", func(t *testing.T) {
		d, plant := newDest(t)
		good := tKey(t, "web", "vda.qcow2")
		tPut(t, d, good, "1")
		base := "nanocloud/" + tBox + "/vm/web/" + tID + "/"
		for _, raw := range []string{
			base + "../../../../etc/passwd",
			base + "notes.txt",
			base + "vda.qcow2/extra",
			"nanocloud/" + tBox + "/vm/..%2Fweb/" + tID + "/vda.qcow2",
			"nanocloud/" + tBox + "/vm/web/not-an-id/vda.qcow2",
			"nanocloud/B-0A1B2C/vm/web/" + tID + "/vda.qcow2",
			"nanocloud/" + tBox + "/vm/web/" + tID + "/vda.qcow2\n",
		} {
			plant(t, raw, []byte("evil"))
		}
		gp, _ := good.Path()
		if got := tList(t, d, tPrefix(t, "", "")); !reflect.DeepEqual(got, []string{gp}) {
			t.Errorf("List = %q, want only %q", got, gp)
		}
	})

	t.Run("SpaceAndPlacement", func(t *testing.T) {
		d, _ := newDest(t)
		free, total, known, err := d.Space(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if known && (free < 0 || free > total) {
			t.Errorf("Space = %d of %d", free, total)
		}
		if l := d.Locate().Level; l < 1 || l > 3 {
			t.Errorf("Locate().Level = %d, want 1..3 in Phase A", l)
		}
	})
}
