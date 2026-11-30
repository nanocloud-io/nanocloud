package backup

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/nanocloud-io/nanocloud/internal/metadata"
)

// FormatVersion is the manifest format this binary writes and reads.
const FormatVersion = 1

// ErrFormatTooNew means a newer binary wrote the manifest; guessing at a
// format we do not know could restore the wrong thing.
var ErrFormatTooNew = errors.New("backup: this backup was made by a newer Nano Cloud")

var sha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Manifest is manifest.json, the record of one backup. It names no host path
// and holds no secret, so it can be read on any box and stored unencrypted.
type Manifest struct {
	Format       int     `json:"format"`
	Kind         string  `json:"kind"`
	Subject      string  `json:"subject"`
	ID           string  `json:"id"`
	BoxID        string  `json:"box_id"`
	Hostname     string  `json:"hostname,omitempty"`
	Version      string  `json:"nanocloud_version,omitempty"`
	StartedUnix  int64   `json:"started_unix"`
	FinishedUnix int64   `json:"finished_unix"`
	Trigger      string  `json:"trigger,omitempty"`
	Consistency  string  `json:"consistency,omitempty"`
	SourceState  string  `json:"source_state,omitempty"`
	Files        []File  `json:"files"`
	Spec         Spec    `json:"subject_spec"`
	Counts       *Counts `json:"counts,omitempty"`
	Includes     string  `json:"includes,omitempty"`
	Excludes     string  `json:"excludes,omitempty"`
}

// File is one data file in the backup folder.
type File struct {
	Name      string `json:"name"`
	Bytes     int64  `json:"bytes"`
	SHA256    string `json:"sha256"`
	Encrypted bool   `json:"encrypted"`
}

// Spec is what a restore rebuilds the subject from. Exactly one half is set,
// the one matching the manifest's kind; both flatten into subject_spec.
type Spec struct {
	*VMSpec
	*ServiceSpec
}

// VMSpec is a VM's spec reduced to what any box can act on. It is its own
// type rather than a VMEntry so that a field added to the entry stays out of
// manifests until someone decides it is safe to carry.
type VMSpec struct {
	NetworkMode string `json:"network_mode"`
	// Bridge and VLANUplink name host interfaces; a restore treats them as
	// hints and re-chooses when they do not exist.
	Bridge        string                `json:"bridge,omitempty"`
	VLANID        int                   `json:"vlan_id,omitempty"`
	VLANUplink    string                `json:"vlan_uplink,omitempty"`
	CloudInitUser string                `json:"cloud_init_user,omitempty"`
	SSHKeys       []string              `json:"ssh_keys,omitempty"`
	Hostname      string                `json:"hostname,omitempty"`
	ImageID       string                `json:"image_id,omitempty"`
	OS            string                `json:"os,omitempty"`
	UUID          string                `json:"uuid,omitempty"`
	MAC           string                `json:"mac,omitempty"`
	VCPUs         int                   `json:"vcpus,omitempty"`
	MemoryMB      int                   `json:"memory_mb,omitempty"`
	DiskGB        int                   `json:"disk_gb,omitempty"`
	RestartPolicy string                `json:"restart_policy,omitempty"`
	Firmware      string                `json:"firmware,omitempty"`
	SecureBoot    bool                  `json:"secure_boot,omitempty"`
	TPM           bool                  `json:"tpm,omitempty"`
	CPUMode       string                `json:"cpu_mode,omitempty"`
	CPUTopology   *metadata.CPUTopology `json:"cpu_topology,omitempty"`
	CPUSet        string                `json:"cpu_set,omitempty"`
	Disks         []DiskSpec            `json:"disks,omitempty"`
	Service       string                `json:"service,omitempty"`
	// PoolName is the storage pool by its config name, never its path.
	PoolName string `json:"pool_name,omitempty"`
}

// DiskSpec is an attached disk; its file is <target>.qcow2 in the backup.
type DiskSpec struct {
	Target string `json:"target"`
	SizeGB int    `json:"size_gb"`
	Format string `json:"format,omitempty"`
	Bus    string `json:"bus,omitempty"`
}

// ServiceSpec is a service's record: its recipe, size and non-secret params.
type ServiceSpec struct {
	Recipe string            `json:"recipe"`
	Size   string            `json:"size,omitempty"`
	Params map[string]string `json:"params,omitempty"`
}

// Counts describe a database dump, for display.
type Counts struct {
	Tables       int64 `json:"tables"`
	RowsEstimate int64 `json:"rows_estimate"`
}

// Param is what the sanitiser needs to know of a recipe parameter, so that
// this package does not import services.
type Param struct {
	ID       string
	Secret   bool
	Generate bool
}

// SanitizeVM builds a VM's manifest spec from its entry. It copies field by
// field: the entry's cloud-init WriteFiles and RunCmd carry a service's
// rendered passwords, its pool and disk paths name this host, and its
// passthrough devices exist only here.
func SanitizeVM(e metadata.VMEntry, poolName string) *VMSpec {
	s := &VMSpec{
		NetworkMode: e.NetworkMode, Bridge: e.Bridge, VLANID: e.VLANID, VLANUplink: e.VLANUplink,
		CloudInitUser: e.CloudInitUser, Hostname: e.Hostname, ImageID: e.ImageID, OS: e.OS,
		UUID: e.UUID, MAC: e.MAC, VCPUs: e.VCPUs, MemoryMB: e.MemoryMB, DiskGB: e.DiskGB,
		RestartPolicy: e.RestartPolicy, Firmware: e.Firmware, SecureBoot: e.SecureBoot, TPM: e.TPM,
		CPUMode: e.CPUMode, CPUSet: e.CPUSet, Service: e.Service, PoolName: poolName,
	}
	if e.CPUTopology != nil {
		t := *e.CPUTopology
		s.CPUTopology = &t
	}
	if e.CloudInit != nil {
		s.SSHKeys = append([]string(nil), e.CloudInit.SSHKeys...)
	}
	for _, d := range e.Disks {
		s.Disks = append(s.Disks, DiskSpec{Target: d.Target, SizeGB: d.SizeGB, Format: d.Format, Bus: d.Bus})
	}
	return s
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

// Encode returns m as manifest.json, in the current format.
func Encode(m Manifest) ([]byte, error) {
	m.Format = FormatVersion
	if err := m.validate(); err != nil {
		return nil, err
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("backup: encode manifest: %w", err)
	}
	return append(data, '\n'), nil
}

// Decode parses manifest.json. The manifest may come from a share others can
// write to, so every name, id, file and size is checked before it is returned.
func Decode(data []byte) (Manifest, error) {
	// The format is read first: a newer one may not parse as this one.
	var head struct {
		Format int `json:"format"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		return Manifest{}, fmt.Errorf("backup: parse manifest: %w", err)
	}
	if head.Format > FormatVersion {
		return Manifest{}, fmt.Errorf("%w (format %d)", ErrFormatTooNew, head.Format)
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return Manifest{}, fmt.Errorf("backup: parse manifest: %w", err)
	}
	if err := m.validate(); err != nil {
		return Manifest{}, err
	}
	return m, nil
}

func (m Manifest) validate() error {
	if m.Format != FormatVersion {
		return fmt.Errorf("backup: unsupported manifest format %d", m.Format)
	}
	if err := CheckName(m.Kind, m.Subject); err != nil {
		return err
	}
	if !ValidID(m.ID) {
		return fmt.Errorf("backup: invalid backup id %q", m.ID)
	}
	if !boxPattern.MatchString(m.BoxID) {
		return fmt.Errorf("backup: invalid box id %q", m.BoxID)
	}
	if len(m.Files) == 0 {
		return errors.New("backup: manifest lists no files")
	}
	seen := make(map[string]bool, len(m.Files))
	for _, f := range m.Files {
		if err := CheckFile(m.Kind, f.Name); err != nil {
			return err
		}
		switch {
		case seen[f.Name]:
			return fmt.Errorf("backup: file %q listed twice", f.Name)
		case f.Bytes < 0:
			return fmt.Errorf("backup: file %q has size %d", f.Name, f.Bytes)
		case !sha256Pattern.MatchString(f.SHA256):
			return fmt.Errorf("backup: file %q has an invalid sha256", f.Name)
		case f.Encrypted != strings.HasSuffix(f.Name, ".age"):
			return fmt.Errorf("backup: file %q is mislabelled as encrypted=%t", f.Name, f.Encrypted)
		}
		seen[f.Name] = true
	}
	vm, svc := m.Spec.VMSpec != nil, m.Spec.ServiceSpec != nil
	if vm == svc || vm != (m.Kind == "vm") {
		return fmt.Errorf("backup: subject_spec does not describe a %s", m.Kind)
	}
	if vm {
		for _, d := range m.Spec.Disks {
			if err := CheckFile("vm", d.Target+".qcow2"); err != nil {
				return fmt.Errorf("backup: invalid disk target %q", d.Target)
			}
		}
	}
	return nil
}
