package chatd

// This file is fork code: it tests that a panic of a tool wrapped for secret
// answers never carries a value to the model.

import (
	"context"
	"net/http"
	"runtime"
	"strings"
	"testing"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chatloop"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

// panicTool panics with what panicWith returns for the call.
type panicTool struct {
	fantasy.AgentTool
	name      string
	panicWith func(fantasy.ToolCall) any
}

func (t panicTool) Info() fantasy.ToolInfo { return fantasy.ToolInfo{Name: t.name} }

func (t panicTool) Run(_ context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	panic(t.panicWith(call))
}

type panicMCPTool struct {
	panicTool
	id uuid.UUID
}

func (t panicMCPTool) MCPServerConfigID() uuid.UUID { return t.id }

// panicValue is a synthetic secret answer.
type panicValue struct{ text string }

func TestSecretAnswerToolPanic(t *testing.T) {
	t.Parallel()

	const value = "panic-v4lue-<&>-77"
	placeholder := secretPlaceholder("call_p")
	f := newNestedSubagentsFixture(t, codersdk.Experiments{codersdk.ExperimentForkNestedSubagents}, Limits{})
	ctx := chatdTestContext(t)
	child, err := f.spawn(t, f.root, childSubagentChatOptions{})
	require.NoError(t, err)
	require.NoError(t, f.fdb.InsertChatSecretAnswer(ctx, forkdb.InsertChatSecretAnswerParams{
		ChatID: child.ID, ToolCallID: "call_p", Value: value,
	}))

	plain := panicValue{text: "no value here"}
	// Each parallel subtest wraps the tools with its own context, because
	// it can wait for a parallel slot longer than ctx lives.
	wrap := func(ctx context.Context) []fantasy.AgentTool {
		return f.server.withSecretAnswers(ctx, []fantasy.AgentTool{
			// write_file gets the value in its input and panics with it.
			panicTool{name: chattool.WriteFileToolName, panicWith: func(call fantasy.ToolCall) any {
				return "bad input " + call.Input
			}},
			panicMCPTool{panicTool: panicTool{name: "org__lookup", panicWith: func(fantasy.ToolCall) any {
				return xerrors.Errorf("lookup %q failed", value)
			}}, id: uuid.New()},
			panicTool{name: "abort", panicWith: func(fantasy.ToolCall) any { return http.ErrAbortHandler }},
			panicTool{name: "plain", panicWith: func(fantasy.ToolCall) any { return plain }},
		}, child)
	}
	writeInput := `{"path":"/a","content":"` + placeholder + `"}`

	t.Run("Scrubbed", func(t *testing.T) {
		t.Parallel()
		ctx := chatdTestContext(t)
		tools := wrap(ctx)
		require.PanicsWithValue(t, "bad input "+writeInput, func() {
			_, _ = tools[0].Run(ctx, fantasy.ToolCall{Input: writeInput})
		})
		require.PanicsWithValue(t, `lookup "`+placeholder+`" failed`, func() {
			_, _ = tools[1].Run(ctx, fantasy.ToolCall{Input: "{}"})
		}, "the MCP wrapper scrubs a panic too")
	})

	t.Run("AsIs", func(t *testing.T) {
		t.Parallel()
		ctx := chatdTestContext(t)
		tools := wrap(ctx)
		require.PanicsWithValue(t, http.ErrAbortHandler, func() {
			_, _ = tools[2].Run(ctx, fantasy.ToolCall{Input: "{}"})
		})
		require.PanicsWithValue(t, plain, func() {
			_, _ = tools[3].Run(ctx, fantasy.ToolCall{Input: "{}"})
		}, "a panic without a value keeps its own value")
	})

	t.Run("Goexit", func(t *testing.T) {
		t.Parallel()
		ctx := chatdTestContext(t)
		exiting := f.server.withSecretAnswers(ctx, []fantasy.AgentTool{
			panicTool{name: "exit", panicWith: func(fantasy.ToolCall) any {
				runtime.Goexit()
				return nil
			}},
		}, child)
		done := make(chan bool, 1)
		go func() {
			returned := false
			defer func() { done <- returned }()
			_, _ = exiting[0].Run(ctx, fantasy.ToolCall{Input: "{}"})
			returned = true
		}()
		returned := testutil.RequireReceive(ctx, t, done)
		require.False(t, returned, "runtime.Goexit still ends the goroutine")
	})

	// The chat loop recovers the panic and returns its text as the tool
	// result and as the error of the tool span.
	t.Run("ChatLoop", func(t *testing.T) {
		t.Parallel()
		ctx := chatdTestContext(t)
		tools := wrap(ctx)
		spans := tracetest.NewSpanRecorder()
		provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans))
		t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
		metrics := chatloop.NewMetricsWithOptions(prometheus.NewRegistry(), chatloop.MetricsOptions{StageMetrics: true})
		step, err := chatloop.ExecuteLocalTools(chatloop.ContextWithScope(ctx, chatloop.ScopeTurn), chatloop.ExecuteLocalToolsOptions{
			Tools: tools[:2],
			ToolCalls: []fantasy.ToolCallContent{
				{ToolCallID: "write", ToolName: chattool.WriteFileToolName, Input: writeInput},
				{ToolCallID: "lookup", ToolName: "org__lookup", Input: "{}"},
			},
			Logger:     testutil.Logger(t),
			Clock:      quartz.NewReal(),
			Stages:     chatloop.NewStageTracer(provider, metrics),
			StageModel: chatloop.StageModel{Provider: "anthropic", ProviderType: "anthropic", Model: "claude"},
		})
		require.NoError(t, err)
		var results int
		for _, content := range step.Content {
			result, ok := fantasy.AsContentType[fantasy.ToolResultContent](content)
			if !ok {
				continue
			}
			results++
			failed, ok := result.Result.(fantasy.ToolResultOutputContentError)
			require.True(t, ok, "a panic is an error result")
			require.Contains(t, failed.Error.Error(), "tool panicked")
			require.Contains(t, failed.Error.Error(), placeholder)
			require.NotContains(t, failed.Error.Error(), value)
		}
		require.Equal(t, 2, results)

		var recorded int
		for _, span := range spans.Ended() {
			require.NotContains(t, span.Status().Description, value)
			for _, event := range span.Events() {
				for _, attr := range event.Attributes {
					text := attr.Value.Emit()
					require.NotContains(t, text, value)
					if strings.Contains(text, placeholder) {
						recorded++
					}
				}
			}
		}
		require.Equal(t, 2, recorded, "each tool span records the scrubbed panic")
	})
}
