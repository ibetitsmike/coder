package chatloop

// This file is fork code: tests of the fork-compaction-recovery hook.

import (
	"context"
	"strings"
	"testing"

	"charm.land/fantasy"
	fantasyanthropic "charm.land/fantasy/providers/anthropic"
	fantasyopenai "charm.land/fantasy/providers/openai"
	fantasyopenaicompat "charm.land/fantasy/providers/openaicompat"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/coder/coder/v2/coderd/util/ptr"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/testutil"
)

// truncatedReasoningStream is the failure the issue reports: a reasoning
// model spends the whole output cap on reasoning, produces no text, and
// finishes at the length cap.
func truncatedReasoningStream() fantasy.StreamResponse {
	return compactionStream(
		fantasy.StreamPart{Type: fantasy.StreamPartTypeReasoningStart, ID: "reasoning"},
		fantasy.StreamPart{Type: fantasy.StreamPartTypeReasoningDelta, ID: "reasoning", Delta: "thinking"},
		fantasy.StreamPart{Type: fantasy.StreamPartTypeReasoningEnd, ID: "reasoning"},
		fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonLength},
	)
}

// recoveryOptions returns the options of a summary call for a reasoning
// model, the shape production gives compactionSummaryCall when a reasoning
// effort is configured. The FakeModel ignores them, but the hook needs a
// lowerable effort to build a retry.
func recoveryOptions() GenerateCompactionOptions {
	effort := fantasyopenai.ReasoningEffortHigh
	return GenerateCompactionOptions{
		SummaryPrompt:       "summarize",
		ResolvedProvider:    "fake",
		ForkSummaryRecovery: true,
		SummaryCall: fantasy.Call{
			ProviderOptions: fantasy.ProviderOptions{
				fantasyopenai.Name: &fantasyopenai.ProviderOptions{ReasoningEffort: &effort},
			},
		},
	}
}

// TestForkCompactionSummaryRecovery covers the hook compaction.go calls in its
// summary request loop. With the experiment on, a summary stream that spent
// the output cap on reasoning and returned no text retries once with the
// provider options lowered to low effort and returns the retry's text. With
// the experiment off the truncation fails the compaction terminally, exactly
// as upstream.
func TestForkCompactionSummaryRecovery(t *testing.T) {
	t.Parallel()

	t.Run("recovers on retry", func(t *testing.T) {
		t.Parallel()

		var calls []fantasy.Call
		model := &chattest.FakeModel{
			ProviderName: "fake",
			ModelName:    "fake-model",
			StreamFn: func(_ context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
				calls = append(calls, call)
				if len(calls) == 1 {
					return truncatedReasoningStream(), nil
				}
				return summaryTextStream(), nil
			},
		}
		logSink := testutil.NewFakeSink(t)
		logger := logSink.Logger()
		opts := recoveryOptions()
		opts.Logger = logger

		summary, _, err := generateCompactionSummary(context.Background(), model, nil, opts)
		require.NoError(t, err)
		require.Equal(t, "summary", summary)
		require.Len(t, calls, 2)
		// The retry lowers the effort and keeps everything else.
		low := fantasyopenai.ReasoningEffortLow
		retryOpts, ok := calls[1].ProviderOptions[fantasyopenai.Name].(*fantasyopenai.ProviderOptions)
		require.True(t, ok)
		require.NotNil(t, retryOpts.ReasoningEffort)
		require.Equal(t, low, *retryOpts.ReasoningEffort)
		require.Equal(t, calls[0].MaxOutputTokens, calls[1].MaxOutputTokens,
			"the output cap stays as configured")
		// The first call still carries the configured effort.
		firstOpts, ok := calls[0].ProviderOptions[fantasyopenai.Name].(*fantasyopenai.ProviderOptions)
		require.True(t, ok)
		high := fantasyopenai.ReasoningEffortHigh
		require.NotNil(t, firstOpts.ReasoningEffort)
		require.Equal(t, high, *firstOpts.ReasoningEffort)
	})

	t.Run("experiment off fails terminally", func(t *testing.T) {
		t.Parallel()

		calls := 0
		model := &chattest.FakeModel{
			ProviderName: "fake",
			ModelName:    "fake-model",
			StreamFn: func(context.Context, fantasy.Call) (fantasy.StreamResponse, error) {
				calls++
				return truncatedReasoningStream(), nil
			},
		}
		opts := recoveryOptions()
		opts.Logger = testutil.NewFakeSink(t).Logger()
		opts.ForkSummaryRecovery = false

		summary, _, err := generateCompactionSummary(context.Background(), model, nil, opts)
		require.Empty(t, summary)
		require.EqualError(t, err, "compaction summary was truncated at the output token cap")
		require.Equal(t, 1, calls, "without the experiment there is no retry")
	})

	t.Run("retry still truncated fails terminally", func(t *testing.T) {
		t.Parallel()

		calls := 0
		model := &chattest.FakeModel{
			ProviderName: "fake",
			ModelName:    "fake-model",
			StreamFn: func(context.Context, fantasy.Call) (fantasy.StreamResponse, error) {
				calls++
				return truncatedReasoningStream(), nil
			},
		}
		logSink := testutil.NewFakeSink(t)
		opts := recoveryOptions()
		opts.Logger = logSink.Logger()

		summary, _, err := generateCompactionSummary(context.Background(), model, nil, opts)
		require.Empty(t, summary)
		require.EqualError(t, err, "compaction summary was truncated at the output token cap")
		require.Equal(t, 2, calls, "recovery retries exactly once")
	})

	t.Run("does not retry other errors", func(t *testing.T) {
		t.Parallel()

		streamErr := &fantasy.Error{Message: "provider is down"}
		calls := 0
		model := &chattest.FakeModel{
			ProviderName: "fake",
			ModelName:    "fake-model",
			StreamFn: func(context.Context, fantasy.Call) (fantasy.StreamResponse, error) {
				calls++
				return nil, streamErr
			},
		}

		summary, _, err := generateCompactionSummary(context.Background(), model, nil, GenerateCompactionOptions{
			SummaryPrompt:       "summarize",
			ForkSummaryRecovery: true,
		})
		require.Empty(t, summary)
		require.ErrorIs(t, err, streamErr)
		require.Equal(t, 1, calls, "only the truncation error retries")
	})

	t.Run("does not retry at low effort", func(t *testing.T) {
		t.Parallel()

		effort := fantasyopenai.ReasoningEffortLow
		calls := 0
		model := &chattest.FakeModel{
			ProviderName: "fake",
			ModelName:    "fake-model",
			StreamFn: func(context.Context, fantasy.Call) (fantasy.StreamResponse, error) {
				calls++
				return truncatedReasoningStream(), nil
			},
		}

		_, _, err := generateCompactionSummary(context.Background(), model, nil, GenerateCompactionOptions{
			SummaryPrompt:       "summarize",
			ForkSummaryRecovery: true,
			SummaryCall: fantasy.Call{
				ProviderOptions: fantasy.ProviderOptions{
					fantasyopenai.Name: &fantasyopenai.ProviderOptions{ReasoningEffort: &effort},
				},
			},
		})
		require.EqualError(t, err, "compaction summary was truncated at the output token cap")
		require.Equal(t, 1, calls, "a call already at low effort cannot spend less reasoning")
	})

	t.Run("empty retry text fails terminally", func(t *testing.T) {
		t.Parallel()

		calls := 0
		model := &chattest.FakeModel{
			ProviderName: "fake",
			ModelName:    "fake-model",
			StreamFn: func(context.Context, fantasy.Call) (fantasy.StreamResponse, error) {
				calls++
				if calls == 1 {
					return truncatedReasoningStream(), nil
				}
				// A retry that also produces no text re-raises the
				// truncation error rather than committing whitespace.
				return compactionStream(
					fantasy.StreamPart{Type: fantasy.StreamPartTypeTextStart, ID: "text"},
					fantasy.StreamPart{Type: fantasy.StreamPartTypeTextDelta, ID: "text", Delta: "   "},
					fantasy.StreamPart{Type: fantasy.StreamPartTypeTextEnd, ID: "text"},
					fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonStop},
				), nil
			},
		}
		logSink := testutil.NewFakeSink(t)
		opts := recoveryOptions()
		opts.Logger = logSink.Logger()

		summary, _, err := generateCompactionSummary(context.Background(), model, nil, opts)
		require.Empty(t, summary)
		require.EqualError(t, err, "compaction summary was truncated at the output token cap")
		require.Equal(t, 2, calls)
	})

	t.Run("canceled retry propagates cancellation", func(t *testing.T) {
		t.Parallel()

		calls := 0
		model := &chattest.FakeModel{
			ProviderName: "fake",
			ModelName:    "fake-model",
			StreamFn: func(_ context.Context, _ fantasy.Call) (fantasy.StreamResponse, error) {
				calls++
				if calls == 1 {
					return truncatedReasoningStream(), nil
				}
				// The task context cancels while the retry streams, which
				// the stream surfaces as a canceled stream without a finish
				// part, the shape production gives.
				return compactionStream(
					fantasy.StreamPart{Type: fantasy.StreamPartTypeReasoningStart, ID: "reasoning"},
				), nil
			},
		}
		logSink := testutil.NewFakeSink(t)
		opts := recoveryOptions()
		opts.Logger = logSink.Logger()

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		summary, _, err := generateCompactionSummary(ctx, model, nil, opts)
		require.Empty(t, summary)
		require.ErrorIs(t, err, context.Canceled,
			"cancellation must reach the generation loop, not look like a truncation")
		require.NotErrorIs(t, err, errCompactionSummaryTruncated)
		require.Equal(t, 2, calls)
	})

	t.Run("provider reset on retry keeps truncation", func(t *testing.T) {
		t.Parallel()

		calls := 0
		model := &chattest.FakeModel{
			ProviderName: "fake",
			ModelName:    "fake-model",
			StreamFn: func(_ context.Context, _ fantasy.Call) (fantasy.StreamResponse, error) {
				calls++
				if calls == 1 {
					return truncatedReasoningStream(), nil
				}
				// A provider reset surfaces as a bare context.Canceled even
				// with the task context alive, so the retry must keep the
				// truncation outcome instead of reporting a cancellation.
				return nil, context.Canceled
			},
		}
		logSink := testutil.NewFakeSink(t)
		opts := recoveryOptions()
		opts.Logger = logSink.Logger()

		summary, _, err := generateCompactionSummary(context.Background(), model, nil, opts)
		require.Empty(t, summary)
		require.EqualError(t, err, "compaction summary was truncated at the output token cap")
		require.Equal(t, 2, calls)
	})

	t.Run("retry span records the low effort", func(t *testing.T) {
		t.Parallel()

		calls := 0
		model := &chattest.FakeModel{
			ProviderName: "fake",
			ModelName:    "fake-model",
			StreamFn: func(context.Context, fantasy.Call) (fantasy.StreamResponse, error) {
				calls++
				if calls == 1 {
					return truncatedReasoningStream(), nil
				}
				return summaryTextStream(), nil
			},
		}
		recorder := tracetest.NewSpanRecorder()
		provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
		t.Cleanup(func() {
			require.NoError(t, provider.Shutdown(context.Background()))
		})
		logSink := testutil.NewFakeSink(t)
		opts := recoveryOptions()
		opts.Logger = logSink.Logger()
		opts.Stages = NewStageTracer(provider, nil)
		opts.StageModel = StageModel{Provider: "fake", Model: "fake-model", Effort: "high"}

		summary, _, err := generateCompactionSummary(context.Background(), model, nil, opts)
		require.NoError(t, err)
		require.Equal(t, "summary", summary)
		var efforts []string
		for _, span := range recorder.Ended() {
			if chattest.SpanStage(span) != string(StageModelCall) {
				continue
			}
			for _, attr := range span.Attributes() {
				if attr.Key == attribute.Key(AttrReasoningEffort) {
					efforts = append(efforts, attr.Value.AsString())
				}
			}
		}
		require.Equal(t, []string{"high", "low"}, efforts,
			"each model call span records the effort its attempt sent")
	})

	t.Run("google budget-only retry span keeps the configured effort", func(t *testing.T) {
		t.Parallel()

		// A pinned budget keeps the effort off the wire, so the stage effort
		// must keep its configured value while the retry lowers the budget.
		calls := 0
		model := &chattest.FakeModel{
			ProviderName: "fake",
			ModelName:    "fake-model",
			StreamFn: func(_ context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
				calls++
				if calls == 1 {
					return truncatedReasoningStream(), nil
				}
				return summaryTextStream(), nil
			},
		}
		recorder := tracetest.NewSpanRecorder()
		provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
		t.Cleanup(func() {
			require.NoError(t, provider.Shutdown(context.Background()))
		})
		logSink := testutil.NewFakeSink(t)
		opts := recoveryOptions()
		opts.Logger = logSink.Logger()
		opts.ResolvedProvider = "google"
		opts.SummaryCall = fantasy.Call{
			ProviderOptions: fantasy.ProviderOptions{
				fantasyopenaicompat.Name: &fantasyopenaicompat.ProviderOptions{
					ExtraBody: googleCompatExtraBody(24576),
				},
			},
		}
		opts.Stages = NewStageTracer(provider, nil)
		opts.StageModel = StageModel{Provider: "google", Model: "gemini-2.5-pro", Effort: "high"}

		summary, _, err := generateCompactionSummary(context.Background(), model, nil, opts)
		require.NoError(t, err)
		require.Equal(t, "summary", summary)
		var efforts []string
		for _, span := range recorder.Ended() {
			if chattest.SpanStage(span) != string(StageModelCall) {
				continue
			}
			for _, attr := range span.Attributes() {
				if attr.Key == attribute.Key(AttrReasoningEffort) {
					efforts = append(efforts, attr.Value.AsString())
				}
			}
		}
		require.Equal(t, []string{"high", "high"}, efforts,
			"the budget-only retry keeps the configured effort on the span")
	})
}

// TestForkCompactionRecoveryKeepsUpstreamErrors pins that the hook passes
// every non-truncation result through, including a successful summary and a
// context-too-large rejection that the thinner path owns.
func TestForkCompactionRecoveryKeepsUpstreamErrors(t *testing.T) {
	t.Parallel()

	t.Run("passes successful summary", func(t *testing.T) {
		t.Parallel()

		calls := 0
		model := &chattest.FakeModel{
			ProviderName: "fake",
			ModelName:    "fake-model",
			StreamFn: func(context.Context, fantasy.Call) (fantasy.StreamResponse, error) {
				calls++
				return summaryTextStream(), nil
			},
		}
		summary, _, err := generateCompactionSummary(context.Background(), model, nil, GenerateCompactionOptions{
			SummaryPrompt:       "summarize",
			ForkSummaryRecovery: true,
		})
		require.NoError(t, err)
		require.Equal(t, "summary", summary)
		require.Equal(t, 1, calls)
	})

	t.Run("lets context-too-large rejection reach the thinner", func(t *testing.T) {
		t.Parallel()

		calls := 0
		model := &chattest.FakeModel{
			ProviderName: "fake",
			ModelName:    "fake-model",
			StreamFn: func(_ context.Context, _ fantasy.Call) (fantasy.StreamResponse, error) {
				calls++
				if calls == 1 {
					return nil, contextWindowError()
				}
				return summaryTextStream(), nil
			},
		}
		logSink := testutil.NewFakeSink(t)

		summary, _, err := generateCompactionSummary(context.Background(), model,
			toolResultHistory(strings.Repeat("a", 100_000)),
			GenerateCompactionOptions{
				SummaryPrompt:       "summarize",
				ForkSummaryRecovery: true,
				ToolDefinitions:     []fantasy.Tool{fantasy.FunctionTool{Name: "read_file"}},
				Logger:              logSink.Logger(),
			},
		)
		require.NoError(t, err)
		require.Equal(t, "summary", summary)
		require.Equal(t, 2, calls, "the thinner retries the smaller request")
	})
}

// googleCompatExtraBody builds the compat options ExtraBody of a google call
// with a pinned thinking budget, the shape chatprovider gives requests for a
// Gemini model whose organization pinned ThinkingConfig.ThinkingBudget
// (googleCompatExtraBodyFromThinkingConfig).
func googleCompatExtraBody(budget int64) map[string]any {
	return map[string]any{
		"extra_body": map[string]any{
			"google": map[string]any{
				"thinking_config": map[string]any{
					"include_thoughts": true,
					"thinking_budget":  budget,
				},
			},
		},
	}
}

// googleCompatThinkingConfigOf reads the pinned Google thinking_config out of
// compat options, the map the wire request carries verbatim.
func googleCompatThinkingConfigOf(opts *fantasyopenaicompat.ProviderOptions) map[string]any {
	extraBody, _ := opts.ExtraBody["extra_body"].(map[string]any)
	google, _ := extraBody["google"].(map[string]any)
	config, _ := google["thinking_config"].(map[string]any)
	return config
}

// TestForkSummaryRecoveryCall covers the retry call construction for each
// provider shape chatd configures: the effort lowers to low, the rest of the
// call stays, a call without a lowerable effort reports false, and only the
// block of the resolved provider moves.
func TestForkSummaryRecoveryCall(t *testing.T) {
	t.Parallel()

	low := fantasyopenai.ReasoningEffortLow
	none := fantasyopenai.ReasoningEffortNone
	high := fantasyopenai.ReasoningEffortHigh
	anthropicLow := fantasyanthropic.EffortLow
	anthropicNone := fantasyanthropic.EffortNone
	anthropicHigh := fantasyanthropic.EffortHigh

	t.Run("openai chat completions lowers high to low", func(t *testing.T) {
		t.Parallel()

		base := fantasy.Call{
			MaxOutputTokens: ptr.Ref(int64(32000)),
			ProviderOptions: fantasy.ProviderOptions{
				fantasyopenai.Name: &fantasyopenai.ProviderOptions{ReasoningEffort: &high},
			},
		}
		retry, _, ok := forkSummaryRecoveryCall(base, fantasyopenai.Name)
		require.True(t, ok)
		require.Equal(t, base.MaxOutputTokens, retry.MaxOutputTokens)
		opts, ok := retry.ProviderOptions[fantasyopenai.Name].(*fantasyopenai.ProviderOptions)
		require.True(t, ok)
		require.NotNil(t, opts.ReasoningEffort)
		require.Equal(t, low, *opts.ReasoningEffort)
		// The original call must stay untouched.
		original, ok := base.ProviderOptions[fantasyopenai.Name].(*fantasyopenai.ProviderOptions)
		require.True(t, ok)
		require.Equal(t, high, *original.ReasoningEffort)
	})

	t.Run("openai responses lowers high to low", func(t *testing.T) {
		t.Parallel()

		base := fantasy.Call{
			ProviderOptions: fantasy.ProviderOptions{
				fantasyopenai.Name: &fantasyopenai.ResponsesProviderOptions{ReasoningEffort: &high},
			},
		}
		retry, _, ok := forkSummaryRecoveryCall(base, fantasyopenai.Name)
		require.True(t, ok)
		opts, ok := retry.ProviderOptions[fantasyopenai.Name].(*fantasyopenai.ResponsesProviderOptions)
		require.True(t, ok)
		require.NotNil(t, opts.ReasoningEffort)
		require.Equal(t, low, *opts.ReasoningEffort)
	})

	t.Run("openaicompat lowers high to low", func(t *testing.T) {
		t.Parallel()

		base := fantasy.Call{
			ProviderOptions: fantasy.ProviderOptions{
				fantasyopenaicompat.Name: &fantasyopenaicompat.ProviderOptions{ReasoningEffort: &high},
			},
		}
		retry, _, ok := forkSummaryRecoveryCall(base, fantasyopenaicompat.Name)
		require.True(t, ok)
		opts, ok := retry.ProviderOptions[fantasyopenaicompat.Name].(*fantasyopenaicompat.ProviderOptions)
		require.True(t, ok)
		require.NotNil(t, opts.ReasoningEffort)
		require.Equal(t, low, *opts.ReasoningEffort)
	})

	t.Run("anthropic lowers high to low", func(t *testing.T) {
		t.Parallel()

		base := fantasy.Call{
			ProviderOptions: fantasy.ProviderOptions{
				fantasyanthropic.Name: &fantasyanthropic.ProviderOptions{Effort: &anthropicHigh},
			},
		}
		retry, _, ok := forkSummaryRecoveryCall(base, fantasyanthropic.Name)
		require.True(t, ok)
		opts, ok := retry.ProviderOptions[fantasyanthropic.Name].(*fantasyanthropic.ProviderOptions)
		require.True(t, ok)
		require.NotNil(t, opts.Effort)
		require.Equal(t, anthropicLow, *opts.Effort)
		// The original call must stay untouched.
		original, ok := base.ProviderOptions[fantasyanthropic.Name].(*fantasyanthropic.ProviderOptions)
		require.True(t, ok)
		require.Equal(t, anthropicHigh, *original.Effort)
	})

	t.Run("anthropic thinking without effort lowers", func(t *testing.T) {
		t.Parallel()

		base := fantasy.Call{
			ProviderOptions: fantasy.ProviderOptions{
				fantasyanthropic.Name: &fantasyanthropic.ProviderOptions{
					Thinking: &fantasyanthropic.ThinkingProviderOption{BudgetTokens: 8192},
				},
			},
		}
		retry, _, ok := forkSummaryRecoveryCall(base, fantasyanthropic.Name)
		require.True(t, ok)
		// The effort replaces the thinking configuration on the wire, so the
		// retry carries the low effort next to the untouched thinking field.
		opts, ok := retry.ProviderOptions[fantasyanthropic.Name].(*fantasyanthropic.ProviderOptions)
		require.True(t, ok)
		require.NotNil(t, opts.Effort)
		require.Equal(t, anthropicLow, *opts.Effort)
	})

	t.Run("no lowerable effort reports false", func(t *testing.T) {
		t.Parallel()

		for name, options := range map[string]fantasy.ProviderOptions{
			"openai at none": {
				fantasyopenai.Name: &fantasyopenai.ProviderOptions{ReasoningEffort: &none},
			},
			"anthropic at none": {
				fantasyanthropic.Name: &fantasyanthropic.ProviderOptions{Effort: &anthropicNone},
			},
			"no provider options": {},
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()

				_, _, ok := forkSummaryRecoveryCall(fantasy.Call{ProviderOptions: options}, "")
				require.False(t, ok)
			})
		}
	})

	t.Run("lowers only the resolved provider's block", func(t *testing.T) {
		t.Parallel()

		base := fantasy.Call{
			ProviderOptions: fantasy.ProviderOptions{
				fantasyopenai.Name:    &fantasyopenai.ProviderOptions{ReasoningEffort: &high},
				fantasyanthropic.Name: &fantasyanthropic.ProviderOptions{Effort: &anthropicHigh},
			},
		}
		// The resolved provider is openai, so the ignored anthropic block
		// stays as configured.
		retry, _, ok := forkSummaryRecoveryCall(base, fantasyopenai.Name)
		require.True(t, ok)
		anthropicOpts, ok := retry.ProviderOptions[fantasyanthropic.Name].(*fantasyanthropic.ProviderOptions)
		require.True(t, ok)
		require.NotNil(t, anthropicOpts.Effort)
		require.Equal(t, anthropicHigh, *anthropicOpts.Effort)
		openAIOpts, ok := retry.ProviderOptions[fantasyopenai.Name].(*fantasyopenai.ProviderOptions)
		require.True(t, ok)
		require.Equal(t, low, *openAIOpts.ReasoningEffort)
	})

	t.Run("google resolves to the compat block", func(t *testing.T) {
		t.Parallel()

		base := fantasy.Call{
			ProviderOptions: fantasy.ProviderOptions{
				// A google-keyed block is never sent; google models travel
				// through the OpenAI-compatible client.
				fantasyopenaicompat.Name: &fantasyopenaicompat.ProviderOptions{ReasoningEffort: &high},
			},
		}
		retry, _, ok := forkSummaryRecoveryCall(base, "google")
		require.True(t, ok)
		opts, ok := retry.ProviderOptions[fantasyopenaicompat.Name].(*fantasyopenaicompat.ProviderOptions)
		require.True(t, ok)
		require.NotNil(t, opts.ReasoningEffort)
		require.Equal(t, low, *opts.ReasoningEffort)
	})

	t.Run("google pinned budget lowers to the low budget", func(t *testing.T) {
		t.Parallel()

		// A pinned thinking_budget travels in the compat block's ExtraBody and
		// wins over the reasoning effort on the wire, so a retry must lower
		// it even without an effort to lower.
		base := fantasy.Call{
			ProviderOptions: fantasy.ProviderOptions{
				fantasyopenaicompat.Name: &fantasyopenaicompat.ProviderOptions{
					ExtraBody: googleCompatExtraBody(24576),
				},
			},
		}
		retry, _, ok := forkSummaryRecoveryCall(base, "google")
		require.True(t, ok)
		opts, ok := retry.ProviderOptions[fantasyopenaicompat.Name].(*fantasyopenaicompat.ProviderOptions)
		require.True(t, ok)
		require.Equal(t, int64(1024), googleCompatThinkingConfigOf(opts)["thinking_budget"],
			"the low budget is what the low effort maps to")
		require.Equal(t, true, googleCompatThinkingConfigOf(opts)["include_thoughts"])
		// The original call must stay untouched.
		original, ok := base.ProviderOptions[fantasyopenaicompat.Name].(*fantasyopenaicompat.ProviderOptions)
		require.True(t, ok)
		require.Equal(t, int64(24576), googleCompatThinkingConfigOf(original)["thinking_budget"])
	})

	t.Run("google pinned budget with effort lowers the budget and keeps the effort", func(t *testing.T) {
		t.Parallel()

		// A pinned thinking_budget wins over the effort on the wire, so
		// lowering the effort alone would resend the original budget. The
		// retry lowers the budget and leaves the effort as configured: with
		// the budget pinned, rewriteGoogleCompatThinkingConfig deletes the
		// effort from the wire request, so the effort cannot spend less.
		base := fantasy.Call{
			ProviderOptions: fantasy.ProviderOptions{
				fantasyopenaicompat.Name: &fantasyopenaicompat.ProviderOptions{
					ReasoningEffort: &high,
					ExtraBody:       googleCompatExtraBody(24576),
				},
			},
		}
		retry, loweredEffort, ok := forkSummaryRecoveryCall(base, "google")
		require.True(t, ok)
		require.False(t, loweredEffort, "the pinned budget keeps the effort off the wire")
		opts, ok := retry.ProviderOptions[fantasyopenaicompat.Name].(*fantasyopenaicompat.ProviderOptions)
		require.True(t, ok)
		require.NotNil(t, opts.ReasoningEffort)
		require.Equal(t, high, *opts.ReasoningEffort,
			"the wire ignores the effort while the budget is pinned")
		require.Equal(t, int64(1024), googleCompatThinkingConfigOf(opts)["thinking_budget"])
	})

	t.Run("google pinned budget already low reports false", func(t *testing.T) {
		t.Parallel()

		// Budget 1024 is what the low effort maps to and 0 already ran
		// without thinking, so neither can spend less reasoning.
		for _, budget := range []int64{1024, 0} {
			base := fantasy.Call{
				ProviderOptions: fantasy.ProviderOptions{
					fantasyopenaicompat.Name: &fantasyopenaicompat.ProviderOptions{
						ExtraBody: googleCompatExtraBody(budget),
					},
				},
			}
			_, _, ok := forkSummaryRecoveryCall(base, "google")
			require.False(t, ok, "budget %d", budget)
		}
	})

	t.Run("google dynamic budget sentinel lowers to the low budget", func(t *testing.T) {
		t.Parallel()

		// A thinking_budget of -1 tells Google to budget thinking itself, so
		// the retry pins the low budget instead of the dynamic sentinel.
		base := fantasy.Call{
			ProviderOptions: fantasy.ProviderOptions{
				fantasyopenaicompat.Name: &fantasyopenaicompat.ProviderOptions{
					ExtraBody: googleCompatExtraBody(-1),
				},
			},
		}
		retry, loweredEffort, ok := forkSummaryRecoveryCall(base, "google")
		require.True(t, ok)
		require.False(t, loweredEffort)
		opts, ok := retry.ProviderOptions[fantasyopenaicompat.Name].(*fantasyopenaicompat.ProviderOptions)
		require.True(t, ok)
		require.Equal(t, int64(1024), googleCompatThinkingConfigOf(opts)["thinking_budget"])
	})

	t.Run("google pinned budget already low with high effort reports false", func(t *testing.T) {
		t.Parallel()

		// With the budget pinned, the effort is deleted from the wire
		// request, so a high effort next to a budget that cannot spend less
		// reasoning must not retry either.
		for _, budget := range []int64{1024, 0} {
			base := fantasy.Call{
				ProviderOptions: fantasy.ProviderOptions{
					fantasyopenaicompat.Name: &fantasyopenaicompat.ProviderOptions{
						ReasoningEffort: &high,
						ExtraBody:       googleCompatExtraBody(budget),
					},
				},
			}
			_, _, ok := forkSummaryRecoveryCall(base, "google")
			require.False(t, ok, "budget %d", budget)
		}
	})

	t.Run("bedrock and unknown providers keep the effort-only fallback", func(t *testing.T) {
		t.Parallel()

		// The pinned-budget lowering belongs to the google route; the
		// any-block fallback stays as it is.
		base := fantasy.Call{
			ProviderOptions: fantasy.ProviderOptions{
				fantasyopenaicompat.Name: &fantasyopenaicompat.ProviderOptions{
					ExtraBody: googleCompatExtraBody(24576),
				},
			},
		}
		for _, provider := range []string{"bedrock", "unknown-provider"} {
			_, _, ok := forkSummaryRecoveryCall(base, provider)
			require.False(t, ok, provider)
		}
	})

	t.Run("azure, openrouter and vercel resolve to the compat block", func(t *testing.T) {
		t.Parallel()

		base := fantasy.Call{
			ProviderOptions: fantasy.ProviderOptions{
				fantasyopenaicompat.Name: &fantasyopenaicompat.ProviderOptions{ReasoningEffort: &high},
				// An ignored anthropic block must not count as lowerable.
				fantasyanthropic.Name: &fantasyanthropic.ProviderOptions{Effort: &anthropicHigh},
			},
		}
		for _, provider := range []string{"azure", "openrouter", "vercel"} {
			retry, _, ok := forkSummaryRecoveryCall(base, provider)
			require.True(t, ok, provider)
			compatOpts, ok := retry.ProviderOptions[fantasyopenaicompat.Name].(*fantasyopenaicompat.ProviderOptions)
			require.True(t, ok, provider)
			require.NotNil(t, compatOpts.ReasoningEffort, provider)
			require.Equal(t, low, *compatOpts.ReasoningEffort, provider)
			// The ignored anthropic block stays as configured.
			anthropicOpts, ok := retry.ProviderOptions[fantasyanthropic.Name].(*fantasyanthropic.ProviderOptions)
			require.True(t, ok, provider)
			require.Equal(t, anthropicHigh, *anthropicOpts.Effort, provider)
		}
	})

	t.Run("azure with no lowerable wire block reports false", func(t *testing.T) {
		t.Parallel()

		// An azure compat request already at low plus an inactive anthropic
		// high-effort block: lowering the anthropic block would resend an
		// unchanged request, so the active wire block decides.
		base := fantasy.Call{
			ProviderOptions: fantasy.ProviderOptions{
				fantasyopenaicompat.Name: &fantasyopenaicompat.ProviderOptions{ReasoningEffort: &low},
				fantasyanthropic.Name:    &fantasyanthropic.ProviderOptions{Effort: &anthropicHigh},
			},
		}
		_, _, ok := forkSummaryRecoveryCall(base, "azure")
		require.False(t, ok)
	})

	t.Run("bedrock keeps the any-block fallback", func(t *testing.T) {
		t.Parallel()

		// Bedrock serves Claude models through the anthropic client and every
		// other model through the openai client, and the resolved provider
		// string does not carry the model, so the fork cannot pick the wire
		// block with certainty and lowers any lowerable block.
		base := fantasy.Call{
			ProviderOptions: fantasy.ProviderOptions{
				fantasyanthropic.Name: &fantasyanthropic.ProviderOptions{Effort: &anthropicHigh},
			},
		}
		retry, _, ok := forkSummaryRecoveryCall(base, "bedrock")
		require.True(t, ok)
		opts, ok := retry.ProviderOptions[fantasyanthropic.Name].(*fantasyanthropic.ProviderOptions)
		require.True(t, ok)
		require.Equal(t, anthropicLow, *opts.Effort)
	})

	t.Run("resolved provider without a lowerable block reports false", func(t *testing.T) {
		t.Parallel()

		// A config can carry options for more than one provider. Lowering an
		// ignored anthropic block would resend an unchanged openai request, so
		// the resolved provider decides.
		base := fantasy.Call{
			ProviderOptions: fantasy.ProviderOptions{
				fantasyanthropic.Name: &fantasyanthropic.ProviderOptions{Effort: &anthropicHigh},
			},
		}
		_, _, ok := forkSummaryRecoveryCall(base, fantasyopenai.Name)
		require.False(t, ok)
	})
}
