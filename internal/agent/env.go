package agent

import (
	"os"
	"slices"
	"strings"
)

// credentialEnv names the environment variables that carry a credential the
// codey server holds. An agent runs unsandboxed on input it does not control —
// pull request comments, issue bodies — so each of these left in its
// environment is a capability an injected instruction could reach for. The
// GitHub token is the one an agent reaches for unprompted: `gh` picks it up
// with no configuration, which is all it takes for a review to go read the
// discussion codey deliberately curated before quoting it.
//
// This is a denylist rather than an allowlist because the agent inherits a
// working toolchain from this environment — GOMODCACHE, GOPROXY, JAVA_HOME,
// npm and cargo settings, whatever the repository under work happens to need.
// codey works on arbitrary repositories, so an allowlist would break builds in
// ways that are hard to predict and easy to misdiagnose as the agent's fault.
//
// What it holds is what the launch configuration exports, not every name a tool
// might read. The vendor API keys are absent because the agent CLIs authenticate
// from the logins they store on disk; GH_TOKEN and the enterprise spellings of
// the GitHub token are absent because codey never sets them, and filtering a
// variable that was never in the environment removes nothing while reading as
// coverage this does not have. A credential added to the launch configuration
// belongs here at the same time.
var credentialEnv = []string{
	"GITHUB_TOKEN",
	// The notification webhook: holding its URL is the ability to post as codey.
	"DISCORD_WEBHOOK_URL",
}

// agentEnv is the environment for an agent subprocess: the server's own, minus
// every credential in credentialEnv.
//
// This closes the environment channel only. An agent can still authenticate as
// the host user through a credential on disk — a git credential helper, or the
// gh CLI's own stored login where that is installed — which no choice of
// environment reaches; keeping those away means running the agent as a user
// that does not have them. Nor does it stop reads that need no credential at
// all: a public repository's pull request and issue comments are served to an
// unauthenticated request.
func agentEnv() []string {
	env := os.Environ()
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if name, _, ok := strings.Cut(kv, "="); ok && slices.Contains(credentialEnv, name) {
			continue
		}
		out = append(out, kv)
	}
	return out
}
