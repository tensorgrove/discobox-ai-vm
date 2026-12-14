package e2b

import (
	"os/exec"
	"syscall"
)

// ownSession starts cmd as the leader of a session of its own, as setsid
// does.
func ownSession(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }

// killSession kills the session pid leads, a process the fake started.
func killSession(pid int) { _ = syscall.Kill(-pid, syscall.SIGKILL) }
