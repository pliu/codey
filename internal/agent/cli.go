package agent

import (
	"bytes"
	"context"
	"os/exec"
)

// cliInstalled reports whether the named executable is on PATH; it backs the
// CLI-driven agents' Available methods.
func cliInstalled(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}

// runCLI executes an agent CLI with the common process configuration. Keeping
// this here makes credential filtering an invariant of every built-in adapter
// instead of an easy-to-forget detail in each Run implementation.
func runCLI(ctx context.Context, workdir, name string, args ...string) (stdout, stderr []byte, err error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = workdir
	cmd.Env = agentEnv()

	var stdoutBuffer, stderrBuffer bytes.Buffer
	cmd.Stdout = &stdoutBuffer
	cmd.Stderr = &stderrBuffer
	err = cmd.Run()
	return stdoutBuffer.Bytes(), stderrBuffer.Bytes(), err
}
