//go:build unix

package agent

import (
	"os/exec"
	"syscall"
)

// setProcessGroup gives the CLI a process group of its own, led by the CLI
// itself, so everything it spawns can be signalled as a unit without the
// signal also reaching the codey server.
func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// interruptTree asks the CLI and everything it spawned to stop.
func interruptTree(cmd *exec.Cmd) error { return signalTree(cmd, syscall.SIGINT) }

// killTree kills the CLI and everything it spawned outright.
func killTree(cmd *exec.Cmd) { _ = signalTree(cmd, syscall.SIGKILL) }

// signalTree sends sig to every process in the CLI's group. The group id is
// the CLI's own pid, and the kernel holds that id reserved for as long as the
// group still has members, so this remains addressed at our own descendants
// even after the CLI itself has been waited on. A group with nothing left in
// it yields ESRCH, which is the nothing-to-do case.
func signalTree(cmd *exec.Cmd, sig syscall.Signal) error {
	if cmd.Process == nil {
		return nil
	}
	return syscall.Kill(-cmd.Process.Pid, sig)
}
