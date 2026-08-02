//go:build !unix

package agent

import "os/exec"

// Process groups are a POSIX facility. Elsewhere cancellation reaches the CLI
// process only, and whatever it spawned is left to the operating system —
// runCLI's WaitDelay still bounds how long a leftover process can hold the
// turn open.
func setProcessGroup(*exec.Cmd) {}

func interruptTree(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	return cmd.Process.Kill()
}

func killTree(*exec.Cmd) {}
