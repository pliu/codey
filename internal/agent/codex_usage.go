package agent

import (
	"encoding/json"
	"strings"
)

// codexUsage holds token counts from a usage event. Codex reports these as
// cumulative totals for the whole thread — including turns from earlier
// invocations when resuming — not per-event increments.
type codexUsage struct {
	InputTokens       int64 `json:"input_tokens"`
	CachedInputTokens int64 `json:"cached_input_tokens"`
	OutputTokens      int64 `json:"output_tokens"`
}

// codexResumeState is the opaque state carried between runs of one codex
// thread (via Result.ResumeState): the last cumulative usage snapshot, tagged
// with the thread it belongs to so state from another conversation is never
// applied.
type codexResumeState struct {
	ThreadID string     `json:"thread_id"`
	Usage    codexUsage `json:"usage"`
}

// codexPrevUsage decodes the usage baseline for a resumed thread. State that
// is absent, malformed, or recorded for a different thread yields a zero
// baseline, which prices the thread's full reported usage (the pre-baseline
// behavior).
func codexPrevUsage(resumeID, resumeState string) codexUsage {
	if resumeID == "" || resumeState == "" {
		return codexUsage{}
	}
	var st codexResumeState
	if json.Unmarshal([]byte(resumeState), &st) != nil || st.ThreadID != resumeID {
		return codexUsage{}
	}
	return st.Usage
}

type codexTokenPrice struct {
	InputPerM       float64
	CachedInputPerM float64
	OutputPerM      float64
}

// codexDefaultModel prices a stream that never names a model. Runs that pin no
// --model take the model from ~/.codex/config.toml, which on this host is the
// CLI's first-listed preset.
const codexDefaultModel = "gpt-6.2-sol"

// Standard OpenAI API text-token prices per 1M tokens, short-context band.
// Codex's JSONL output reports usage, not dollars, so keep this table aligned
// with API pricing docs. Prompts above 272k input tokens bill at 2x input and
// 1.5x output; usage events report thread-cumulative totals rather than each
// request's prompt size, so that band cannot be detected here and long-context
// turns price low.
//
// These are list rates, never promotional ones: gpt-5.6-sol is on a promotional
// $4/$0.40/$20 at least through 2026-11-21 and is priced at its standard rate
// here anyway, so a run's recorded cost doesn't fall when a promotion lands and
// jump back when it lapses.
var codexTokenPrices = map[string]codexTokenPrice{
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

// codexUsageDelta returns the increment between two cumulative usage
// snapshots. Components are clamped at zero in case a counter ever resets.
func codexUsageDelta(cur, prev codexUsage) codexUsage {
	return codexUsage{
		InputTokens:       max(0, cur.InputTokens-prev.InputTokens),
		CachedInputTokens: max(0, cur.CachedInputTokens-prev.CachedInputTokens),
		OutputTokens:      max(0, cur.OutputTokens-prev.OutputTokens),
	}
}

func codexUsageCostUSD(u codexUsage, model string) float64 {
	price, ok := codexTokenPrices[normalizeCodexModel(model)]
	if !ok {
		return 0
	}
	cached := max(0, min(u.CachedInputTokens, u.InputTokens))
	uncached := max(0, u.InputTokens-cached)
	return ((float64(uncached) * price.InputPerM) +
		(float64(cached) * price.CachedInputPerM) +
		(float64(u.OutputTokens) * price.OutputPerM)) / 1_000_000
}

// normalizeCodexModel maps a reported or configured model id to a price-table
// key: the CLI's display names ("GPT-6.2-Sol", "GPT-6.1 Terra") fold onto their
// slugs, and a trailing date snapshot or -latest is stripped.
func normalizeCodexModel(model string) string {
	model = strings.ToLower(strings.TrimSpace(model))
	if model == "" {
		return model
	}
	if strings.Contains(model, " ") {
		if hyphenated := stripCodexModelSuffixes(strings.ReplaceAll(model, " ", "-")); hasCodexTokenPrice(hyphenated) {
			return hyphenated
		}
		model, _, _ = strings.Cut(model, " ")
	}
	return stripCodexModelSuffixes(model)
}

func hasCodexTokenPrice(model string) bool {
	_, ok := codexTokenPrices[model]
	return ok
}

func stripCodexModelSuffixes(model string) string {
	model = strings.TrimSuffix(model, "-latest")
	for {
		i := strings.LastIndex(model, "-")
		if i == -1 {
			return model
		}
		suffix := model[i+1:]
		if len(suffix) != 8 {
			return model
		}
		for _, r := range suffix {
			if r < '0' || r > '9' {
				return model
			}
		}
		model = model[:i]
	}
}
