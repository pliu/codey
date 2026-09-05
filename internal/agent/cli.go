package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"time"

	"github.com/google/uuid"

	"github.com/pliu/codey/internal/process"
	"github.com/pliu/codey/internal/textutil"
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
	process.SetGroup(cmd)
	cmd.Cancel = func() error { return process.Interrupt(cmd) }
	cmd.WaitDelay = cliWaitDelay

	var stdoutBuffer, stderrBuffer bytes.Buffer
	cmd.Stdout = &stdoutBuffer
	cmd.Stderr = &stderrBuffer
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	err = cmd.Wait()
	process.Kill(cmd)
	if errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil && cmd.ProcessState.Success() {
		// The CLI itself ran to completion and everything it wrote is in the
		// buffers; the wait was only held up by a process it left behind,
		// which is now killed. That is not a failed turn.
		err = nil
	}
	return stdoutBuffer.Bytes(), stderrBuffer.Bytes(), err
}

// runOutcome is what an adapter's Run learned from its CLI. The five adapters
// decode five different output formats, but reach their verdict the same way,
// which finishRun does once for all of them.
type runOutcome struct {
	name   string  // agent name, for messages and limit detection
	result *Result // returned alongside any error, so callers keep the id and partial output
	runErr error   // the CLI's exit error, if it failed
	stdout []byte  // the whole stream, quoted on a parse failure or missing conversation id
	stderr []byte
	// detail is the CLI's own account of a failed run, preferred over stderr
	// in the error when runErr is set; "" when the output carried none.
	detail string
	// parseErr is set when the output could not be decoded at all.
	parseErr error
	// reported is an error the CLI reported in well-formed output — the run
	// itself failed even though the process did not — or "" when none.
	reported string
	// needsID marks a CLI that mints its own conversation id and reports it
	// in the output: a successful run without one has nothing to resume.
	needsID bool
}

// finishRun applies the epilogue every adapter shares. A failed process is
// reported with the CLI's own message when it gave one, an undecodable
// stream with the stream, and an error the CLI reported in good output with
// that error. Only error messages and stderr are checked for usage-limit
// notices: stdout can contain tool output or agent prose quoting those same
// phrases without the provider having rejected the run.
func finishRun(o runOutcome) (*Result, error) {
	if o.runErr != nil {
		detail := o.detail
		if detail == "" {
			detail = string(o.stderr)
		}
		if le := limitErrorFor(o.name, o.detail+"\n"+o.reported+"\n"+string(o.stderr)); le != nil {
			return o.result, le
		}
		return o.result, fmt.Errorf("%s failed: %w: %s", o.name, o.runErr, textutil.Truncate(detail, 2000))
	}
	if o.parseErr != nil {
		return o.result, fmt.Errorf("parse %s output: %w: %s", o.name, o.parseErr, textutil.Truncate(string(o.stdout), 2000))
	}
	if o.reported != "" {
		if le := limitErrorFor(o.name, o.reported); le != nil {
			return o.result, le
		}
		return o.result, fmt.Errorf("%s run reported an error: %s", o.name, textutil.Truncate(o.reported, 2000))
	}
	if o.needsID && o.result.SessionID == "" {
		return o.result, fmt.Errorf("%s output missing conversation id: %s", o.name, textutil.Truncate(string(o.stdout), 2000))
	}
	return o.result, nil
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
