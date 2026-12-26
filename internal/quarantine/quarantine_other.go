//go:build !darwin && !windows

package quarantine

// Clear does nothing: only macOS and Windows mark downloaded binaries.
func Clear(path string) {}
