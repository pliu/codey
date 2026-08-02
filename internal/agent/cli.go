package agent

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"time"

	"github.com/google/uuid"
)

// cliInstalled reports whether the named executable is on PATH; it backs the
// CLI-driven agents' Available methods.
func cliInstalled(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}

// newConversationID returns the id for a new agent conversation.
//
// codey chooses the id and hands it to the CLI rather than reading it back off
// stdout, because a run that is cut short — by its timeout, by a usage limit,
// by a crash — may print nothing at all, and an id that was only ever going to
// arrive at the end of a run is lost exactly when the run is worth resuming.
// Chosen up front it is known before the process starts, and the CLIs write
// their transcripts as they go, so the conversation can be resumed however the
// run ended. Codex has no equivalent flag, but reports its thread id in the
// first line of its stream, which gets the same result.
func newConversationID() string { return uuid.NewString() }

// cliWaitDelay is how long a CLI has to exit on its own after cancellation
// before it is killed, and how long its output pipes are drained after it
// exits. It bounds the overhang past the caller's deadline: a turn cancelled
// at AgentTimeout returns within this much of it, whatever the agent left
// running. A variable so tests can shrink it.
var cliWaitDelay = 10 * time.Second

// probeTimeout bounds a readiness probe. A status command that hangs — a CLI
// that decides to prompt for an interactive login, say — must not stall the
// registry's refresh.
const probeTimeout = 15 * time.Second

// runCLI executes an agent CLI with the common process configuration. Keeping
// this here makes credential filtering an invariant of every built-in adapter
// instead of an easy-to-forget detail in each Run implementation.
//
// The CLI runs in its own process group, and cancellation signals the group
// rather than the one process: coding agents spawn build tools, test runners
// and MCP servers, and killing only the CLI leaves those behind — holding the
// output pipes open (which blocks the wait past the deadline, since the
// buffers here are not files) and running loose in a workspace that is about
// to be deleted. The group is signalled with SIGINT first so the CLI can flush
// whatever it was writing, then killed once cliWaitDelay passes, and killed
// again after the wait returns to collect anything that outlived its parent.
func runCLI(ctx context.Context, workdir, name string, args ...string) (stdout, stderr []byte, err error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = workdir
	cmd.Env = agentEnv()
	setProcessGroup(cmd)
	cmd.Cancel = func() error { return interruptTree(cmd) }
	cmd.WaitDelay = cliWaitDelay

	var stdoutBuffer, stderrBuffer bytes.Buffer
	cmd.Stdout = &stdoutBuffer
	cmd.Stderr = &stderrBuffer
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	err = cmd.Wait()
	killTree(cmd)
	if errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil && cmd.ProcessState.Success() {
		// The CLI itself ran to completion and everything it wrote is in the
		// buffers; the wait was only held up by a process it left behind,
		// which is now killed. That is not a failed turn.
		err = nil
	}
	return stdoutBuffer.Bytes(), stderrBuffer.Bytes(), err
}

// cliReady runs a CLI's own status command and reports whether it says the CLI
// can do work — installed is not the same as usable, and an agent that is
// logged out fails every turn it is given.
//
// The verdict comes from loggedIn, which reads the status command's output
// rather than its exit status. Probes fail open: only output that is a
// confirmed "no credentials" makes an agent unavailable, so a status command
// that is missing, renamed, reworded, or too slow leaves the agent taking work
// as before instead of silently dropping it from the roster.
func cliReady(name string, loggedIn func(stdout, stderr string) bool, args ...string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	// Probed from the server's own directory: a status command reads the
	// user's credentials, not the repository under work.
	stdout, stderr, _ := runCLI(ctx, "", name, args...)
	return loggedIn(string(stdout), string(stderr))
}
