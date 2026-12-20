//go:build !linux && !windows

package backup

// gatherEvidence cannot read a host it has no sysfs for, so it reports
// nothing and every folder here is classified non-local.
func gatherEvidence(string) Evidence { return Evidence{} }
