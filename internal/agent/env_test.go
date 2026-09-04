package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRunStripsServerCredentials drives each agent against a stub CLI that
// dumps the environment it was handed. Asserting on that dump rather than on
// agentEnv directly is what makes the test worth having: the leak this guards
// against is an agent whose Run forgets to set cmd.Env at all, which a unit
// test of agentEnv would pass right through.
func TestRunStripsServerCredentials(t *testing.T) {
	cases := []struct {
		name   string
		agent  Agent
		bin    string
		stdout string
	}{
		{"claude", ClaudeCode{}, "claude", `{"session_id":"s1","result":"ok"}`},
		{"codex", Codex{}, "codex", `{"type":"thread.started","thread_id":"t1"}`},
		{"grok", Grok{}, "grok", `{"sessionId":"s1","text":"ok"}`},
		{"opencode", OpenCode{}, "opencode", `{"type":"step_start","sessionID":"s1","part":{"type":"step-start"}}`},
		{"agy", Agy{}, "agy", `{"conversation_id":"c1","status":"SUCCESS","response":"ok"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dump := filepath.Join(t.TempDir(), "env")
			stubBin(t, tc.bin, "env > "+dump+"\ncat <<'EOF'\n"+tc.stdout+"\nEOF")
			for _, name := range credentialEnv {
				t.Setenv(name, "secret-"+name)
			}

			if _, err := tc.agent.Run(context.Background(), t.TempDir(), "prompt", "", ""); err != nil {
				t.Fatalf("Run: %v", err)
			}

			got := dumpedEnv(t, dump)
			for _, name := range credentialEnv {
				if _, present := got[name]; present {
					t.Errorf("%s: credential %s leaked into the agent", tc.name, name)
				}
			}
			// The toolchain the agent builds with rides on this environment, so
			// the filter has to be surgical rather than a reset.
			if got["PATH"] == "" {
				t.Errorf("%s: PATH did not survive the credential filter", tc.name)
			}
		})
	}
}

// dumpedEnv reads the `env` output a stub CLI wrote. Values holding newlines
// would not survive this, which is why the test only sets single-line ones.
func dumpedEnv(t *testing.T, path string) map[string]string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read env dump: %v", err)
	}
	out := make(map[string]string)
	for line := range strings.SplitSeq(string(b), "\n") {
		if name, value, ok := strings.Cut(line, "="); ok {
			out[name] = value
		}
	}
	return out
}
