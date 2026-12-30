package chatloop

import (
	"context"
	"slices"
	"sync"

	"charm.land/fantasy"
)

// orderedToolCaller is implemented by tools whose calls on one resource
// must run in tool-call order within a step. Calls that return the same
// non-empty key run one after another in call order. Calls with an empty
// key, or with different keys, stay concurrent. Serial tools ignore keys.
type orderedToolCaller interface {
	ToolCallOrderKey(input string) string
}

type priorOrderedResultsKey struct{}

// PriorOrderedToolResults returns the results of the earlier calls in this
// step that share the running call's order key, in call order. It returns
// nil for unkeyed calls and for the first call of a key.
func PriorOrderedToolResults(ctx context.Context) []fantasy.ToolResultContent {
	results, _ := ctx.Value(priorOrderedResultsKey{}).([]fantasy.ToolResultContent)
	return results
}

// WithPriorOrderedToolResults returns ctx carrying results as the earlier
// calls that share the running call's order key, for callers that order
// calls across separate batches.
func WithPriorOrderedToolResults(ctx context.Context, results []fantasy.ToolResultContent) context.Context {
	if len(results) == 0 {
		return ctx
	}
	return context.WithValue(ctx, priorOrderedResultsKey{}, results)
}

func (b *toolBatch) toolCallOrderKey(tc fantasy.ToolCallContent) string {
	ordered, ok := b.tools[tc.ToolName].(orderedToolCaller)
	if !ok || b.isSerialToolCall(tc.ToolName) {
		return ""
	}
	return ordered.ToolCallOrderKey(tc.Input)
}

// forkOrderToolCalls wraps runCall so that concurrent calls sharing an
// order key run in call order, and each sees the results of its
// predecessors through PriorOrderedToolResults. It returns runCall
// unchanged when no call has a key.
func (b *toolBatch) forkOrderToolCalls(
	ctx context.Context,
	calls []fantasy.ToolCallContent,
	executions []toolExecutionResult,
	runCall func(int, fantasy.ToolCallContent),
) func(int, fantasy.ToolCallContent) {
	keys := make([]string, len(calls))
	prev := make([]chan struct{}, len(calls))
	done := make([]chan struct{}, len(calls))
	last := make(map[string]chan struct{})
	for i, tc := range calls {
		keys[i] = b.toolCallOrderKey(tc)
		if keys[i] == "" {
			continue
		}
		done[i] = make(chan struct{})
		prev[i] = last[keys[i]]
		last[keys[i]] = done[i]
	}
	if len(last) == 0 {
		return runCall
	}

	// Calls of one key run strictly one after another, so the results
	// recorded for a key when a call starts are exactly its predecessors.
	var mu sync.Mutex
	finished := make(map[string][]fantasy.ToolResultContent)
	baseCallContext := b.opts.ToolCallContext
	b.opts.ToolCallContext = func(ctx context.Context, tc fantasy.ToolCallContent) context.Context {
		if baseCallContext != nil {
			ctx = baseCallContext(ctx, tc)
		}
		key := b.toolCallOrderKey(tc)
		if key == "" {
			return ctx
		}
		mu.Lock()
		prior := slices.Clone(finished[key])
		mu.Unlock()
		if len(prior) == 0 {
			return ctx
		}
		return context.WithValue(ctx, priorOrderedResultsKey{}, prior)
	}

	return func(i int, tc fantasy.ToolCallContent) {
		if done[i] == nil {
			runCall(i, tc)
			return
		}
		defer close(done[i])
		if prev[i] != nil {
			// A canceled step must not hang on a predecessor that
			// ignores cancellation. The call then runs with the
			// canceled context and fails on its own.
			select {
			case <-prev[i]:
			case <-ctx.Done():
			}
		}
		runCall(i, tc)
		mu.Lock()
		finished[keys[i]] = append(finished[keys[i]], executions[i].content)
		mu.Unlock()
	}
}
