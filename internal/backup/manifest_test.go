package backup

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nanocloud-io/nanocloud/internal/metadata"
)

const (
	canary  = "pw-canary-9f2c"
	testSum = "4f8b1c0e2d7a6b5c4f8b1c0e2d7a6b5c4f8b1c0e2d7a6b5c4f8b1c0e2d7a6b5c"
)

// serviceVMEntry is the entry a database service writes: its install script,
// with the password rendered in, sits in WriteFiles.
func serviceVMEntry() metadata.VMEntry {
	return metadata.VMEntry{
		ID: "db-1", PoolPath: "/var/lib/nano-cloud/vm-disks", NetworkMode: metadata.NetworkNAT,
		CloudInitUser: "ubuntu", Hostname: "db-1", ImageID: "ubuntu-24.04", OS: "ubuntu",
		UUID: "6a1f0c3e-0b7d-4f43-9d0e-0b1c2d3e4f50", MAC: "52:54:00:12:34:56",
		VCPUs: 2, MemoryMB: 2048, DiskGB: 20, StartedAtUnix: 1764640000,
		Disks:      []metadata.Disk{{Target: "vdb", Path: "/var/lib/nano-cloud/vm-disks/db-1-vdb.qcow2", SizeGB: 10}},
		PCIDevices: []metadata.PCIDevice{{Address: "0000:01:00.0"}},
		CloudInit: &metadata.CloudInitSpec{
			Packages:   []string{"postgresql"},
			RunCmd:     []string{"psql -c \"ALTER USER app PASSWORD '" + canary + "'\""},
			WriteFiles: []metadata.WriteFile{{Path: "/opt/install.sh", Content: "PGPASSWORD=" + canary}},
			SSHKeys:    []string{"ssh-ed25519 AAAAC3Nza owner"},
		},
		Service: "db",
	}
}

func vmManifest() Manifest {
	return Manifest{
		Kind: "vm", Subject: "db-1", ID: testID, BoxID: testBox, Hostname: "closet",
		Files: []File{{Name: "vda.qcow2", Bytes: 1 << 30, SHA256: testSum},
			{Name: "vdb.qcow2.age", Bytes: 4096, SHA256: testSum, Encrypted: true}},
		Spec: Spec{VMSpec: SanitizeVM(serviceVMEntry(), "default")},
	}
}

func serviceManifest() Manifest {
	params := []Param{{ID: "database"}, {ID: "password", Secret: true}, {ID: "admin_key", Generate: true}}
	values := map[string]string{"database": "app", "password": canary, "admin_key": canary, "stray": canary}
	return Manifest{
		Kind: "service", Subject: "db", ID: testID, BoxID: testBox,
		Files: []File{{Name: "dump.pgdump", Bytes: 2201344, SHA256: testSum}},
		Spec:  Spec{ServiceSpec: &ServiceSpec{Recipe: "postgres", Size: "medium", Params: SanitizeParams(params, values)}},
	}
}

func encodeOrFail(t *testing.T, m Manifest) []byte {
	t.Helper()
	data, err := Encode(m)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	return data
}

func TestManifest_CarriesNoSecrets(t *testing.T) {
	vm := encodeOrFail(t, vmManifest())
	svc := encodeOrFail(t, serviceManifest())
	for _, data := range [][]byte{vm, svc} {
		if strings.Contains(string(data), canary) {
			t.Errorf("manifest carries a secret:\n%s", data)
		}
	}
	// A sanitiser that dropped everything would pass the check above.
	for _, want := range []string{"ssh-ed25519 AAAAC3Nza owner", `"cloud_init_user": "ubuntu"`,
		`"uuid": "6a1f0c3e`, `"mac": "52:54:00:12:34:56"`, `"target": "vdb"`} {
		if !strings.Contains(string(vm), want) {
			t.Errorf("VM manifest lost %s:\n%s", want, vm)
		}
	}
	if !strings.Contains(string(svc), `"database": "app"`) {
		t.Errorf("service manifest lost a plain param:\n%s", svc)
	}
}

func TestManifest_IsHostIndependent(t *testing.T) {
	data := encodeOrFail(t, vmManifest())
	var doc any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	var walk func(path string, v any)
	walk = func(path string, v any) {
		switch v := v.(type) {
		case map[string]any:
			for k, e := range v {
				walk(path+"."+k, e)
			}
		case []any:
			for _, e := range v {
				walk(path+"[]", e)
			}
		case string:
			if filepath.IsAbs(v) {
				t.Errorf("%s holds a host path %q", path, v)
			}
		}
	}
	walk("manifest", doc)
	if !strings.Contains(string(data), `"pool_name": "default"`) {
		t.Errorf("pool not recorded by name:\n%s", data)
	}
	if strings.Contains(string(data), "0000:01:00.0") {
		t.Errorf("manifest names a host PCI device:\n%s", data)
	}
}

func TestManifest_RefusesNewerFormat(t *testing.T) {
	data := strings.Replace(string(encodeOrFail(t, serviceManifest())), `"format": 1`, `"format": 2`, 1)
	_, err := Decode([]byte(data))
	if !errors.Is(err, ErrFormatTooNew) || !strings.Contains(err.Error(), "made by a newer Nano Cloud") {
		t.Fatalf("Decode(format 2) = %v, want ErrFormatTooNew", err)
	}
}

func TestManifest_RoundTrips(t *testing.T) {
	for _, m := range []Manifest{vmManifest(), serviceManifest()} {
		got, err := Decode(encodeOrFail(t, m))
		if err != nil {
			t.Fatalf("Decode: %v", err)
		}
		if a, b := encodeOrFail(t, got), encodeOrFail(t, m); string(a) != string(b) {
			t.Errorf("round trip changed the manifest:\n%s\nwant\n%s", a, b)
		}
	}
}

// A manifest comes from a share others can write to, so every field a
// restore will build from is checked before Decode returns it.
func TestManifest_DecodeRejectsUnsafeInput(t *testing.T) {
	base := encodeOrFail(t, vmManifest())
	edit := func(fn func(m map[string]any)) []byte {
		var m map[string]any
		if err := json.Unmarshal(base, &m); err != nil {
			t.Fatal(err)
		}
		fn(m)
		data, _ := json.Marshal(m)
		return data
	}
	cases := map[string][]byte{
		"no format":          edit(func(m map[string]any) { delete(m, "format") }),
		"subject traversal":  edit(func(m map[string]any) { m["subject"] = "../etc" }),
		"bad id":             edit(func(m map[string]any) { m["id"] = "../" + testID }),
		"bad box":            edit(func(m map[string]any) { m["box_id"] = "../b-4c1e9a" }),
		"unknown kind":       edit(func(m map[string]any) { m["kind"] = "template" }),
		"file traversal":     edit(func(m map[string]any) { file(m)["name"] = "../../etc/passwd" }),
		"file not allowed":   edit(func(m map[string]any) { file(m)["name"] = "dump.pgdump" }),
		"negative size":      edit(func(m map[string]any) { file(m)["bytes"] = -1 }),
		"bad checksum":       edit(func(m map[string]any) { file(m)["sha256"] = "../x" }),
		"encrypted mislabel": edit(func(m map[string]any) { file(m)["encrypted"] = true }),
		"no files":           edit(func(m map[string]any) { m["files"] = []any{} }),
		"duplicate file":     edit(func(m map[string]any) { m["files"] = []any{file(m), file(m)} }),
		"disk target escape": edit(func(m map[string]any) { disk(m)["target"] = "../x" }),
		"service spec on vm": edit(func(m map[string]any) { spec(m)["recipe"] = "postgres" }),
		"no spec":            edit(func(m map[string]any) { delete(m, "subject_spec") }),
		"trailing data":      append(append([]byte{}, base...), "{}"...),
		"vm name for service": []byte(strings.Replace(string(encodeOrFail(t, serviceManifest())),
			`"subject": "db"`, `"subject": "DB"`, 1)),
	}
	for name, data := range cases {
		if _, err := Decode(data); err == nil {
			t.Errorf("%s: Decode accepted\n%s", name, data)
		}
	}
}

func file(m map[string]any) map[string]any { return m["files"].([]any)[0].(map[string]any) }
func spec(m map[string]any) map[string]any { return m["subject_spec"].(map[string]any) }
func disk(m map[string]any) map[string]any { return spec(m)["disks"].([]any)[0].(map[string]any) }

// Param is what a test needs to know of a recipe parameter. Production never
// sanitises params here: the services package reduces them (Recipe.BackupParams)
// before a dump's description reaches the runner.
type Param struct {
	ID       string
	Secret   bool
	Generate bool
}

// SanitizeParams returns the values of the recipe's params that are neither
// secret nor generated. A value the recipe does not declare is dropped too,
// since nothing says it is safe.
func SanitizeParams(params []Param, values map[string]string) map[string]string {
	out := make(map[string]string)
	for _, p := range params {
		if v, ok := values[p.ID]; ok && !p.Secret && !p.Generate {
			out[p.ID] = v
		}
	}
	return out
}
