//go:build !linux

package kerneldirect

// NFTablesAvailable reports whether the nftables auto-redirect backend is
// usable. It never is outside Linux.
func NFTablesAvailable() bool { return false }
