package install

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
)

// backupsFile is the part of backups.json the doctor reads: how many
// schedules there are and how each one's last run went. It names no field
// that could hold a key, a credential, a path or an error, so none is ever
// decoded.
type backupsFile struct {
	Policies map[string]json.RawMessage `json:"policies"`
	Status   map[string]struct {
		LastOKUnix     int64 `json:"last_ok_unix"`
		LastRunUnix    int64 `json:"last_run_unix"`
		LastFailedUnix int64 `json:"last_failed_unix"`
	} `json:"status"`
}

// BackupsCheck is the doctor's line about backups, read from the backups.json
// at path: counts only, never a name, a path or what went wrong. The line is
// advisory: a failing backup does not stop the daemon.
func BackupsCheck(path string) Check {
	const name = "backups"
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Check{Name: name, OK: true, Message: "backups are off"}
	}
	var f backupsFile
	if err != nil || json.Unmarshal(data, &f) != nil {
		return Check{Name: name, Message: "backups.json could not be read"}
	}
	var ran, failing int
	for subject := range f.Policies {
		s := f.Status[subject]
		if s.LastRunUnix > 0 || s.LastOKUnix > 0 || s.LastFailedUnix > 0 {
			ran++
		}
		if s.LastFailedUnix > s.LastOKUnix {
			failing++
		}
	}
	noun := "policies"
	if len(f.Policies) == 1 {
		noun = "policy"
	}
	switch {
	case failing > 0:
		return Check{Name: name, Message: fmt.Sprintf("%d %s, %d failing", len(f.Policies), noun, failing)}
	case ran == 0:
		return Check{Name: name, OK: true, Message: fmt.Sprintf("%d %s, none yet", len(f.Policies), noun)}
	}
	return Check{Name: name, OK: true, Message: fmt.Sprintf("%d %s, last night all good", len(f.Policies), noun)}
}
