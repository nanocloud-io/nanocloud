// Package backup backs up and restores VMs and services.
package backup

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/nanocloud-io/nanocloud/internal/atomicfile"
)

// CurrentSchemaVersion is the backups.json format this binary writes. Bump
// it on every added field: a file has no way to keep fields an older binary
// does not know.
const CurrentSchemaVersion = 1

// ErrSchemaTooNew means a newer binary wrote backups.json; writing it from
// this one would drop the schedules and keys it does not know.
var ErrSchemaTooNew = errors.New("backup: file schema is newer than this binary understands")

// State is the changeable part of backups.json. The box id is not in it, so
// no update can change it.
//
// shortcut: every section but Destinations, Policies, Undo and Keys stays opaque
// JSON until the story that owns it gives it a type; nothing has shipped, so
// that needs no bump.
type State struct {
	Destinations map[string]DestRecord `json:"destinations,omitempty"`
	// Policies is keyed "<kind>/<name>".
	Policies map[string]Policy          `json:"policies,omitempty"`
	Status   map[string]json.RawMessage `json:"status,omitempty"`
	Inflight map[string]json.RawMessage `json:"inflight,omitempty"`
	// Undo is keyed "<kind>/<name>" and holds what the last restore of the
	// subject took first.
	Undo map[string]UndoRecord `json:"undo,omitempty"`
	// Keys is every secret the runner holds, by name. It is encoded by the
	// store itself, since a secret marshals as [redacted].
	Keys map[string]secret `json:"-"`
}

type document struct {
	SchemaVersion int    `json:"schema_version"`
	BoxID         string `json:"box_id"`
	State
	Keys map[string][]byte `json:"keys,omitempty"`
}

// Store is backups.json: backup config and secrets, private to root.
type Store struct {
	file  *atomicfile.File
	boxID string
}

// Open reads the store at path, creating it with a new box id if it does
// not exist. The box id is generated under the file's lock, so two
// processes opening a fresh store cannot each persist a different one.
func Open(path string) (*Store, error) {
	s := &Store{file: atomicfile.NewPrivate(path)}
	err := s.file.Update(func(data []byte) ([]byte, error) {
		doc, err := decode(data)
		if err != nil || doc.BoxID != "" {
			s.boxID = doc.BoxID
			return nil, err
		}
		b := make([]byte, 3)
		_, _ = rand.Read(b) // never fails since Go 1.24
		doc.BoxID = "b-" + hex.EncodeToString(b)
		s.boxID = doc.BoxID
		return encode(doc)
	})
	if err != nil {
		return nil, err
	}
	return s, nil
}

// BoxID names this box in every backup it writes. It never changes.
func (s *Store) BoxID() string { return s.boxID }

// Load returns the current state.
func (s *Store) Load() (State, error) {
	data, err := s.file.Read()
	if err != nil {
		return State{}, err
	}
	doc, err := decode(data)
	return doc.State, err
}

// Update applies fn to the current state and saves the result; if fn or the
// write fails, nothing changes.
func (s *Store) Update(fn func(*State) error) error {
	return s.file.Update(func(data []byte) ([]byte, error) {
		doc, err := decode(data)
		if err != nil {
			return nil, err
		}
		if err = fn(&doc.State); err != nil {
			return nil, err
		}
		return encode(doc)
	})
}

func decode(data []byte) (document, error) {
	var doc document
	if len(data) == 0 {
		return doc, nil
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return doc, fmt.Errorf("backup: parse backups.json: %w", err)
	}
	if doc.SchemaVersion > CurrentSchemaVersion {
		return doc, fmt.Errorf("%w: file is v%d, this binary understands v%d",
			ErrSchemaTooNew, doc.SchemaVersion, CurrentSchemaVersion)
	}
	for name, k := range doc.Keys {
		if doc.State.Keys == nil {
			doc.State.Keys = make(map[string]secret)
		}
		doc.State.Keys[name] = k
	}
	return doc, nil
}

func encode(doc document) ([]byte, error) {
	doc.SchemaVersion = CurrentSchemaVersion
	doc.Keys = nil
	for name, k := range doc.State.Keys {
		if doc.Keys == nil {
			doc.Keys = make(map[string][]byte)
		}
		doc.Keys[name] = k
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("backup: encode backups.json: %w", err)
	}
	return append(data, '\n'), nil
}
