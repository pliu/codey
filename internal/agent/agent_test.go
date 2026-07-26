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

func TestRegistry(t *testing.T) {
	r := NewRegistry("claude", ClaudeCode{}, Codex{}, Grok{})
	if got := r.Default(); got != "claude" {
		t.Fatalf("default = %q", got)
	}
	if names := r.Names(); len(names) != 3 || names[0] != "claude" || names[1] != "codex" || names[2] != "grok" {
		t.Fatalf("names = %v (want sorted [claude codex grok])", names)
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
	if _, err := r.Get("nope"); err == nil {
		t.Fatal("Get(nope) should error")
	}
}

// TestRegistryAvailability covers CLI autodiscovery: availability reflects
// which agent CLIs are on PATH, is cached between probes, and updates on
// Refresh (which the server runs once a minute).
func TestRegistryAvailability(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // start with no agent CLIs installed
	r := NewRegistry("claude", ClaudeCode{}, Codex{}, Grok{})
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
	if r.IsAvailable("claude") {
		t.Fatal("availability must only change on Refresh")
	}
	if got := r.Refresh(); !slices.Equal(got, []string{"claude", "grok"}) {
		t.Fatalf("Refresh after install = %v, want [claude grok]", got)
	}
	if !r.IsAvailable("claude") || !r.IsAvailable("grok") || r.IsAvailable("codex") {
		t.Fatalf("IsAvailable after refresh: claude=%v grok=%v codex=%v",
			r.IsAvailable("claude"), r.IsAvailable("grok"), r.IsAvailable("codex"))
	}
	if got := r.Available(); !slices.Equal(got, []string{"claude", "grok"}) {
		t.Fatalf("Available = %v, want [claude grok]", got)
	}
}

// TestAutoRefresh covers the registry's own refresh loop: a CLI installed
// after startup is discovered without an explicit Refresh call.
func TestAutoRefresh(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // start with no agent CLIs installed
	r := NewRegistry("claude", ClaudeCode{}, Codex{}, Grok{})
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
	// official OpenAI model pages. Pro models have no cached-input discount.
	want := map[string]codexTokenPrice{
		"gpt-5.6-sol":   {InputPerM: 5, CachedInputPerM: 0.5, OutputPerM: 30},
		"gpt-5.6-terra": {InputPerM: 2.5, CachedInputPerM: 0.25, OutputPerM: 15},
		"gpt-5.6-luna":  {InputPerM: 1, CachedInputPerM: 0.1, OutputPerM: 6},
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

func TestGrokMissingSessionID(t *testing.T) {
	stubBin(t, "grok", `printf '{"text":"hi","stopReason":"EndTurn"}'`)
	if _, err := (Grok{}).Run(context.Background(), t.TempDir(), "x", "", ""); err == nil {
		t.Fatal("missing sessionId should error")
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

func closeEnough(got, want float64) bool {
	return math.Abs(got-want) < 0.00000001
}
