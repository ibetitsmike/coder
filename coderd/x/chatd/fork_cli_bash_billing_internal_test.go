package chatd

import (
	"context"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/x/chatd/chatloop"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
)

// TestForkCLIScriptSiblingBilling runs two script bash calls of one step at
// the same time, with their script calls running at the same time. A bash
// call closes its bridge, which waits for its script calls, before it takes
// the end of its own interval, so no script call runs outside it. The step
// adds nothing to the runtime the tool loop measured for the bash calls, and
// the overlap of the two scripts is not billed twice.
func TestForkCLIScriptSiblingBilling(t *testing.T) {
	t.Parallel()

	t.Run("Siblings", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		started := make(chan struct{}, 2)
		release := make(chan struct{})
		h := newForkCLIScriptHarness(t, nil, func(ctx context.Context, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			started <- struct{}{}
			select {
			case <-release:
				return fantasy.NewTextResponse("contents"), nil
			case <-ctx.Done():
				return fantasy.ToolResponse{}, ctx.Err()
			}
		})
		results := make(chan forkclitool.CallResult, 2)
		answered := make(chan struct{})
		h.agent.output = func(context.Context, string, *workspacesdk.ProcessOutputOptions) (workspacesdk.ProcessOutputResponse, error) {
			peer := h.peer(ctx)
			results <- forkCLIBridgeResult[forkclitool.CallResult](t, peer.do(ctx, 1, forkclitool.MethodCall, forkCLIBridgeCallRequest(uuid.New(), "read_file", `{}`)))
			// The two bash calls share the peers channel, so this peer can
			// belong to the other call. A bash call closes its bridge when it
			// ends, so neither ends before both scripts have their answer.
			testutil.TryReceive(ctx, t, answered)
			return workspacesdk.ProcessOutputResponse{Output: "ok", ExitCode: forkCLIScriptExit(0)}, nil
		}
		a := forkCLIBashCall(forkCLIShellJSON(t, forkCLIScriptCommand))
		b := forkCLIBashCall(forkCLIShellJSON(t, forkCLIScriptCommand))
		stepCtx := h.step(ctx, a, b)

		type ran struct {
			resp  fantasy.ToolResponse
			outer chatloop.BilledInterval
		}
		run := func(call fantasy.ToolCallContent) <-chan ran {
			done := make(chan ran, 1)
			go func() {
				start := time.Now()
				resp, err := (&forkCLIBashTool{}).Run(workspacesdk.WithToolCallID(stepCtx, uuid.New()),
					fantasy.ToolCall{ID: call.ToolCallID, Name: forkCLIBashToolName, Input: call.Input})
				if err != nil {
					resp = fantasy.NewTextErrorResponse(err.Error())
				}
				done <- ran{resp: resp, outer: chatloop.BilledInterval{Start: start, End: time.Now()}}
			}()
			return done
		}
		aDone, bDone := run(a), run(b)
		// Both script calls run before either is released, so the two
		// scripts overlap.
		testutil.RequireReceive(ctx, t, started)
		testutil.RequireReceive(ctx, t, started)
		close(release)
		for range 2 {
			require.Equal(t, forkclitool.CallCompleted, testutil.RequireReceive(ctx, t, results).Status)
		}
		close(answered)
		aRan, bRan := testutil.RequireReceive(ctx, t, aDone), testutil.RequireReceive(ctx, t, bDone)
		require.True(t, forkCLIScriptExecuteResult(t, aRan.resp).Success)
		require.True(t, forkCLIScriptExecuteResult(t, bRan.resp).Success)

		for _, call := range []fantasy.ToolCallContent{a, b} {
			report := forkCLIScriptReportOf(stepCtx, t, call.ToolCallID)
			require.NoError(t, report.err)
			require.Zero(t, report.uncovered, "the script calls ran inside their bash call")
		}

		// The tool loop bills the union of the bash calls' intervals. The
		// scripts add nothing to it.
		batch := chatloop.BilledIntervalsDuration([]chatloop.BilledInterval{aRan.outer, bRan.outer})
		outcome := &chatloop.PersistedStep{
			Content: []fantasy.Content{
				forkCLIScriptToolResult(a.ToolCallID, forkCLIBashToolName),
				forkCLIScriptToolResult(b.ToolCallID, forkCLIBashToolName),
			},
			BatchRuntime: batch,
		}
		var spawnErr error
		_, err := h.s.forkPostToolUseResults(stepCtx, chatWorkerTaskStartInput{ChatID: h.chat.ID}, h.prepared, outcome, &spawnErr)
		require.NoError(t, err)
		require.NoError(t, spawnErr)
		require.Equal(t, batch, outcome.BatchRuntime, "the overlap of the two scripts is billed once")
	})

	// A command handed off to the background while a script call runs: the
	// bridge closes, the call ends, and its time still lies inside the bash
	// call.
	t.Run("Handoff", func(t *testing.T) {
		t.Parallel()
		ctx := testutil.Context(t, testutil.WaitLong)
		gate := newForkCLIGate(t)
		h := newForkCLIScriptHarness(t, nil, func(ctx context.Context, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			return fantasy.ToolResponse{}, gate.wait(ctx)
		})
		h.agent.output = func(context.Context, string, *workspacesdk.ProcessOutputOptions) (workspacesdk.ProcessOutputResponse, error) {
			peer := h.peer(ctx)
			peer.send(ctx, 1, forkclitool.MethodCall, forkCLIBridgeCallRequest(uuid.New(), "read_file", `{}`))
			gate.requireStarted(ctx, t)
			return forkCLIScriptHandoff(), nil
		}
		call := forkCLIBashCall(forkCLIShellJSON(t, forkCLIScriptCommand))
		stepCtx := h.step(ctx, call)

		result := forkCLIScriptExecuteResult(t, h.run(stepCtx, uuid.New(), call))
		require.NotEmpty(t, result.BackgroundProcessID)
		report := forkCLIScriptReportOf(stepCtx, t, call.ToolCallID)
		require.NoError(t, report.err)
		require.Zero(t, report.uncovered, "the canceled script call ended inside the bash call")
	})
}
