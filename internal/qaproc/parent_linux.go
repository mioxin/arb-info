package qaproc

import (
	"os/exec"
	"syscall"
)

// dieWithParent has the kernel kill a child when the harness dies, so a
// crashed run leaves no service behind. The kernel acts when the thread that
// started the child ends. Go ends a thread only when a goroutine returns
// while locked to it, so nothing in a verifier may do that.
func dieWithParent(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
}
