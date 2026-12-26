package quarantine

import "os/exec"

// Clear removes the quarantine/provenance attributes and re-signs the binary
// with an ad-hoc signature. Without the signature AppleSystemPolicy kills
// downloaded binaries even after the attributes are gone. Best effort: the
// attributes are often absent, which xattr reports as a failure.
func Clear(path string) {
	_ = exec.Command("xattr", "-d", "com.apple.quarantine", path).Run()
	_ = exec.Command("xattr", "-d", "com.apple.provenance", path).Run()
	_ = exec.Command("codesign", "--force", "--sign", "-", path).Run()
}
