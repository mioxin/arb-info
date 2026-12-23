//go:build !linux

package qaproc

import "os/exec"

// dieWithParent is Linux only; elsewhere the verifier's Stop is the only
// cleanup.
func dieWithParent(*exec.Cmd) {}
