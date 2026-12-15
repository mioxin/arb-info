package main

import (
	"os/exec"
	"syscall"
)

// dieWithParent has the kernel kill a child when the harness dies, so a
// crashed run leaves no market-data, engine or API process behind.
func dieWithParent(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
}
