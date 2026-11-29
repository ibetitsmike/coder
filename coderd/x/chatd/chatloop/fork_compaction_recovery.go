package chatloop

// This file is fork code: the fork-compaction-recovery retry of a compaction
// summary stream that spent its whole output cap on reasoning and returned no
// summary text. compaction.go's truncation branch calls forkRecoveredSummary,
// the one hook line in that upstream file.

import (
	"context"
	"errors"
	"strings"

	"charm.land/fantasy"
	fantasyanthropic "charm.land/fantasy/providers/anthropic"
	fantasyazure "charm.land/fantasy/providers/azure"
	fantasybedrock "charm.land/fantasy/providers/bedrock"
	fantasygoogle "charm.land/fantasy/providers/google"
	fantasyopenai "charm.land/fantasy/providers/openai"
	fantasyopenaicompat "charm.land/fantasy/providers/openaicompat"
	fantasyopenrouter "charm.land/fantasy/providers/openrouter"
	fantasyvercel "charm.land/fantasy/providers/vercel"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprovider"
	"github.com/coder/coder/v2/codersdk"
)

// errCompactionSummaryTruncated is the error a summary stream that produced no
// text after spending its whole output cap raises. It keeps the exact message
// upstream reports, and chaterror classifies it as a non-retryable generic
// error, so an unrecoverable truncation still fails the compaction terminally.
var errCompactionSummaryTruncated = xerrors.New("compaction summary was truncated at the output token cap")

// forkRecoveredSummary runs the fork-compaction-recovery hook of the summary
// request loop in compaction.go. It passes every result that is not the output
// cap truncation through unchanged; the experiment-off path returns the fork's
// own copy of the truncation error, whose text matches upstream.
// With the experiment off the truncation error comes back as is. With it on,
// the summary call retries once with reasoning lowered and the same output
// cap: reasoning consumed the cap, so the summary text has room without it.
// For an OpenAI-shaped call the effort lowers to low, the one effort every
// provider shape chatd configures accepts, and for a google call a pinned
// compat thinking budget lowers to the low budget instead, because the
// budget wins over the effort on the wire. A retry is skipped when the call
// already ran at the least reasoning available, because no smaller setting
// exists to try. A retry that fails, or that also returns no text,
// re-raises the truncation error so the compaction fails terminally exactly
// as it would upstream. A retry whose error carries a
// cancellation propagates that error only when the task context is itself
// canceled, so the generation loop and the compaction debug run see an
// interrupted request, not a truncated one; a provider that resets the
// stream as a bare context.Canceled keeps the truncation outcome, because
// wrapProviderStreamError keeps such a reset retryable and the compaction
// can still fail terminally. The options pointer is the one the
// streamSummaryText closure reads, so setting the stage effort before the
// retry labels the retry's model call span with the effort it actually
// sent, and restoring it after the retry keeps the configured effort for
// later calls in the loop. When the retry lowers only a google thinking
// budget, the effort on the wire stays as configured, so the stage effort
// keeps its configured value and the span labels the effort the retry
// actually sent.
func forkRecoveredSummary(
	ctx context.Context,
	call fantasy.Call,
	options *GenerateCompactionOptions,
	streamSummaryText func(fantasy.Call) (string, error),
	summary string,
	err error,
) (string, error) {
	if err == nil {
		return summary, nil
	}
	if err.Error() != errCompactionSummaryTruncated.Error() {
		return summary, err
	}
	if !options.ForkSummaryRecovery {
		return "", errCompactionSummaryTruncated
	}
	retryCall, loweredEffort, ok := forkSummaryRecoveryCall(call, options.ResolvedProvider)
	if !ok {
		return "", errCompactionSummaryTruncated
	}
	options.Logger.Warn(ctx, "compaction summary spent the output cap on reasoning, retrying with reasoning lowered",
		slog.F("provider", options.ResolvedProvider),
		slog.F("model", options.ResolvedModel),
	)
	stageEffort := options.StageModel.Effort
	if loweredEffort {
		options.StageModel.Effort = codersdk.ChatModelReasoningEffortLow
	}
	text, retryErr := streamSummaryText(retryCall)
	options.StageModel.Effort = stageEffort
	if retryErr != nil {
		if errors.Is(retryErr, context.Canceled) && ctx.Err() != nil {
			return "", retryErr
		}
		options.Logger.Warn(ctx, "compaction summary recovery retry failed", slog.Error(retryErr))
	}
	if retryErr != nil || strings.TrimSpace(text) == "" {
		return "", errCompactionSummaryTruncated
	}
	return text, nil
}

// forkSummaryRecoveryCall copies call with the reasoning knobs of the summary
// request's active wire client lowered: the effort to low, and for a google
// call a pinned compat thinking budget to the low budget
// (chatprovider.ForkLowerGoogleCompatThinkingBudget) instead of the effort,
// because the budget wins over the effort on the wire. It reports whether the
// retry lowers the effort, so the stage model labels the span with the effort
// the retry actually sends, and false when the call carries no provider
// options of that wire client that can lower reasoning, in which case a retry
// cannot help; options of other providers stay untouched, because the request
// does not read them.
// wireProvider maps a resolved provider onto the fantasy client chatd builds
// for it: azure, openrouter and vercel ride the OpenAI-compatible client,
// bedrock rides the anthropic or openai client, and google rides the
// OpenAI-compatible client, so their options sit under that client's key even
// though the resolved provider differs. A bedrock Claude model is served in
// the Anthropic Messages format, but the resolved model ID is not enough to
// pick that shape with certainty, so bedrock falls back to lowering any
// lowerable block the call carries, like a resolved provider the fork does
// not map. The output cap stays as configured: the cap is the provider
// ceiling chatd knows, and providers reject a larger one.
func forkSummaryRecoveryCall(call fantasy.Call, provider string) (retry fantasy.Call, loweredEffort bool, ok bool) {
	if len(call.ProviderOptions) == 0 {
		return call, false, false
	}
	google := chatprovider.NormalizeProvider(provider) == fantasygoogle.Name
	switch chatprovider.NormalizeProvider(provider) {
	case fantasygoogle.Name, fantasyazure.Name, fantasyopenrouter.Name, fantasyvercel.Name:
		// These routes ride the OpenAI-compatible client.
		provider = fantasyopenaicompat.Name
	case fantasybedrock.Name:
		// Bedrock serves Claude models through the Anthropic client and
		// every other model through the OpenAI client, but the resolved
		// model ID does not say which client this call used.
		provider = ""
	case fantasyopenai.Name, fantasyopenaicompat.Name, fantasyanthropic.Name:
	default:
		provider = ""
	}
	options := make(fantasy.ProviderOptions, len(call.ProviderOptions))
	for name, data := range call.ProviderOptions {
		options[name] = data
	}
	changed := false
	loweredEffort = false
	if provider == "" || provider == fantasyanthropic.Name {
		if opts, ok := options[fantasyanthropic.Name].(*fantasyanthropic.ProviderOptions); ok && opts != nil && forkAnthropicEffortLowerable(*opts) {
			clone := *opts
			low := fantasyanthropic.EffortLow
			clone.Effort = &low
			options[fantasyanthropic.Name] = &clone
			changed = true
			loweredEffort = true
		}
	}
	if provider == "" || provider == fantasyopenai.Name {
		if opts, ok := options[fantasyopenai.Name].(*fantasyopenai.ProviderOptions); ok && opts != nil && forkOpenAIEffortLowerable(opts.ReasoningEffort) {
			clone := *opts
			low := fantasyopenai.ReasoningEffortLow
			clone.ReasoningEffort = &low
			options[fantasyopenai.Name] = &clone
			changed = true
			loweredEffort = true
		}
		if opts, ok := options[fantasyopenai.Name].(*fantasyopenai.ResponsesProviderOptions); ok && opts != nil && forkOpenAIEffortLowerable(opts.ReasoningEffort) {
			clone := *opts
			low := fantasyopenai.ReasoningEffortLow
			clone.ReasoningEffort = &low
			options[fantasyopenai.Name] = &clone
			changed = true
			loweredEffort = true
		}
	}
	if provider == "" || provider == fantasyopenaicompat.Name {
		// A google call's pinned thinking_budget lives in the compat block's
		// ExtraBody and wins over the reasoning effort on the wire
		// (rewriteGoogleCompatThinkingConfig deletes reasoning_effort when a
		// budget is pinned), so with a pinned budget the effort cannot lower
		// the reasoning and the budget alone decides whether a retry helps;
		// lowering the effort alone would resend a wire-identical request.
		// Without a pinned budget the effort lowers as on other compat routes.
		if opts, ok := options[fantasyopenaicompat.Name].(*fantasyopenaicompat.ProviderOptions); ok && opts != nil {
			lowerBudget := google && chatprovider.ForkLowerGoogleCompatBudgetLowerable(opts)
			lowerEffort := forkOpenAIEffortLowerable(opts.ReasoningEffort) &&
				(!google || !chatprovider.ForkGoogleCompatPinnedBudget(opts))
			if lowerEffort || lowerBudget {
				clone := *opts
				if lowerEffort {
					low := fantasyopenai.ReasoningEffortLow
					clone.ReasoningEffort = &low
					loweredEffort = true
				}
				if lowerBudget {
					if lowered, ok := chatprovider.ForkLowerGoogleCompatThinkingBudget(opts); ok {
						clone.ExtraBody = lowered.ExtraBody
					}
				}
				options[fantasyopenaicompat.Name] = &clone
				changed = true
			}
		}
	}
	if !changed {
		return call, false, false
	}
	retry = call
	retry.ProviderOptions = options
	return retry, loweredEffort, true
}

// forkOpenAIEffortLowerable reports whether an OpenAI or OpenAI-compatible
// reasoning effort is set and above low. Effort nil means the call carries no
// reasoning effort, so the retry cannot lower it. An effort already at none,
// minimal or low burned the cap once with the least reasoning available, so a
// retry at low cannot spend less.
func forkOpenAIEffortLowerable(effort *fantasyopenai.ReasoningEffort) bool {
	if effort == nil {
		return false
	}
	switch *effort {
	case fantasyopenai.ReasoningEffortNone,
		fantasyopenai.ReasoningEffortMinimal,
		fantasyopenai.ReasoningEffortLow:
		return false
	default:
		return true
	}
}

// forkAnthropicEffortLowerable reports whether the Anthropic summary options
// can retry with less reasoning. An effort already at none, minimal or low
// cannot. Thinking configured without an effort (a thinking budget) can: the
// retry's effort replaces the thinking configuration on the wire.
func forkAnthropicEffortLowerable(opts fantasyanthropic.ProviderOptions) bool {
	if opts.Effort == nil {
		return opts.Thinking != nil
	}
	switch *opts.Effort {
	case fantasyanthropic.EffortNone,
		fantasyanthropic.EffortMinimal,
		fantasyanthropic.EffortLow:
		return false
	default:
		return true
	}
}
