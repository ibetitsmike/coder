package chatprovider

// This file is fork code: the compaction recovery retry of
// fork-compaction-recovery lowers a pinned Google thinking budget in the
// OpenAI-compatible ExtraBody of a google call. chatloop's
// fork_compaction_recovery.go calls all three exported functions. The logic
// lives here because it reads the same shapes
// googleCompatExtraBodyFromThinkingConfig writes and reuses the budget scale
// googleCompatThinkingBudget maps the effort scale onto.

import (
	"maps"

	fantasyopenaicompat "charm.land/fantasy/providers/openaicompat"

	"github.com/coder/coder/v2/codersdk"
)

// googleCompatThinkingConfigOf reads the extra_body.google.thinking_config of
// opts, the map the compat wire request carries verbatim. It reports nil when
// opts carries no pinned thinking configuration.
func googleCompatThinkingConfigOf(opts *fantasyopenaicompat.ProviderOptions) map[string]any {
	if opts == nil {
		return nil
	}
	extraBody, _ := opts.ExtraBody["extra_body"].(map[string]any)
	google, _ := extraBody["google"].(map[string]any)
	config, _ := google["thinking_config"].(map[string]any)
	return config
}

// googleCompatLowThinkingBudget is the thinking_budget the low reasoning
// effort maps to, the least thinking the effort scale spends. It reads the
// mapping googleCompatThinkingBudget uses instead of repeating the literal,
// so the two stay in step when the scale changes.
func googleCompatLowThinkingBudget() int64 {
	budget, ok := googleCompatThinkingBudget("", codersdk.ChatModelReasoningEffortLow)
	if !ok {
		return 0
	}
	return int64(budget)
}

// ForkGoogleCompatPinnedBudget reports whether opts pins a Google thinking
// budget in its ExtraBody thinking_config. rewriteGoogleCompatThinkingConfig
// deletes reasoning_effort whenever a budget is pinned, so on the google
// route the pinned budget is the only reasoning knob on the wire and the
// effort cannot lower the reasoning.
func ForkGoogleCompatPinnedBudget(opts *fantasyopenaicompat.ProviderOptions) bool {
	config := googleCompatThinkingConfigOf(opts)
	_, ok := config["thinking_budget"]
	return ok
}

// ForkLowerGoogleCompatBudgetLowerable reports whether the pinned Google
// thinking budget of opts can retry with less reasoning. A budget above the
// low budget can; the low budget is what the low effort maps to. The dynamic
// budget sentinel -1 can too: it tells Google to budget thinking itself, so
// the retry pins the low budget instead. The low budget is what the low
// effort maps to and budget 0 already ran without thinking, so neither can
// spend less. A budget pinned with no reasoning effort is lowerable, because
// the budget is the only reasoning knob on the wire.
func ForkLowerGoogleCompatBudgetLowerable(opts *fantasyopenaicompat.ProviderOptions) bool {
	config := googleCompatThinkingConfigOf(opts)
	budget, ok := config["thinking_budget"].(int64)
	return ok && (budget == -1 || budget > googleCompatLowThinkingBudget())
}

// ForkLowerGoogleCompatThinkingBudget clones opts with its pinned Google
// thinking_budget lowered to the low budget, reporting whether it lowered
// anything. opts is the OpenAI-compatible provider options block a google
// summary call carries; a nil opts or no lowerable budget reports false
// without touching anything.
//
// The pinned budget travels as extra_body.google.thinking_config and
// rewriteGoogleCompatThinkingConfig keeps it over the request's
// reasoning_effort, so a high pinned budget burns the output cap on thinking
// no matter what effort the retry carries. Lowering the effort alone would
// therefore resend the original budget, so the retry lowers the budget
// itself.
//
// Other ExtraBody fields, including a pinned thinking_level and
// include_thoughts, stay as configured, so the retry keeps the request shape
// the first call used apart from the budget.
func ForkLowerGoogleCompatThinkingBudget(
	opts *fantasyopenaicompat.ProviderOptions,
) (lowered *fantasyopenaicompat.ProviderOptions, ok bool) {
	if !ForkLowerGoogleCompatBudgetLowerable(opts) {
		return nil, false
	}
	config := googleCompatThinkingConfigOf(opts)
	clone := *opts
	clone.ExtraBody = maps.Clone(opts.ExtraBody)
	extraBody, _ := clone.ExtraBody["extra_body"].(map[string]any)
	body := maps.Clone(extraBody)
	clone.ExtraBody["extra_body"] = body
	google, _ := body["google"].(map[string]any)
	googleClone := maps.Clone(google)
	body["google"] = googleClone
	configClone := maps.Clone(config)
	googleClone["thinking_config"] = configClone
	configClone["thinking_budget"] = googleCompatLowThinkingBudget()
	return &clone, true
}
