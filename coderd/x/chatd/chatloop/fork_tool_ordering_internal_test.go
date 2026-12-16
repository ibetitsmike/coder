package chatloop

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

type keyedToolInput struct {
	Key  string `json:"key"`
	Name string `json:"name"`
}

type keyedMarkerTool struct{ fantasy.AgentTool }

func (keyedMarkerTool) ToolCallOrderKey(input string) string {
	var args keyedToolInput
	_ = json.Unmarshal([]byte(input), &args)
	return args.Key
}

func keyedCall(id, key, name string) fantasy.ToolCallContent {
	input, _ := json.Marshal(keyedToolInput{Key: key, Name: name})
	return fantasy.ToolCallContent{ToolCallID: id, ToolName: "keyed_tool", Input: string(input)}
}

func newKeyedTool(run func(ctx context.Context, args keyedToolInput) (fantasy.ToolResponse, error)) fantasy.AgentTool {
	return keyedMarkerTool{AgentTool: fantasy.NewAgentTool(
		"keyed_tool",
		"orders calls by key",
		func(ctx context.Context, args keyedToolInput, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			return run(ctx, args)
		},
	)}
}

func priorNames(ctx context.Context) []string {
	var names []string
	for _, r := range PriorOrderedToolResults(ctx) {
		names = append(names, r.ToolCallID)
	}
	return names
}

func TestForkOrderedToolCalls(t *testing.T) {
	t.Parallel()

	t.Run("SameKeyInOrderOtherKeysConcurrent", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitShort)

		var mu sync.Mutex
		var events []string
		record := func(e string) {
			mu.Lock()
			defer mu.Unlock()
			events = append(events, e)
		}
		otherStarted := make(chan struct{})
		unkeyedStarted := make(chan struct{})
		priors := make(map[string][]string)
		tool := newKeyedTool(func(ctx context.Context, args keyedToolInput) (fantasy.ToolResponse, error) {
			mu.Lock()
			priors[args.Name] = priorNames(ctx)
			mu.Unlock()
			switch args.Name {
			case "a1":
				// a1 finishes only after the other key and the unkeyed
				// call started, so ordering does not serialize them.
				testutil.TryReceive(ctx, t, otherStarted)
				testutil.TryReceive(ctx, t, unkeyedStarted)
			case "b1":
				close(otherStarted)
			case "u1":
				close(unkeyedStarted)
			}
			record(args.Name + ":start")
			time.Sleep(time.Millisecond)
			record(args.Name + ":end")
			return fantasy.NewTextResponse(args.Name), nil
		})

		calls := []fantasy.ToolCallContent{
			keyedCall("a1", "a", "a1"),
			keyedCall("b1", "b", "b1"),
			keyedCall("a2", "a", "a2"),
			keyedCall("u1", "", "u1"),
			keyedCall("a3", "a", "a3"),
		}
		results := newToolBatch(ExecuteLocalToolsOptions{
			Tools: []fantasy.AgentTool{tool},
			Clock: quartz.NewReal(),
		}, "fake", "fake-model").run(ctx, calls, time.Time{})

		var aEvents []string
		for _, e := range events {
			if e[0] == 'a' {
				aEvents = append(aEvents, e)
			}
		}
		require.Equal(t, []string{"a1:start", "a1:end", "a2:start", "a2:end", "a3:start", "a3:end"}, aEvents)
		require.Empty(t, priors["a1"])
		require.Equal(t, []string{"a1"}, priors["a2"])
		require.Equal(t, []string{"a1", "a2"}, priors["a3"])
		require.Empty(t, priors["b1"])
		require.Empty(t, priors["u1"])
		require.Len(t, results, len(calls))
		for i, tc := range calls {
			require.Equal(t, tc.ToolCallID, results[i].content.ToolCallID)
			require.IsType(t, fantasy.ToolResultOutputContentText{}, results[i].content.Result)
		}
	})

	t.Run("PanicDoesNotBlockSuccessor", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitShort)

		var gotPrior []fantasy.ToolResultContent
		tool := newKeyedTool(func(ctx context.Context, args keyedToolInput) (fantasy.ToolResponse, error) {
			if args.Name == "a1" {
				panic("boom")
			}
			gotPrior = PriorOrderedToolResults(ctx)
			return fantasy.NewTextResponse(args.Name), nil
		})
		calls := []fantasy.ToolCallContent{keyedCall("a1", "a", "a1"), keyedCall("a2", "a", "a2")}
		results := newToolBatch(ExecuteLocalToolsOptions{
			Tools: []fantasy.AgentTool{tool},
			Clock: quartz.NewReal(),
		}, "fake", "fake-model").run(ctx, calls, time.Time{})

		require.IsType(t, fantasy.ToolResultOutputContentError{}, results[0].content.Result)
		require.IsType(t, fantasy.ToolResultOutputContentText{}, results[1].content.Result)
		require.Len(t, gotPrior, 1)
		require.IsType(t, fantasy.ToolResultOutputContentError{}, gotPrior[0].Result)
	})

	t.Run("CanceledStepDoesNotHang", func(t *testing.T) {
		t.Parallel()
		testCtx := testutil.Context(t, testutil.WaitShort)
		ctx, cancel := context.WithCancel(testCtx)

		release := make(chan struct{})
		a1Started := make(chan struct{})
		tool := newKeyedTool(func(ctx context.Context, args keyedToolInput) (fantasy.ToolResponse, error) {
			if args.Name == "a1" {
				// Ignores cancellation until the successor ran.
				close(a1Started)
				select {
				case <-release:
				case <-testCtx.Done():
				}
				return fantasy.NewTextResponse(args.Name), nil
			}
			close(release)
			return fantasy.NewTextErrorResponse(ctx.Err().Error()), nil
		})
		go func() {
			testutil.TryReceive(testCtx, t, a1Started)
			cancel()
		}()
		calls := []fantasy.ToolCallContent{keyedCall("a1", "a", "a1"), keyedCall("a2", "a", "a2")}
		results := newToolBatch(ExecuteLocalToolsOptions{
			Tools: []fantasy.AgentTool{tool},
			Clock: quartz.NewReal(),
		}, "fake", "fake-model").run(ctx, calls, time.Time{})
		require.Len(t, results, 2)
		require.IsType(t, fantasy.ToolResultOutputContentError{}, results[1].content.Result)
	})

	t.Run("SerialToolIgnoresKey", func(t *testing.T) {
		t.Parallel()
		b := newToolBatch(ExecuteLocalToolsOptions{
			Tools: []fantasy.AgentTool{serialKeyedTool{newKeyedTool(nil).(keyedMarkerTool)}},
		}, "fake", "fake-model")
		require.Empty(t, b.toolCallOrderKey(keyedCall("a1", "a", "a1")))
	})
}

type serialKeyedTool struct{ keyedMarkerTool }

func (serialKeyedTool) SerialToolCalls() bool { return true }
