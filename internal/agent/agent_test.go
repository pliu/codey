package agent

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// stubBin puts a fake executable named `name` on PATH that runs `script`.
func stubBin(t *testing.T, name, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// newRegistry builds a registry that is expected to be valid.
func newRegistry(t *testing.T, defaultName string, agents ...Agent) *Registry {
	t.Helper()
	r, err := NewRegistry(defaultName, agents...)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	return r
}

func TestRegistry(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // resolution is independent of what's installed
	r := newRegistry(t, "claude", ClaudeCode{}, Codex{}, Grok{}, OpenCode{}, Agy{})
	if got := r.Default(); got != "claude" {
		t.Fatalf("default = %q", got)
	}
	if names := r.Names(); len(names) != 5 || names[0] != "agy" || names[1] != "claude" || names[2] != "codex" || names[3] != "grok" || names[4] != "opencode" {
		t.Fatalf("names = %v (want sorted [agy claude codex grok opencode])", names)
	}
	if a, err := r.Get(""); err != nil || a.Name() != "claude" {
		t.Fatalf("Get(\"\") = %v, %v (want default claude)", a, err)
	}
	if a, err := r.Get("codex"); err != nil || a.Name() != "codex" {
		t.Fatalf("Get(codex) = %v, %v", a, err)
	}
	if a, err := r.Get("grok"); err != nil || a.Name() != "grok" {
		t.Fatalf("Get(grok) = %v, %v", a, err)
	}
	if a, err := r.Get("opencode"); err != nil || a.Name() != "opencode" {
		t.Fatalf("Get(opencode) = %v, %v", a, err)
	}
	if a, err := r.Get("agy"); err != nil || a.Name() != "agy" {
		t.Fatalf("Get(agy) = %v, %v", a, err)
	}
	if _, err := r.Get("nope"); err == nil {
		t.Fatal("Get(nope) should error")
	}
}

// TestRegistryAvailability covers CLI autodiscovery: availability reflects
// which agent CLIs are on PATH, is cached between probes, and updates on
// Refresh (which the server runs once a minute).
func TestRegistryAvailability(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // start with no agent CLIs installed
	r := newRegistry(t, "claude", ClaudeCode{}, Codex{}, Grok{}, OpenCode{}, Agy{})
	if got := r.Available(); len(got) != 0 {
		t.Fatalf("available with empty PATH = %v, want none", got)
	}
	if r.IsAvailable("claude") {
		t.Fatal("claude must not be available with an empty PATH")
	}
	if _, err := r.Get("claude"); err != nil {
		t.Fatalf("Get must still resolve undiscovered agents (running sessions keep their agent): %v", err)
	}

	stubBin(t, "claude", "exit 0")
	stubBin(t, "grok", "exit 0")
	stubBin(t, "opencode", "exit 0")
	stubBin(t, "agy", "exit 0")
	if r.IsAvailable("claude") {
		t.Fatal("availability must only change on Refresh")
	}
	if got := r.Refresh(); !slices.Equal(got, []string{"agy", "claude", "grok", "opencode"}) {
		t.Fatalf("Refresh after install = %v, want [agy claude grok opencode]", got)
	}
	if !r.IsAvailable("claude") || !r.IsAvailable("grok") || r.IsAvailable("codex") || !r.IsAvailable("opencode") || !r.IsAvailable("agy") {
		t.Fatalf("IsAvailable after refresh: claude=%v grok=%v codex=%v opencode=%v agy=%v",
			r.IsAvailable("claude"), r.IsAvailable("grok"), r.IsAvailable("codex"), r.IsAvailable("opencode"), r.IsAvailable("agy"))
	}
	if got := r.Available(); !slices.Equal(got, []string{"agy", "claude", "grok", "opencode"}) {
		t.Fatalf("Available = %v, want [agy claude grok opencode]", got)
	}
}

// TestAvailabilityRequiresCredentials covers the second half of discovery: an
// installed CLI that is logged out can't take work, so it must not be offered.
func TestAvailabilityRequiresCredentials(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	stubBin(t, "claude", `printf '{"loggedIn":false,"authMethod":"none"}'; exit 1`)
	stubBin(t, "codex", `echo "Not logged in"; exit 1`)
	stubBin(t, "grok", `echo "You are not authenticated."`) // grok exits 0 either way
	// `opencode auth list` box-draws its table and colours the count line.
	stubBin(t, "opencode", "printf '\xe2\x94\x8c  Credentials\\n\xe2\x94\x82\\n\xe2\x94\x94  0 credentials\\n'")
	// `agy models` without cached credentials exits with an authentication error.
	stubBin(t, "agy", `echo "authentication required" >&2; exit 1`)
	if (ClaudeCode{}).Available() || (Codex{}).Available() || (Grok{}).Available() || (OpenCode{}).Available() || (Agy{}).Available() {
		t.Fatalf("logged-out CLIs reported available: claude=%v codex=%v grok=%v opencode=%v agy=%v",
			(ClaudeCode{}).Available(), (Codex{}).Available(), (Grok{}).Available(), (OpenCode{}).Available(), (Agy{}).Available())
	}

	stubBin(t, "claude", `printf '{"loggedIn":true,"authMethod":"claude.ai"}'`)
	stubBin(t, "codex", `echo "Logged in using ChatGPT"`)
	stubBin(t, "grok", `echo "You are logged in with grok.com."`)
	stubBin(t, "opencode", "printf '\xe2\x94\x8c  Credentials\\n\xe2\x94\x82\\n\xe2\x97\x8f  OpenRouter api\\n\xe2\x94\x82\\n\xe2\x94\x94  1 credentials\\n'")
	stubBin(t, "agy", `printf 'gemini-3.8-flash-medium  Gemini 3.8 Flash (Medium)\n'`)
	if !(ClaudeCode{}).Available() || !(Codex{}).Available() || !(Grok{}).Available() || !(OpenCode{}).Available() || !(Agy{}).Available() {
		t.Fatalf("logged-in CLIs reported unavailable: claude=%v codex=%v grok=%v opencode=%v agy=%v",
			(ClaudeCode{}).Available(), (Codex{}).Available(), (Grok{}).Available(), (OpenCode{}).Available(), (Agy{}).Available())
	}
}

// TestGrokAvailabilityRetriesAfterAuthenticationRefresh covers a Grok CLI
// quirk: `grok models` can refresh an expired OIDC token while still printing
// the pre-refresh "not authenticated" verdict. A second invocation observes
// the newly written token and must keep Grok in the available set.
func TestGrokAvailabilityRetriesAfterAuthenticationRefresh(t *testing.T) {
	countFile := filepath.Join(t.TempDir(), "calls")
	t.Setenv("GROK_TEST_COUNT_FILE", countFile)
	t.Setenv("PATH", t.TempDir())
	stubBin(t, "grok", `
count=0
if [ -f "$GROK_TEST_COUNT_FILE" ]; then
	read -r count < "$GROK_TEST_COUNT_FILE"
fi
count=$((count + 1))
printf '%s\n' "$count" > "$GROK_TEST_COUNT_FILE"
if [ "$count" -eq 1 ]; then
	echo "You are not authenticated."
else
	echo "You are logged in with grok.com."
fi`)

	if !(Grok{}).Available() {
		t.Fatal("Grok reported unavailable after its first probe refreshed authentication")
	}
	calls, err := os.ReadFile(countFile)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(calls)); got != "2" {
		t.Fatalf("grok probe calls = %s, want 2", got)
	}
}

// TestAvailabilityFailsOpenOnUnreadableStatus pins the probes' fail-open rule:
// a status command that is missing, renamed or reworded is not a confirmed
// "logged out", and must not quietly drop a working agent from the roster.
func TestAvailabilityFailsOpenOnUnreadableStatus(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	stubBin(t, "claude", `echo "error: unknown command 'auth'" >&2; exit 1`)
	stubBin(t, "codex", `echo "error: unrecognized subcommand 'login'" >&2; exit 2`)
	stubBin(t, "grok", `echo "error: unrecognized subcommand 'models'" >&2; exit 2`)
	stubBin(t, "opencode", `echo "error: unknown command 'auth'" >&2; exit 2`)
	stubBin(t, "agy", `echo "error: unknown command 'models'" >&2; exit 2`)
	if !(ClaudeCode{}).Available() || !(Codex{}).Available() || !(Grok{}).Available() || !(OpenCode{}).Available() || !(Agy{}).Available() {
		t.Fatalf("unreadable status should read as ready: claude=%v codex=%v grok=%v opencode=%v agy=%v",
			(ClaudeCode{}).Available(), (Codex{}).Available(), (Grok{}).Available(), (OpenCode{}).Available(), (Agy{}).Available())
	}
}

func TestNewRegistryRejectsUnusableConfiguration(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if _, err := NewRegistry("claude", ClaudeCode{}, ClaudeCode{Model: "sonnet"}); err == nil {
		t.Fatal("a duplicate agent name should be rejected, not silently dropped")
	}
	if _, err := NewRegistry("gemini", ClaudeCode{}, Codex{}); err == nil {
		t.Fatal("a default that isn't one of the agents should be rejected")
	}
}

// TestAutoRefresh covers the registry's own refresh loop: a CLI installed
// after startup is discovered without an explicit Refresh call.
func TestAutoRefresh(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // start with no agent CLIs installed
	r := newRegistry(t, "claude", ClaudeCode{}, Codex{}, Grok{})
	stop := r.AutoRefresh(5 * time.Millisecond)
	defer stop()

	stubBin(t, "grok", "exit 0")
	deadline := time.Now().Add(5 * time.Second)
	for !r.IsAvailable("grok") {
		if time.Now().After(deadline) {
			t.Fatal("AutoRefresh never discovered the newly installed grok CLI")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestClaudeRun(t *testing.T) {
	stubBin(t, "claude", `printf '{"type":"result","subtype":"success","session_id":"sess-1","result":"args: %s","total_cost_usd":0.25}' "$*"`)
	res, err := ClaudeCode{Model: "sonnet"}.Run(context.Background(), t.TempDir(), "do it", "prev", "")
	if err != nil {
		t.Fatal(err)
	}
	if res.SessionID != "sess-1" || res.CostUSD != 0.25 {
		t.Fatalf("result = %+v", res)
	}
	for _, want := range []string{"-p", "--output-format json", "--resume prev", "--model sonnet", "do it"} {
		if !strings.Contains(res.Result, want) {
			t.Errorf("claude args missing %q: %s", want, res.Result)
		}
	}
}

func TestClaudeFailedRunReturnsReportedOutputAndCost(t *testing.T) {
	stubBin(t, "claude", `printf '{"type":"result","subtype":"error","is_error":true,"session_id":"sess-fail","result":"partial output","total_cost_usd":0.4}'`)
	res, err := (ClaudeCode{}).Run(context.Background(), t.TempDir(), "do it", "", "")
	if err == nil {
		t.Fatal("failed Claude result should surface as an error")
	}
	if res == nil || res.SessionID != "sess-fail" || res.Result != "partial output" || res.CostUSD != 0.4 {
		t.Fatalf("partial result = %+v", res)
	}
}

func TestCodexRunParsesJSONL(t *testing.T) {
	// Emit a representative JSONL stream and echo args into an agent_message.
	stubBin(t, "codex", `
printf '{"type":"thread.started","thread_id":"th-42"}\n'
printf '{"type":"turn.started","model":"gpt-5.4-mini"}\n'
printf '{"type":"item.completed","item":{"type":"agent_message","text":"args: %s"}}\n' "$*"
printf '{"type":"turn.completed","usage":{"input_tokens":1000,"cached_input_tokens":400,"output_tokens":200,"reasoning_output_tokens":50}}\n'
printf '{"type":"turn.completed"}\n'`)
	res, err := Codex{}.Run(context.Background(), t.TempDir(), "build it", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if res.SessionID != "th-42" {
		t.Fatalf("session id = %q, want th-42", res.SessionID)
	}
	if !closeEnough(res.CostUSD, 0.00138) {
		t.Fatalf("cost = %.8f, want %.8f", res.CostUSD, 0.00138)
	}
	for _, want := range []string{"exec", "--json", "--dangerously-bypass-approvals-and-sandbox", "build it"} {
		if !strings.Contains(res.Result, want) {
			t.Errorf("codex args missing %q: %s", want, res.Result)
		}
	}
}

func TestCodexResumeUsesResumeSubcommandAndKeepsID(t *testing.T) {
	stubBin(t, "codex", `
printf '{"type":"thread.started","thread_id":"ignored-new-id"}\n'
printf '{"type":"agent_message","text":"args: %s"}\n' "$*"
printf '{"type":"turn.completed","usage":{"input_tokens":2000,"cached_input_tokens":500,"output_tokens":100}}\n'`)
	res, err := Codex{Model: "o4-mini"}.Run(context.Background(), t.TempDir(), "fix it", "th-99", "")
	if err != nil {
		t.Fatal(err)
	}
	// Resuming keeps the original id, not whatever the stream reports.
	if res.SessionID != "th-99" {
		t.Fatalf("session id = %q, want th-99 (resume id preserved)", res.SessionID)
	}
	if !closeEnough(res.CostUSD, 0.0022275) {
		t.Fatalf("cost = %.8f, want %.8f", res.CostUSD, 0.0022275)
	}
	for _, want := range []string{"exec resume th-99", "--model o4-mini", "fix it"} {
		if !strings.Contains(res.Result, want) {
			t.Errorf("codex resume args missing %q: %s", want, res.Result)
		}
	}
}

func TestCodexReportsError(t *testing.T) {
	stubBin(t, "codex", `
printf '{"type":"thread.started","thread_id":"th-fail"}\n'
printf '{"type":"agent_message","text":"partial output"}\n'
printf '{"type":"turn.completed","usage":{"input_tokens":100,"output_tokens":10}}\n'
printf '{"type":"error","message":"boom"}\n'`)
	res, err := (Codex{}).Run(context.Background(), t.TempDir(), "x", "", "")
	if err == nil {
		t.Fatal("codex error event should surface as an error")
	} else if !strings.Contains(err.Error(), "boom") {
		t.Fatalf("error should include the message: %v", err)
	}
	if res == nil || res.SessionID != "th-fail" || res.Result != "partial output" || res.CostUSD == 0 {
		t.Fatalf("partial result = %+v", res)
	}
}

func TestCodexMissingThreadID(t *testing.T) {
	stubBin(t, "codex", `printf '{"type":"agent_message","text":"hi"}\n'`)
	if _, err := (Codex{}).Run(context.Background(), t.TempDir(), "x", "", ""); err == nil {
		t.Fatal("missing thread id should error")
	}
}

func TestCodexNonZeroExit(t *testing.T) {
	stubBin(t, "codex", `echo "fatal: nope" >&2; exit 1`)
	if _, err := (Codex{}).Run(context.Background(), t.TempDir(), "x", "", ""); err == nil {
		t.Fatal("non-zero exit should error")
	} else if !strings.Contains(err.Error(), "nope") {
		t.Fatalf("error should include stderr: %v", err)
	}
}

func TestCodexCumulativeUsagePricedIncrementally(t *testing.T) {
	// Codex reports usage as cumulative totals, so two snapshots must cost the
	// same as the final one priced once, not the sum of both.
	_, _, cost, _, errMsg := parseCodexOutput([]byte(`
{"type":"thread.started","thread_id":"th-1"}
{"type":"turn.started","model":"gpt-5.4-mini"}
{"type":"turn.completed","usage":{"input_tokens":1000,"cached_input_tokens":400,"output_tokens":200,"reasoning_output_tokens":50}}
{"type":"turn.completed","usage":{"input_tokens":3000,"cached_input_tokens":1400,"output_tokens":600,"reasoning_output_tokens":150}}
`), "", codexUsage{})
	if errMsg != "" {
		t.Fatalf("unexpected error: %s", errMsg)
	}
	// Final cumulative totals at gpt-5.4-mini prices:
	// (1600 uncached * 0.75 + 1400 cached * 0.075 + 600 output * 4.5) / 1M.
	if !closeEnough(cost, 0.004005) {
		t.Fatalf("cost = %.8f, want %.8f", cost, 0.004005)
	}
}

func TestCodexCumulativeUsagePricesEachIncrementAtCurrentModel(t *testing.T) {
	_, _, cost, _, errMsg := parseCodexOutput([]byte(`
{"type":"thread.started","thread_id":"th-1"}
{"type":"turn.started","model":"gpt-5.4-mini"}
{"type":"turn.completed","usage":{"input_tokens":1000,"cached_input_tokens":400,"output_tokens":200,"reasoning_output_tokens":50}}
{"type":"turn.started","model":"o4-mini"}
{"type":"turn.completed","usage":{"input_tokens":3000,"cached_input_tokens":900,"output_tokens":300,"reasoning_output_tokens":150}}
`), "", codexUsage{})
	if errMsg != "" {
		t.Fatalf("unexpected error: %s", errMsg)
	}
	// First snapshot at gpt-5.4-mini: (600*0.75 + 400*0.075 + 200*4.5) / 1M = 0.00138.
	// Increment at o4-mini: (1500*1.1 + 500*0.275 + 100*4.4) / 1M = 0.0022275.
	if !closeEnough(cost, 0.0036075) {
		t.Fatalf("cost = %.8f, want %.8f", cost, 0.0036075)
	}
}

func TestCodexResumePricesOnlyTheIncrementOverStoredState(t *testing.T) {
	// First run establishes the thread and its cumulative usage baseline.
	stubBin(t, "codex", `
printf '{"type":"thread.started","thread_id":"th-7"}\n'
printf '{"type":"turn.started","model":"gpt-5.4-mini"}\n'
printf '{"type":"agent_message","text":"first"}\n'
printf '{"type":"turn.completed","usage":{"input_tokens":1000,"cached_input_tokens":400,"output_tokens":200,"reasoning_output_tokens":50}}\n'`)
	first, err := (Codex{}).Run(context.Background(), t.TempDir(), "build it", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if first.ResumeState == "" {
		t.Fatal("first run should report resume state")
	}
	if !closeEnough(first.CostUSD, 0.00138) {
		t.Fatalf("first cost = %.8f, want %.8f", first.CostUSD, 0.00138)
	}

	// The resumed run reports thread-cumulative totals; seeded with the first
	// run's state, only the increment is priced — not the whole history again.
	stubBin(t, "codex", `
printf '{"type":"thread.started","thread_id":"th-7"}\n'
printf '{"type":"turn.started","model":"gpt-5.4-mini"}\n'
printf '{"type":"agent_message","text":"second"}\n'
printf '{"type":"turn.completed","usage":{"input_tokens":3000,"cached_input_tokens":1400,"output_tokens":600,"reasoning_output_tokens":150}}\n'`)
	second, err := (Codex{}).Run(context.Background(), t.TempDir(), "keep going", "th-7", first.ResumeState)
	if err != nil {
		t.Fatal(err)
	}
	// Increment: (1000 uncached * 0.75 + 1000 cached * 0.075 + 400 output * 4.5) / 1M.
	if !closeEnough(second.CostUSD, 0.002625) {
		t.Fatalf("resumed cost = %.8f, want %.8f (increment only)", second.CostUSD, 0.002625)
	}
	if second.ResumeState == first.ResumeState {
		t.Fatal("resumed run should advance the stored baseline")
	}
}

func TestCodexIgnoresResumeStateFromAnotherThread(t *testing.T) {
	// State recorded for a different conversation must not offset this one.
	state := `{"thread_id":"th-other","usage":{"input_tokens":900,"output_tokens":100}}`
	stubBin(t, "codex", `
printf '{"type":"thread.started","thread_id":"th-7"}\n'
printf '{"type":"turn.started","model":"gpt-5.4-mini"}\n'
printf '{"type":"agent_message","text":"hi"}\n'
printf '{"type":"turn.completed","usage":{"input_tokens":1000,"cached_input_tokens":400,"output_tokens":200,"reasoning_output_tokens":50}}\n'`)
	res, err := (Codex{}).Run(context.Background(), t.TempDir(), "x", "th-7", state)
	if err != nil {
		t.Fatal(err)
	}
	// Full totals priced, exactly as with no state at all.
	if !closeEnough(res.CostUSD, 0.00138) {
		t.Fatalf("cost = %.8f, want %.8f (mismatched state ignored)", res.CostUSD, 0.00138)
	}
}

func TestCodexResumeStateKeptWhenRunReportsNoUsage(t *testing.T) {
	// A resumed run that dies before any usage event must hand the previous
	// baseline back unchanged, or the following resume would re-price history.
	seed := `{"thread_id":"th-7","usage":{"input_tokens":1000,"cached_input_tokens":400,"output_tokens":200}}`
	stubBin(t, "codex", `
printf '{"type":"thread.started","thread_id":"th-7"}\n'
printf '{"type":"error","message":"boom"}\n'`)
	res, runErr := (Codex{}).Run(context.Background(), t.TempDir(), "x", "th-7", seed)
	if runErr == nil {
		t.Fatal("codex error event should surface as an error")
	}
	if res.CostUSD != 0 {
		t.Fatalf("cost = %.8f, want 0 (no usage reported)", res.CostUSD)
	}
	if res.ResumeState != seed {
		t.Fatalf("resume state = %s, want previous baseline %s", res.ResumeState, seed)
	}
}

func TestCodexTokenPrices(t *testing.T) {
	// Standard API text-token prices per 1M tokens, verified against the
	// official OpenAI model pages. Pro models have no cached-input discount,
	// and a model on a promotional rate (gpt-5.6-sol) is held at its standard
	// one.
	want := map[string]codexTokenPrice{
		"gpt-6.2-astra": {InputPerM: 8, CachedInputPerM: 0.4, OutputPerM: 40},
		"gpt-6.2-sol":   {InputPerM: 2, CachedInputPerM: 0.1, OutputPerM: 10},
		"gpt-6.1-sol":   {InputPerM: 2, CachedInputPerM: 0.1, OutputPerM: 10},
		"gpt-6.1-terra": {InputPerM: 1, CachedInputPerM: 0.05, OutputPerM: 5},
		"gpt-6-astra":   {InputPerM: 10, CachedInputPerM: 1, OutputPerM: 50},
		"gpt-6-sol":     {InputPerM: 2, CachedInputPerM: 0.2, OutputPerM: 10},
		"gpt-6-luna":    {InputPerM: 0.1, CachedInputPerM: 0.01, OutputPerM: 0.5},
		"gpt-5.6-sol":   {InputPerM: 5, CachedInputPerM: 0.5, OutputPerM: 30},
		"gpt-5.6-terra": {InputPerM: 2, CachedInputPerM: 0.2, OutputPerM: 12},
		"gpt-5.6-luna":  {InputPerM: 0.2, CachedInputPerM: 0.02, OutputPerM: 1.2},
		"gpt-5.5":       {InputPerM: 5, CachedInputPerM: 0.5, OutputPerM: 30},
		"gpt-5.5-pro":   {InputPerM: 30, CachedInputPerM: 30, OutputPerM: 180},
		"gpt-5.4":       {InputPerM: 2.5, CachedInputPerM: 0.25, OutputPerM: 15},
		"gpt-5.4-mini":  {InputPerM: 0.75, CachedInputPerM: 0.075, OutputPerM: 4.5},
		"gpt-5.4-nano":  {InputPerM: 0.2, CachedInputPerM: 0.02, OutputPerM: 1.25},
		"gpt-5.4-pro":   {InputPerM: 30, CachedInputPerM: 30, OutputPerM: 180},
		"gpt-5.2":       {InputPerM: 1.75, CachedInputPerM: 0.175, OutputPerM: 14},
		"gpt-5.2-pro":   {InputPerM: 21, CachedInputPerM: 21, OutputPerM: 168},
		"gpt-5.1":       {InputPerM: 1.25, CachedInputPerM: 0.125, OutputPerM: 10},
		"gpt-5":         {InputPerM: 1.25, CachedInputPerM: 0.125, OutputPerM: 10},
		"gpt-5-mini":    {InputPerM: 0.25, CachedInputPerM: 0.025, OutputPerM: 2},
		"gpt-5-nano":    {InputPerM: 0.05, CachedInputPerM: 0.005, OutputPerM: 0.4},
		"gpt-5-pro":     {InputPerM: 15, CachedInputPerM: 15, OutputPerM: 120},
		"gpt-4.1":       {InputPerM: 2, CachedInputPerM: 0.5, OutputPerM: 8},
		"gpt-4.1-mini":  {InputPerM: 0.4, CachedInputPerM: 0.1, OutputPerM: 1.6},
		"gpt-4.1-nano":  {InputPerM: 0.1, CachedInputPerM: 0.025, OutputPerM: 0.4},
		"o3":            {InputPerM: 2, CachedInputPerM: 0.5, OutputPerM: 8},
		"o4-mini":       {InputPerM: 1.1, CachedInputPerM: 0.275, OutputPerM: 4.4},
	}
	if len(codexTokenPrices) != len(want) {
		t.Fatalf("price table has %d entries, want %d", len(codexTokenPrices), len(want))
	}
	for model, wantPrice := range want {
		if got := codexTokenPrices[model]; got != wantPrice {
			t.Errorf("%s price = %+v, want %+v", model, got, wantPrice)
		}
	}
}

func TestCodexPricesDisplayNameModel(t *testing.T) {
	// The CLI names the model on turn.started; display names ("GPT-6-Astra",
	// "GPT-6.1 Terra") fold onto their slugs rather than falling through as
	// unknown.
	for _, tt := range []struct {
		model string
		want  float64
	}{
		// (600*10 + 400*1 + 200*50) / 1M = 0.0164.
		{"GPT-6-Astra", 0.0164},
		// (600*1 + 400*0.05 + 200*5) / 1M = 0.00162.
		{"GPT-6.1 Terra", 0.00162},
		// (600*2 + 400*0.1 + 200*10) / 1M = 0.00324.
		{"GPT-6.2-Sol", 0.00324},
	} {
		_, _, cost, _, errMsg := parseCodexOutput([]byte(`
{"type":"thread.started","thread_id":"th-1"}
{"type":"turn.started","model":"`+tt.model+`"}
{"type":"turn.completed","usage":{"input_tokens":1000,"cached_input_tokens":400,"output_tokens":200}}
`), "", codexUsage{})
		if errMsg != "" {
			t.Fatalf("%s: unexpected error: %s", tt.model, errMsg)
		}
		if math.Abs(cost-tt.want) > 1e-9 {
			t.Fatalf("%s: cost = %.8f, want %.8f", tt.model, cost, tt.want)
		}
	}
}

func TestCodexUnknownModelLeavesCostZero(t *testing.T) {
	_, _, cost, _, errMsg := parseCodexOutput([]byte(`
{"type":"thread.started","thread_id":"th-1"}
{"type":"turn.started","model":"local-model"}
{"type":"turn.completed","usage":{"input_tokens":1000,"cached_input_tokens":100,"output_tokens":100}}
`), "", codexUsage{})
	if errMsg != "" {
		t.Fatalf("unexpected error: %s", errMsg)
	}
	if cost != 0 {
		t.Fatalf("cost = %.8f, want zero for unknown model", cost)
	}
}

func TestGrokRun(t *testing.T) {
	stubBin(t, "grok", `printf '{"text":"args: %s","stopReason":"EndTurn","sessionId":"sess-g1","total_cost_usd":0.19}' "$*"`)
	res, err := Grok{Model: "grok-4.5"}.Run(context.Background(), t.TempDir(), "do it", "prev", "")
	if err != nil {
		t.Fatal(err)
	}
	if res.SessionID != "sess-g1" || res.CostUSD != 0.19 {
		t.Fatalf("result = %+v", res)
	}
	for _, want := range []string{"-p do it", "--output-format json", "--yolo", "--resume prev", "--model grok-4.5"} {
		if !strings.Contains(res.Result, want) {
			t.Errorf("grok args missing %q: %s", want, res.Result)
		}
	}
}

func TestGrokFailedRunReturnsReportedCost(t *testing.T) {
	// Failures may still include spend when the prompt reached the model.
	stubBin(t, "grok", `printf '{"type":"error","message":"boom","sessionId":"sess-fail","text":"partial","total_cost_usd":0.07}'; exit 1`)
	res, err := (Grok{}).Run(context.Background(), t.TempDir(), "x", "", "")
	if err == nil {
		t.Fatal("grok error object should surface as an error")
	} else if !strings.Contains(err.Error(), "boom") {
		t.Fatalf("error should include the message: %v", err)
	}
	if res == nil || res.SessionID != "sess-fail" || res.Result != "partial" || res.CostUSD != 0.07 {
		t.Fatalf("partial result = %+v", res)
	}
}

func TestGrokReportsErrorObject(t *testing.T) {
	stubBin(t, "grok", `printf '{"type":"error","message":"boom"}'; exit 1`)
	res, err := (Grok{}).Run(context.Background(), t.TempDir(), "x", "", "")
	if err == nil {
		t.Fatal("grok error object should surface as an error")
	} else if !strings.Contains(err.Error(), "boom") {
		t.Fatalf("error should include the message: %v", err)
	}
	if res == nil {
		t.Fatal("parsed Grok failure should return its partial result")
	}
}

// TestGrokOutputWithoutSessionIDFallsBackToTheChosenID: a result that omits
// sessionId is no longer a failure, because the id was never the CLI's to give
// — codey named the conversation when it started it.
func TestGrokOutputWithoutSessionIDFallsBackToTheChosenID(t *testing.T) {
	argsFile := filepath.Join(t.TempDir(), "args")
	stubBin(t, "grok", `echo "$*" > `+argsFile+`; printf '{"text":"hi","stopReason":"EndTurn"}'`)
	res, err := (Grok{}).Run(context.Background(), t.TempDir(), "x", "", "")
	if err != nil {
		t.Fatalf("output without sessionId should succeed: %v", err)
	}
	args, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	if want := "--session-id " + res.SessionID; !strings.Contains(string(args), want) {
		t.Fatalf("args %q lack %q", args, want)
	}
}

func TestGrokNonZeroExit(t *testing.T) {
	stubBin(t, "grok", `echo "fatal: nope" >&2; exit 1`)
	if _, err := (Grok{}).Run(context.Background(), t.TempDir(), "x", "", ""); err == nil {
		t.Fatal("non-zero exit should error")
	} else if !strings.Contains(err.Error(), "nope") {
		t.Fatalf("error should include stderr: %v", err)
	}
}

func TestOpenCodeRun(t *testing.T) {
	stubBin(t, "opencode", `
printf '{"type":"step_start","sessionID":"ses-1","part":{"type":"step-start"}}\n'
printf '{"type":"text","sessionID":"ses-1","part":{"type":"text","messageID":"msg-1","text":"args: %s"}}\n' "$*"
printf '{"type":"step_finish","sessionID":"ses-1","part":{"type":"step-finish","reason":"stop","cost":0.05}}\n'`)
	res, err := OpenCode{Model: "anthropic/claude-sonnet-4"}.Run(context.Background(), t.TempDir(), "do it", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if res.SessionID != "ses-1" || res.CostUSD != 0.05 {
		t.Fatalf("result = %+v", res)
	}
	for _, want := range []string{"run", "--format json", "--auto", "--model anthropic/claude-sonnet-4", "do it"} {
		if !strings.Contains(res.Result, want) {
			t.Errorf("opencode args missing %q: %s", want, res.Result)
		}
	}
}

// TestOpenCodeRunCollectsFinalMessageAndStepsCost covers the stream shapes that
// matter: interim assistant text in earlier messages is dropped in favour of the
// final message, and each step_finish reports its own cost, which is summed.
func TestOpenCodeRunCollectsFinalMessageAndStepsCost(t *testing.T) {
	stubBin(t, "opencode", `
printf '{"type":"step_start","sessionID":"s1","part":{"type":"step-start"}}\n'
printf '{"type":"text","sessionID":"s1","part":{"type":"text","messageID":"m1","text":"interim"}}\n'
printf '{"type":"step_finish","sessionID":"s1","part":{"type":"step-finish","reason":"tool-calls","cost":0.01}}\n'
printf '{"type":"step_start","sessionID":"s1","part":{"type":"step-start"}}\n'
printf '{"type":"text","sessionID":"s1","part":{"type":"text","messageID":"m2","text":"final answer"}}\n'
printf '{"type":"step_finish","sessionID":"s1","part":{"type":"step-finish","reason":"stop","cost":0.03}}\n'`)
	res, err := (OpenCode{}).Run(context.Background(), t.TempDir(), "do it", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if res.SessionID != "s1" {
		t.Fatalf("session id = %q, want s1", res.SessionID)
	}
	if res.Result != "final answer" {
		t.Fatalf("result = %q, want the final message only", res.Result)
	}
	if !closeEnough(res.CostUSD, 0.04) {
		t.Fatalf("cost = %.8f, want 0.04 (both steps)", res.CostUSD)
	}
}

// TestOpenCodeFreeTierPricedFromTokens covers the reason steps are priced from
// their tokens at all: the free DeepSeek-V4.1-Flash tier stamps every step
// cost 0, so the reported figure would value a whole run at nothing.
func TestOpenCodeFreeTierPricedFromTokens(t *testing.T) {
	stubBin(t, "opencode", `
printf '{"type":"step_finish","sessionID":"s1","part":{"type":"step-finish","reason":"tool-calls","cost":0,"tokens":{"total":1100,"input":1000,"output":100,"reasoning":0,"cache":{"read":0,"write":0}}}}\n'
printf '{"type":"step_finish","sessionID":"s1","part":{"type":"step-finish","reason":"stop","cost":0,"tokens":{"total":7910,"input":7613,"output":11,"reasoning":45,"cache":{"read":241,"write":0}}}}\n'`)
	res, err := OpenCode{Model: "opencode/deepseek-v4.1-flash-free"}.Run(context.Background(), t.TempDir(), "do it", "", "")
	if err != nil {
		t.Fatal(err)
	}
	// At standard (peak) list rates: (1000*0.3 + 100*1.2)/1M = 0.00042, plus
	// (7613*0.3 + 241*0.006 + 56*1.2)/1M = 0.002352546.
	if !closeEnough(res.CostUSD, 0.002772546) {
		t.Fatalf("cost = %.9f, want 0.002772546 (both steps at list rates)", res.CostUSD)
	}
}

// TestOpenCodeBillsReasoningTokensAsOutput pins the token buckets apart. The
// reported total is input + output + reasoning + cache.read, so reasoning is
// its own bucket rather than part of output, and dropping it would understate
// a thinking-heavy run.
func TestOpenCodeBillsReasoningTokensAsOutput(t *testing.T) {
	stubBin(t, "opencode", `
printf '{"type":"step_finish","sessionID":"s1","part":{"type":"step-finish","reason":"stop","cost":0,"tokens":{"total":1000,"input":0,"output":0,"reasoning":1000,"cache":{"read":0,"write":0}}}}\n'`)
	res, err := OpenCode{Model: "deepseek-v4.1-flash"}.Run(context.Background(), t.TempDir(), "do it", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !closeEnough(res.CostUSD, 0.0012) {
		t.Fatalf("cost = %.8f, want 0.0012 (1000 reasoning tokens at the output rate)", res.CostUSD)
	}
}

// TestOpenCodeUnpricedModelKeepsReportedCost covers the fallback: a model with
// no price entry cannot be valued from tokens, so what the CLI reported stands
// even though token counts are present.
func TestOpenCodeUnpricedModelKeepsReportedCost(t *testing.T) {
	stubBin(t, "opencode", `
printf '{"type":"step_finish","sessionID":"s1","part":{"type":"step-finish","reason":"stop","cost":0.05,"tokens":{"input":1000,"output":100}}}\n'`)
	res, err := OpenCode{Model: "anthropic/claude-sonnet-4"}.Run(context.Background(), t.TempDir(), "do it", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !closeEnough(res.CostUSD, 0.05) {
		t.Fatalf("cost = %.8f, want the reported 0.05", res.CostUSD)
	}
}

func TestOpenCodeTokenPrices(t *testing.T) {
	// Standard list prices per 1M tokens. DeepSeek-V4.1-Flash uses its peak
	// (non-discounted) API rate rather than the half-price off-peak discount.
	want := map[string]opencodeTokenPrice{
		"deepseek-v4.1-flash-free": {InputPerM: 0.3, CacheReadPerM: 0.006, OutputPerM: 1.2},
		"deepseek-v4.1-flash":      {InputPerM: 0.3, CacheReadPerM: 0.006, OutputPerM: 1.2},
	}
	if len(opencodeTokenPrices) != len(want) {
		t.Fatalf("price table has %d entries, want %d", len(opencodeTokenPrices), len(want))
	}
	for model, wantPrice := range want {
		if got := opencodeTokenPrices[model]; got != wantPrice {
			t.Errorf("%s price = %+v, want %+v", model, got, wantPrice)
		}
	}
}

func TestOpenCodeDefaultModelPricedFromTokens(t *testing.T) {
	// An unpinned opencode run uses the host default (deepseek-v4.1-flash-free)
	// at its standard (peak, non-discounted) list rates.
	stubBin(t, "opencode", `
printf '{"type":"step_finish","sessionID":"s1","part":{"type":"step-finish","reason":"stop","cost":0,"tokens":{"total":1600,"input":1000,"output":100,"reasoning":200,"cache":{"read":300,"write":0}}}}\n'`)
	res, err := (OpenCode{}).Run(context.Background(), t.TempDir(), "do it", "", "")
	if err != nil {
		t.Fatal(err)
	}
	// (1000*0.3 + 300*0.006 + 300*1.2) / 1M = 0.0006618.
	if !closeEnough(res.CostUSD, 0.0006618) {
		t.Fatalf("cost = %.8f, want 0.0006618", res.CostUSD)
	}
}

func TestNormalizeOpenCodeModel(t *testing.T) {
	// opencode records the model with its provider prefix and its tier suffix;
	// an unset model is whatever this host's opencode is configured for.
	for in, want := range map[string]string{
		"":                                  "deepseek-v4.1-flash-free",
		"opencode/deepseek-v4.1-flash-free": "deepseek-v4.1-flash-free",
		"deepseek-v4.1-flash":               "deepseek-v4.1-flash",
		" Anthropic/Claude-Sonnet-4 ":       "claude-sonnet-4",
	} {
		if got := normalizeOpenCodeModel(in); got != want {
			t.Errorf("normalizeOpenCodeModel(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestOpenCodeResumeKeepsIDWhenTheRunPrintsNothing covers the reason a resumed
// run reports the id it was given: opencode names a new conversation itself, so
// a resumed run cut short before it prints — by its timeout, by a crash — would
// otherwise leave the caller nothing to resume, even though the conversation it
// was resuming still exists.
func TestOpenCodeResumeKeepsIDWhenTheRunPrintsNothing(t *testing.T) {
	stubBin(t, "opencode", `echo "Error: interrupted" >&2; exit 1`)
	res, err := (OpenCode{}).Run(context.Background(), t.TempDir(), "keep going", "ses-9", "")
	if err == nil {
		t.Fatal("non-zero exit should error")
	}
	if res == nil || res.SessionID != "ses-9" {
		t.Fatalf("partial result = %+v, want the resumed session id", res)
	}
}

// TestOpenCodeResumeUsesSessionFlag tests that resuming keeps the conversation
// and continues in the same session rather than starting a new one.
func TestOpenCodeResumeUsesSessionFlag(t *testing.T) {
	stubBin(t, "opencode", `
printf '{"type":"step_start","sessionID":"ses-9","part":{"type":"step-start"}}\n'
printf '{"type":"text","sessionID":"ses-9","part":{"type":"text","messageID":"m1","text":"args: %s"}}\n' "$*"
printf '{"type":"step_finish","sessionID":"ses-9","part":{"type":"step-finish","reason":"stop"}}\n'`)
	res, err := (OpenCode{}).Run(context.Background(), t.TempDir(), "keep going", "ses-9", "")
	if err != nil {
		t.Fatal(err)
	}
	if res.SessionID != "ses-9" {
		t.Fatalf("resumed run reported %q, want ses-9", res.SessionID)
	}
	for _, want := range []string{"--session ses-9", "keep going"} {
		if !strings.Contains(res.Result, want) {
			t.Errorf("resume args missing %q: %s", want, res.Result)
		}
	}
}

// TestOpenCodeReportsError covers the fatal "error" event: it surfaces the
// message as an error but keeps the session id for resume.
func TestOpenCodeReportsError(t *testing.T) {
	stubBin(t, "opencode", `
printf '{"type":"step_start","sessionID":"ses-fail","part":{"type":"step-start"}}\n'
printf '{"type":"error","sessionID":"ses-fail","error":{"name":"UnknownError","data":{"message":"boom"}}}\n'`)
	res, err := (OpenCode{}).Run(context.Background(), t.TempDir(), "x", "", "")
	if err == nil {
		t.Fatal("error event should surface as an error")
	} else if !strings.Contains(err.Error(), "boom") {
		t.Fatalf("error should include the message: %v", err)
	}
	if res == nil || res.SessionID != "ses-fail" {
		t.Fatalf("partial result = %+v", res)
	}
}

func TestOpenCodeNonZeroExit(t *testing.T) {
	stubBin(t, "opencode", `echo "fatal: nope" >&2; exit 1`)
	if _, err := (OpenCode{}).Run(context.Background(), t.TempDir(), "x", "", ""); err == nil {
		t.Fatal("non-zero exit should error")
	} else if !strings.Contains(err.Error(), "nope") {
		t.Fatalf("error should include stderr: %v", err)
	}
}

func TestAgyRun(t *testing.T) {
	stubBin(t, "agy", `printf '{"conversation_id":"conv-1","status":"SUCCESS","response":"args: %s","duration_seconds":7.16,"num_turns":1}' "$*"`)
	res, err := Agy{Model: "gemini-3.8-flash-medium"}.Run(context.Background(), t.TempDir(), "do it", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if res.SessionID != "conv-1" {
		t.Fatalf("session id = %q, want conv-1", res.SessionID)
	}
	if res.CostUSD != 0 {
		t.Fatalf("cost = %v, want 0 (an envelope without usage prices nothing)", res.CostUSD)
	}
	for _, want := range []string{"-p", "--output-format json", "--dangerously-skip-permissions", "--model gemini-3.8-flash-medium", "do it"} {
		if !strings.Contains(res.Result, want) {
			t.Errorf("agy args missing %q: %s", want, res.Result)
		}
	}
}

// TestAgyPricesReportedUsage runs a verbatim envelope from the real CLI, so the
// field names the pricing depends on stay tied to what agy actually prints.
func TestAgyPricesReportedUsage(t *testing.T) {
	stubBin(t, "agy", `printf '{"conversation_id":"056ed9f4","status":"SUCCESS","response":"ok\\n","duration_seconds":1.150487,"num_turns":1,"usage":{"input_tokens":5140,"output_tokens":74,"thinking_tokens":73,"cache_read_tokens":8128,"total_tokens":5214}}'`)
	res, err := Agy{Model: "gemini-3.8-flash-medium"}.Run(context.Background(), t.TempDir(), "hi", "", "")
	if err != nil {
		t.Fatal(err)
	}
	// (5140*1.5 + 8128*0.15 + 74*7.5) / 1M = 0.0094842. Cache reads bill on top
	// of the full input count, and the 73 thinking tokens are already inside
	// output_tokens rather than a fourth charge.
	if !closeEnough(res.CostUSD, 0.0094842) {
		t.Fatalf("cost = %.8f, want 0.0094842", res.CostUSD)
	}
}

func TestAgyTokenPrices(t *testing.T) {
	// Published Gemini API list prices per 1M tokens. Models on introductory
	// rates (Gemini 4 Argon/Carbon through 2026-11-30 and Gemini 3.8/3.7/3.6
	// Flash through 2026-12-31) are held at their standard list rates.
	want := map[string]agyTokenPrice{
		"gemini-4-argon":    {InputPerM: 4, CacheReadPerM: 0.2, OutputPerM: 20},
		"gemini-4-carbon":   {InputPerM: 4, CacheReadPerM: 0.2, OutputPerM: 20},
		"gemini-4-neon":     {InputPerM: 3, CacheReadPerM: 0.15, OutputPerM: 15},
		"gemini-4-hydrogen": {InputPerM: 1.5, CacheReadPerM: 0.075, OutputPerM: 7.5},
		"gemini-3.8-flash":  {InputPerM: 1.5, CacheReadPerM: 0.15, OutputPerM: 7.5},
		"gemini-3.7-flash":  {InputPerM: 1.5, CacheReadPerM: 0.15, OutputPerM: 7.5},
		"gemini-3.6-flash":  {InputPerM: 1.5, CacheReadPerM: 0.15, OutputPerM: 7.5},
		"gemini-3.1-pro":    {InputPerM: 2, CacheReadPerM: 0.2, OutputPerM: 12},
	}
	if len(agyTokenPrices) != len(want) {
		t.Fatalf("price table has %d entries, want %d", len(agyTokenPrices), len(want))
	}
	for model, wantPrice := range want {
		if got := agyTokenPrices[model]; got != wantPrice {
			t.Errorf("%s price = %+v, want %+v", model, got, wantPrice)
		}
	}
}

func TestNormalizeAgyModel(t *testing.T) {
	for model, want := range map[string]string{
		// Every effort variant pays the same rate as its base model.
		"gemini-4-neon-xhigh":     "gemini-4-neon",
		"gemini-4-neon-high":      "gemini-4-neon",
		"gemini-4-argon-medium":   "gemini-4-argon",
		"gemini-4-hydrogen-xhigh": "gemini-4-hydrogen",
		"gemini-3.8-flash-high":   "gemini-3.8-flash",
		"gemini-3.8-flash-medium": "gemini-3.8-flash",
		"gemini-3.8-flash-low":    "gemini-3.8-flash",
		"gemini-3.1-pro-high":     "gemini-3.1-pro",
		"GEMINI-3.8-FLASH-LOW":    "gemini-3.8-flash",
		"  gemini-3.6-flash-low ": "gemini-3.6-flash",
		// A run that pins no model is priced at the host's agy default.
		"": "gemini-4-neon",
		// Only an effort suffix is stripped; nothing else is trimmed away.
		"claude-opus-4-6-thinking":     "claude-opus-4-6-thinking",
		"gpt-oss-120b-medium":          "gpt-oss-120b",
		"gemini-pro-orchestrator-neon": "gemini-pro-orchestrator-neon",
	} {
		if got := normalizeAgyModel(model); got != want {
			t.Errorf("normalizeAgyModel(%q) = %q, want %q", model, got, want)
		}
	}
}

// TestAgyUnpricedModelLeavesCostZero covers the models agy serves from other
// providers: Antigravity publishes no list rate for them, so they price at 0
// rather than at some other provider's rate.
func TestAgyUnpricedModelLeavesCostZero(t *testing.T) {
	stubBin(t, "agy", `printf '{"conversation_id":"conv-1","status":"SUCCESS","response":"ok","usage":{"input_tokens":5140,"output_tokens":74,"cache_read_tokens":8128,"total_tokens":5214}}'`)
	res, err := Agy{Model: "claude-opus-4-6-thinking"}.Run(context.Background(), t.TempDir(), "hi", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if res.CostUSD != 0 {
		t.Fatalf("cost = %.8f, want zero for an unpriced model", res.CostUSD)
	}
}

// TestAgyFailedRunStillPricesItsUsage keeps a failed turn's tokens on the
// books: agy bills for the work it did before the failure, and the run is
// recorded either way.
func TestAgyFailedRunStillPricesItsUsage(t *testing.T) {
	stubBin(t, "agy", `printf '{"conversation_id":"conv-fail","status":"ERROR","response":"","error":"boom","usage":{"input_tokens":1000000,"output_tokens":0,"cache_read_tokens":0}}'; exit 1`)
	res, err := Agy{Model: "gemini-3.8-flash-high"}.Run(context.Background(), t.TempDir(), "hi", "", "")
	if err == nil {
		t.Fatal("expected an error")
	}
	if res == nil {
		t.Fatal("expected a result carrying the conversation id")
	}
	if !closeEnough(res.CostUSD, 1.5) {
		t.Fatalf("cost = %.8f, want 1.5", res.CostUSD)
	}
}

// TestAgyPrintTimeoutOutlastsTheCallerDeadline covers the reason agy is handed
// a --print-timeout at all: its own default is 5 minutes, and it reports
// hitting it as an ordinary run failure, which is neither checkpointed nor
// resumed. The flag has to outlast the caller's deadline so AgentTimeout stays
// the deadline that fires, as it is for every other agent.
func TestAgyPrintTimeoutOutlastsTheCallerDeadline(t *testing.T) {
	stubBin(t, "agy", `printf '{"conversation_id":"conv-1","status":"SUCCESS","response":"args: %s"}' "$*"`)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	res, err := (Agy{}).Run(ctx, t.TempDir(), "do it", "", "")
	if err != nil {
		t.Fatal(err)
	}
	timeout := agyFlagValue(t, res.Result, "--print-timeout")
	if timeout <= 30*time.Minute {
		t.Fatalf("--print-timeout = %s, want more than the 30m caller deadline", timeout)
	}
}

// TestAgyPrintTimeoutWithoutACallerDeadline covers the same flag when there is
// no deadline to outlast: agy still needs a value, and the 5-minute default
// would cap a run codey never meant to bound.
func TestAgyPrintTimeoutWithoutACallerDeadline(t *testing.T) {
	stubBin(t, "agy", `printf '{"conversation_id":"conv-1","status":"SUCCESS","response":"args: %s"}' "$*"`)
	res, err := (Agy{}).Run(context.Background(), t.TempDir(), "do it", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if timeout := agyFlagValue(t, res.Result, "--print-timeout"); timeout != agyUnboundedPrintTimeout {
		t.Fatalf("--print-timeout = %s, want %s", timeout, agyUnboundedPrintTimeout)
	}
}

// agyFlagValue pulls a duration flag's value out of the argument line the agy
// stub echoes back, failing the test if it is missing or unparseable — agy
// rejects a malformed duration outright, so the value has to be a real one.
func agyFlagValue(t *testing.T, args, flag string) time.Duration {
	t.Helper()
	fields := strings.Fields(args)
	for i, f := range fields {
		if f != flag {
			continue
		}
		if i+1 >= len(fields) {
			t.Fatalf("%s has no value: %s", flag, args)
		}
		d, err := time.ParseDuration(fields[i+1])
		if err != nil {
			t.Fatalf("%s = %q, which agy would reject: %v", flag, fields[i+1], err)
		}
		return d
	}
	t.Fatalf("args missing %s: %s", flag, args)
	return 0
}

// TestAgyResumeUsesConversationFlagAndKeepsID covers resuming: the run names
// the conversation with --conversation, and the reported id is the resumed one
// rather than whatever the stream claims.
func TestAgyResumeUsesConversationFlagAndKeepsID(t *testing.T) {
	stubBin(t, "agy", `
printf '{"conversation_id":"ignored-new-id","status":"SUCCESS","response":"args: %s"}\n' "$*"`)
	res, err := (Agy{}).Run(context.Background(), t.TempDir(), "keep going", "conv-9", "")
	if err != nil {
		t.Fatal(err)
	}
	if res.SessionID != "conv-9" {
		t.Fatalf("resumed run reported %q, want conv-9", res.SessionID)
	}
	for _, want := range []string{"--conversation conv-9", "keep going"} {
		if !strings.Contains(res.Result, want) {
			t.Errorf("resume args missing %q: %s", want, res.Result)
		}
	}
}

// TestAgyResumeKeepsIDWhenTheRunPrintsNothing covers the reason a resumed run
// reports the id it was given: a resumed run cut short before it prints — by
// its timeout, by a crash — would otherwise leave the caller nothing to
// resume, even though the conversation it was resuming still exists.
func TestAgyResumeKeepsIDWhenTheRunPrintsNothing(t *testing.T) {
	stubBin(t, "agy", `echo "Error: interrupted" >&2; exit 1`)
	res, err := (Agy{}).Run(context.Background(), t.TempDir(), "keep going", "conv-9", "")
	if err == nil {
		t.Fatal("non-zero exit should error")
	}
	if res == nil || res.SessionID != "conv-9" {
		t.Fatalf("partial result = %+v, want the resumed conversation id", res)
	}
}

// TestAgyReportsError covers the failure envelope: the error surfaces while
// the conversation id is kept for resume.
func TestAgyReportsError(t *testing.T) {
	stubBin(t, "agy", `printf '{"conversation_id":"conv-fail","status":"ERROR","response":"","error":"boom"}'`)
	res, err := (Agy{}).Run(context.Background(), t.TempDir(), "x", "", "")
	if err == nil {
		t.Fatal("error envelope should surface as an error")
	} else if !strings.Contains(err.Error(), "boom") {
		t.Fatalf("error should include the message: %v", err)
	}
	if res == nil || res.SessionID != "conv-fail" {
		t.Fatalf("partial result = %+v", res)
	}
}

func TestAgyMissingConversationID(t *testing.T) {
	stubBin(t, "agy", `printf '{"status":"SUCCESS","response":"hi"}'`)
	if _, err := (Agy{}).Run(context.Background(), t.TempDir(), "x", "", ""); err == nil {
		t.Fatal("missing conversation id should error")
	}
}

func TestAgyNonZeroExit(t *testing.T) {
	stubBin(t, "agy", `echo "fatal: nope" >&2; exit 1`)
	if _, err := (Agy{}).Run(context.Background(), t.TempDir(), "x", "", ""); err == nil {
		t.Fatal("non-zero exit should error")
	} else if !strings.Contains(err.Error(), "nope") {
		t.Fatalf("error should include stderr: %v", err)
	}
}

// TestNewConversationIsResumableAfterAKilledRun covers the reason codey names
// the conversation instead of reading the name back: a CLI that is killed —
// by its timeout, by a usage limit, by a crash — prints nothing to read, and
// without the id every turn the conversation holds is stranded. Both agents
// that support it must report the id they were given even from a run that
// produced no output at all.
func TestNewConversationIsResumableAfterAKilledRun(t *testing.T) {
	argsFile := filepath.Join(t.TempDir(), "args")
	for _, tt := range []struct {
		agent Agent
		bin   string
	}{
		{ClaudeCode{}, "claude"},
		{Grok{}, "grok"},
	} {
		t.Run(tt.bin, func(t *testing.T) {
			// A CLI that dies before writing anything to stdout.
			stubBin(t, tt.bin, `echo "$*" > `+argsFile+`; echo "killed" >&2; exit 137`)
			res, err := tt.agent.Run(context.Background(), t.TempDir(), "do it", "", "")
			if err == nil {
				t.Fatal("a CLI that died should surface as an error")
			}
			if res == nil {
				t.Fatal("a failed run must still report the conversation it started, or the work is stranded")
			}
			if res.SessionID == "" {
				t.Fatal("no conversation id from a run that printed nothing")
			}
			args, readErr := os.ReadFile(argsFile)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if want := "--session-id " + res.SessionID; !strings.Contains(string(args), want) {
				t.Fatalf("the run must be started under the reported id: args %q lack %q", args, want)
			}
		})
	}
}

// TestResumeKeepsTheConversationID: resuming names the conversation with
// --resume, so no new id is minted and the session keeps the one it had.
func TestResumeKeepsTheConversationID(t *testing.T) {
	argsFile := filepath.Join(t.TempDir(), "args")
	for _, tt := range []struct {
		agent Agent
		bin   string
	}{
		{ClaudeCode{}, "claude"},
		{Grok{}, "grok"},
	} {
		t.Run(tt.bin, func(t *testing.T) {
			stubBin(t, tt.bin, `echo "$*" > `+argsFile+`; exit 1`)
			res, err := tt.agent.Run(context.Background(), t.TempDir(), "do it", "prev-session", "")
			if err == nil {
				t.Fatal("expected the failed run to error")
			}
			if res == nil || res.SessionID != "prev-session" {
				t.Fatalf("resumed run reported %+v, want the resumed conversation", res)
			}
			args, readErr := os.ReadFile(argsFile)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if !strings.Contains(string(args), "--resume prev-session") || strings.Contains(string(args), "--session-id") {
				t.Fatalf("resume should use --resume alone: %q", args)
			}
		})
	}
}

// shortWaitDelay shrinks the grace period runCLI gives a cancelled CLI, so
// tests that exercise cleanup don't have to wait out the production value.
func shortWaitDelay(t *testing.T) {
	t.Helper()
	prev := cliWaitDelay
	cliWaitDelay = 500 * time.Millisecond
	t.Cleanup(func() { cliWaitDelay = prev })
}

// TestRunCLIDeadlineKillsTheWholeTree covers the cancellation path: an agent
// that ignores the interrupt and has left a child running must not hold the
// turn open past its deadline, and nothing it spawned may outlive it.
func TestRunCLIDeadlineKillsTheWholeTree(t *testing.T) {
	shortWaitDelay(t)
	marker := filepath.Join(t.TempDir(), "survivor")
	stubBin(t, "hang", backgroundChild(marker)+`sleep 5`)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	started := time.Now()
	if _, _, err := runCLI(ctx, t.TempDir(), "hang"); err == nil {
		t.Fatal("a cancelled run should report an error")
	}
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("runCLI returned %v after its deadline, want the deadline plus at most the wait delay", elapsed)
	}
	assertNoSurvivor(t, marker)
}

// TestRunCLICompletesWithLeftoverChild covers the other half: a CLI that ran to
// completion but left a background process holding the output pipes. The turn
// is a success — the CLI's own output is complete — and the leftover process is
// cleaned up rather than left running in a workspace about to be deleted.
func TestRunCLICompletesWithLeftoverChild(t *testing.T) {
	shortWaitDelay(t)
	marker := filepath.Join(t.TempDir(), "survivor")
	stubBin(t, "daemonize", backgroundChild(marker)+`echo done; exit 0`)

	started := time.Now()
	stdout, _, err := runCLI(context.Background(), t.TempDir(), "daemonize")
	if err != nil {
		t.Fatalf("a CLI that exited 0 should not fail because it left a child behind: %v", err)
	}
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("runCLI blocked %v on a leftover child, want at most the wait delay", elapsed)
	}
	if !strings.Contains(string(stdout), "done") {
		t.Fatalf("stdout = %q, want the CLI's own output", stdout)
	}
	assertNoSurvivor(t, marker)
}

// backgroundChild is the first half of a stub CLI: a background process that
// inherits the run's output pipes and touches marker if it lives long enough —
// what a coding agent leaves behind when it backgrounds a dev server or a test
// runner. It is a process of its own rather than a shell construct, so it
// outlives its parent exactly as a real one would.
func backgroundChild(marker string) string {
	return `/bin/sh -c 'sleep 2; touch ` + marker + `' & `
}

// assertNoSurvivor waits past the point where a process left behind by the
// stub would have written its marker, and fails if it did.
func assertNoSurvivor(t *testing.T, marker string) {
	t.Helper()
	time.Sleep(3 * time.Second)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a process spawned by the CLI outlived the run")
	}
}

func closeEnough(got, want float64) bool {
	return math.Abs(got-want) < 0.00000001
}
