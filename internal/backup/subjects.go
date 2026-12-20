package backup

import (
	"context"
	"io"
)

// Dumper is how the runner takes a service backup. It is declared here and
// satisfied by an adapter around the services manager, so this package
// imports neither services nor vm.
type Dumper interface {
	// Dump streams the service's dump into w and describes it. It refuses a
	// service that is not ready before writing anything. What reaches w is
	// guest output: the runner only stores and hashes it.
	Dump(ctx context.Context, service string, w io.Writer) (DumpInfo, error)
}

// DumpInfo is what a Dump reports besides the bytes it wrote.
type DumpInfo struct {
	// File is the dump's name in the backup, such as dump.pgdump. The runner
	// checks it against the allowlist before it names anything with it.
	File string
	// Spec must already be reduced to non-secret params (services.Recipe.BackupParams); the
	// runner has no way to tell which params are secret.
	Spec     ServiceSpec
	Counts   *Counts
	Includes string
	Excludes string
}
