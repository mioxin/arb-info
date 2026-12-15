//go:build !linux

package main

import "os/exec"

// dieWithParent is Linux only; elsewhere the deferred stop is the only
// cleanup.
func dieWithParent(*exec.Cmd) {}
