//go:build !unix

package process

import "os/exec"

// Process groups are a POSIX facility. Elsewhere cancellation reaches the CLI
// process only, and whatever it spawned is left to the operating system —
// exec.Cmd's WaitDelay still bounds how long a leftover process can hold the
// turn open.
func SetGroup(*exec.Cmd) {}

func Interrupt(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	return cmd.Process.Kill()
}

func Kill(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}
