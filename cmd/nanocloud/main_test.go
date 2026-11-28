package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/nanocloud-io/nanocloud/internal/config"
	"github.com/nanocloud-io/nanocloud/internal/metadata"
	"github.com/nanocloud-io/nanocloud/internal/storage"
)

// A VM created by an older release has 0644 files. They are tightened on
// start, unless QEMU could only read them through the "other" bits.
func TestRestrictVMFiles(t *testing.T) {
	pool := t.TempDir()
	disk, iso, _ := storage.PathsFor(pool, "web")
	data := filepath.Join(pool, "web-vdb"+storage.DiskExt)
	snap := filepath.Join(storage.SnapshotDir(disk), "before"+storage.DiskExt)
	unrelated := filepath.Join(pool, "notes.txt")
	if err := os.Mkdir(storage.SnapshotDir(disk), 0o755); err != nil {
		t.Fatal(err)
	}
	files := []string{disk, iso, data, snap, unrelated}
	for _, p := range files {
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	chmodAll := func() {
		for _, p := range files {
			if err := os.Chmod(p, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	modes := func() map[string]os.FileMode {
		m := make(map[string]os.FileMode)
		for _, p := range files {
			st, err := os.Stat(p)
			if err != nil {
				t.Fatal(err)
			}
			m[filepath.Base(p)] = st.Mode().Perm()
		}
		return m
	}

	store := metadata.New(filepath.Join(t.TempDir(), "metadata.json"))
	if err := store.Upsert("web", func(e *metadata.VMEntry) {
		e.ID, e.PoolPath = "web", pool
		e.Disks = []metadata.Disk{{Target: "vdb", Path: data, SizeGB: 1}}
	}); err != nil {
		t.Fatal(err)
	}

	chmodAll()
	restrictVMFiles(store, false)
	for name, mode := range modes() {
		if mode != 0o644 {
			t.Errorf("with QEMU unable to open private files, %s became %04o", name, mode)
		}
	}

	restrictVMFiles(store, true)
	for name, mode := range modes() {
		want := os.FileMode(0o600)
		if name == filepath.Base(unrelated) {
			want = 0o644
		}
		if mode != want {
			t.Errorf("%s has mode %04o, want %04o", name, mode, want)
		}
	}
}

func TestListenAddr(t *testing.T) {
	cases := map[string]struct {
		flag string
		cfg  config.Config
		want string
	}{
		"flag alone":          {":8080", config.Config{}, ":8080"},
		"port from config":    {":8080", config.Config{Port: 9000}, ":9000"},
		"host from config":    {":8080", config.Config{ListenAddress: "127.0.0.1"}, "127.0.0.1:8080"},
		"both from config":    {":8080", config.Config{Port: 9000, ListenAddress: "10.0.0.5"}, "10.0.0.5:9000"},
		"ipv6 is bracketed":   {":8080", config.Config{ListenAddress: "::1"}, "[::1]:8080"},
		"flag host kept":      {"127.0.0.1:8080", config.Config{Port: 9000}, "127.0.0.1:9000"},
		"malformed flag kept": {"nonsense", config.Config{Port: 9000}, "nonsense"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := listenAddr(tc.flag, &tc.cfg); got != tc.want {
				t.Errorf("listenAddr(%q) = %q, want %q", tc.flag, got, tc.want)
			}
		})
	}
}
