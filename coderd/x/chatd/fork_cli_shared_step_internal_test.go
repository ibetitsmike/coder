package chatd

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chatadvisor"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
)

// forkCLIStubTool runs run in place of the tool it wraps. It keeps the
// wrapped tool's step order, so the step places it as the real tool.
type forkCLIStubTool struct {
	fantasy.AgentTool
	run func(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error)
}

func (t forkCLIStubTool) Run(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	return t.run(ctx, call)
}

func (t forkCLIStubTool) SerialToolCalls() bool {
	serial, ok := t.AgentTool.(interface{ SerialToolCalls() bool })
	return ok && serial.SerialToolCalls()
}

func (t forkCLIStubTool) ToolCallOrderKey(input string) string {
	ordered, ok := t.AgentTool.(interface{ ToolCallOrderKey(string) string })
	if !ok {
		return ""
	}
	return ordered.ToolCallOrderKey(input)
}

// forkCLIStubs replaces each control tool named in stubs.
func forkCLIStubs(stubs map[string]func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error)) func(fantasy.AgentTool) fantasy.AgentTool {
	return func(tool fantasy.AgentTool) fantasy.AgentTool {
		run, ok := stubs[tool.Info().Name]
		if !ok {
			return tool
		}
		return forkCLIStubTool{AgentTool: tool, run: run}
	}
}

// forkCLIStubChild is the chat_id argument of call.
func forkCLIStubChild(call fantasy.ToolCall) string {
	var args struct {
		ChatID string `json:"chat_id"`
	}
	_ = json.Unmarshal([]byte(call.Input), &args)
	return args.ChatID
}

// forkCLIWaitResult is what wait_agent answers for a child that finished.
func forkCLIWaitResult(call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	return fantasy.NewTextResponse(`{"chat_id":"` + forkCLIStubChild(call) + `","status":"waiting","report":"done"}`), nil
}

func forkCLIWaitCommand(child uuid.UUID) string {
	return "coder tool wait_agent --chat_id " + child.String()
}

// forkCLIAlone is the refusal of a server control action that must be the
// only call of its step.
func forkCLIAlone(name string) string {
	return name + " runs on the server, so it must be the only tool call of its step. Call it again alone."
}

// completedRows is the number of completed journal rows of tool.
func (f *forkCLIParkFixture) completedRows(t *testing.T, tool string) int {
	t.Helper()
	n := 0
	for _, row := range f.controlRows(t) {
		if row.ToolID == forkCLIControlPauseToolID(tool) && row.State == string(forkclitool.EventCompleted) {
			n++
		}
	}
	return n
}

// TestForkCLISharedStepWaits sends five wait_agent calls and a
// list_templates call in one step. The waits run at the same time, as five
// native waits do, and list_templates completes while they still wait.
// Each bash call gets one result, and the unbilled waits add no billed
// call.
func TestForkCLISharedStepWaits(t *testing.T) {
	t.Parallel()
	const waits = 5
	meet := newForkCLIMeetConn(waits)
	release := make(chan struct{})
	var calls [][]chattest.AnthropicChunk
	var children []uuid.UUID
	for range waits {
		child := uuid.New()
		children = append(children, child)
		calls = append(calls, forkCLIBashStep(t, forkCLIWaitCommand(child)))
	}
	calls = append(calls, forkCLIBashStep(t, forkCLIControlCommand))
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		control: forkCLIControlScope(),
		steps:   [][]chattest.AnthropicChunk{forkCLICallsStep(calls...)},
		wrapControl: forkCLIStubs(map[string]func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error){
			waitAgentToolName: func(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
				if err := meet.meet(ctx); err != nil {
					return fantasy.NewTextErrorResponse(err.Error()), nil
				}
				select {
				case <-release:
				case <-ctx.Done():
					return fantasy.NewTextErrorResponse(ctx.Err().Error()), nil
				}
				return forkCLIWaitResult(call)
			},
		}),
	})
	select {
	case <-meet.met:
	case <-f.ctx.Done():
		t.Fatal("the waits did not all start")
	}
	testutil.Eventually(f.ctx, t, func(context.Context) bool {
		return f.completedRows(t, forkCLIListTemplates) == 1
	}, testutil.IntervalFast)
	require.Zero(t, f.completedRows(t, waitAgentToolName), "the waits still wait")
	close(release)

	f.wait(t, database.ChatStatusWaiting)
	results := f.toolParts(t, codersdk.ChatMessagePartTypeToolResult)
	require.Len(t, results, waits+1)
	for _, result := range results {
		require.False(t, result.IsError, string(result.Result))
	}
	streams := f.streams()
	require.Len(t, streams, 2)
	text := promptLoadRequestText(t, streams[1])
	require.NotContains(t, text, "must be the only tool call of its step")
	require.Contains(t, text, "No templates are available to this chat")
	for _, child := range children {
		require.Contains(t, text, child.String())
	}
	require.Equal(t, waits, f.completedRows(t, waitAgentToolName))
	usage := f.batchUsage(t)
	require.Len(t, usage, 1)
	require.Equal(t, 1, usage[0].BilledCalls, "only list_templates is billed")
}

// TestForkCLISharedStepSpawn spawns two children and waits for a third in
// one step. Each call runs once and gets its own result.
func TestForkCLISharedStepSpawn(t *testing.T) {
	t.Parallel()
	var spawns atomic.Int32
	child := uuid.New()
	spawn := `coder tool spawn_agent --json '{"type":"general","prompt":"p"}'`
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		control: forkCLIControlScope(),
		steps: [][]chattest.AnthropicChunk{forkCLICallsStep(
			forkCLIBashStep(t, spawn),
			forkCLIBashStep(t, spawn),
			forkCLIBashStep(t, forkCLIWaitCommand(child)),
		)},
		wrapControl: forkCLIStubs(map[string]func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error){
			spawnAgentToolName: func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
				spawns.Add(1)
				return fantasy.NewTextResponse(`{"chat_id":"` + uuid.NewString() + `","status":"pending"}`), nil
			},
			waitAgentToolName: func(_ context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
				return forkCLIWaitResult(call)
			},
		}),
	})
	f.wait(t, database.ChatStatusWaiting)
	require.EqualValues(t, 2, spawns.Load())
	results := f.toolParts(t, codersdk.ChatMessagePartTypeToolResult)
	require.Len(t, results, 3)
	for _, result := range results {
		require.False(t, result.IsError, string(result.Result))
	}
	streams := f.streams()
	require.Len(t, streams, 2)
	text := promptLoadRequestText(t, streams[1])
	require.NotContains(t, text, "must be the only tool call of its step")
	require.Contains(t, text, child.String())
	require.Equal(t, 2, f.completedRows(t, spawnAgentToolName))
	require.Equal(t, 1, f.completedRows(t, waitAgentToolName))
	for _, usage := range f.batchUsage(t) {
		require.Zero(t, usage.BilledCalls, "subagent calls are not billed")
	}
}

// TestForkCLISharedStepOrderKey sends message_agent and then wait_agent to
// the same child in one step, under tool ordering. The message fails, so
// the wait does not return the child's earlier reply, as a native wait
// after a failed native message does not.
func TestForkCLISharedStepOrderKey(t *testing.T) {
	t.Parallel()
	child := uuid.New()
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		control:     forkCLIControlScope(),
		experiments: codersdk.Experiments{codersdk.ExperimentForkToolOrdering},
		steps: [][]chattest.AnthropicChunk{forkCLITwoCallStep(
			forkCLIBashStep(t, "coder tool message_agent --chat_id "+child.String()+" --message hi"),
			forkCLIBashStep(t, forkCLIWaitCommand(child)),
		)},
		wrapControl: forkCLIStubs(map[string]func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error){
			messageAgentToolName: func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
				return fantasy.NewTextErrorResponse("the child is gone"), nil
			},
		}),
	})
	f.wait(t, database.ChatStatusWaiting)
	results := f.toolParts(t, codersdk.ChatMessagePartTypeToolResult)
	require.Len(t, results, 2)
	streams := f.streams()
	require.Len(t, streams, 2)
	text := promptLoadRequestText(t, streams[1])
	require.Contains(t, text, "message_agent to this agent failed earlier in this step, so wait_agent did not wait")
	require.Contains(t, text, "the child is gone")
	require.NotContains(t, text, "must be the only tool call of its step")
}

// TestForkCLISharedStepDelivered sends message_agent and then wait_agent to
// the same child in one step, under tool ordering. The child already has a
// report and runs again on the message. The wait returns its new report.
func TestForkCLISharedStepDelivered(t *testing.T) {
	t.Parallel()
	const oldReport, newReport = "OLD-REPORT", "NEW-REPORT"
	var (
		asked = make(chan struct{}, 1)
		ready = make(chan struct{})
		// The first reply waits for the child, whose ID its commands name.
		// The child gets the next two.
		steps = [][]chattest.AnthropicChunk{
			nil,
			chattest.AnthropicTextChunks(oldReport),
			chattest.AnthropicTextChunks(newReport),
		}
		waited = make(chan struct{})
	)
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		control:     forkCLIControlScope(),
		experiments: codersdk.Experiments{codersdk.ExperimentForkToolOrdering},
		steps:       steps,
		onStream: func(i int) {
			if i == 0 {
				asked <- struct{}{}
				<-ready
			}
		},
		// The message waits for wait_agent to return, or for a bound, so
		// without an order the wait reads the child before the message
		// reaches it.
		wrapControl: func(tool fantasy.AgentTool) fantasy.AgentTool {
			switch tool.Info().Name {
			case messageAgentToolName:
				return forkGatedTool{AgentTool: tool, before: func(context.Context) {
					select {
					case <-waited:
					case <-time.After(testutil.IntervalSlow):
					}
				}}
			case waitAgentToolName:
				return forkGatedTool{AgentTool: tool, after: func(context.Context, fantasy.ToolResponse) {
					close(waited)
				}}
			}
			return tool
		},
	})
	testutil.RequireReceive(f.ctx, t, asked)
	child, err := f.server.createChildSubagentChatWithOptions(f.ctx, f.chat, "do the work", "", childSubagentChatOptions{})
	require.NoError(t, err)
	testutil.Eventually(f.ctx, t, func(ctx context.Context) bool {
		got, err := f.store.db.GetChatByID(ctx, child.ID)
		return err == nil && got.Status == database.ChatStatusWaiting
	}, testutil.IntervalFast)
	steps[0] = forkCLITwoCallStep(
		forkCLIBashStep(t, "coder tool message_agent --chat_id "+child.ID.String()+" --message more"),
		forkCLIBashStep(t, forkCLIWaitCommand(child.ID)),
	)
	close(ready)

	f.wait(t, database.ChatStatusWaiting)
	results := f.toolParts(t, codersdk.ChatMessagePartTypeToolResult)
	require.Len(t, results, 2)
	for _, result := range results {
		require.False(t, result.IsError, string(result.Result))
		require.NotContains(t, string(result.Result), oldReport)
	}
	require.Contains(t, string(results[1].Result), newReport)
	require.Equal(t, 1, f.completedRows(t, messageAgentToolName))
	require.Equal(t, 1, f.completedRows(t, waitAgentToolName))
}

// TestForkCLISharedStepSerial sends run_workflow between two
// list_templates calls. run_workflow is serial: it starts after the call
// before it ends, and the call after it starts after it ends.
func TestForkCLISharedStepSerial(t *testing.T) {
	t.Parallel()
	var (
		firstDone    = make(chan struct{})
		workflowDone = make(chan struct{})
		afterFirst   atomic.Bool
		afterRun     atomic.Bool
	)
	closed := func(ch chan struct{}) bool {
		select {
		case <-ch:
			return true
		default:
			return false
		}
	}
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		control:     forkCLIControlScope(),
		experiments: codersdk.Experiments{codersdk.ExperimentForkWorkflows},
		steps: [][]chattest.AnthropicChunk{forkCLICallsStep(
			forkCLIBashStep(t, "coder tool list_templates --query a"),
			forkCLIBashStep(t, "coder tool run_workflow --name w"),
			forkCLIBashStep(t, "coder tool list_templates --query b"),
		)},
		wrapControl: forkCLIStubs(map[string]func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error){
			forkCLIListTemplates: func(_ context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
				if strings.Contains(call.Input, `"a"`) {
					close(firstDone)
				} else {
					afterRun.Store(closed(workflowDone))
				}
				return fantasy.NewTextResponse("[]"), nil
			},
			runWorkflowToolName: func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
				afterFirst.Store(closed(firstDone))
				close(workflowDone)
				return fantasy.NewTextResponse(`{"run_id":"r","status":"running"}`), nil
			},
		}),
	})
	f.wait(t, database.ChatStatusWaiting)
	require.True(t, afterFirst.Load(), "run_workflow started before the call before it ended")
	require.True(t, afterRun.Load(), "the call after run_workflow started before it ended")
	require.Len(t, f.toolParts(t, codersdk.ChatMessagePartTypeToolResult), 3)
	require.Equal(t, 1, f.completedRows(t, runWorkflowToolName))
	require.Equal(t, 2, f.completedRows(t, forkCLIListTemplates))
}

// TestForkCLISharedStepAlone sends a control action that must run alone
// beside a wait_agent call. Only that action is refused, and the wait
// runs.
func TestForkCLISharedStepAlone(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		tool     string
		command  string
		planMode bool
	}{
		{name: "Pause", tool: askUserQuestionToolName, command: forkCLIPauseAsk, planMode: true},
		{name: "Lifecycle", tool: "create_workspace", command: "coder tool create_workspace --template_id " + uuid.NewString()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			child := uuid.New()
			f := newForkCLIParkFixture(t, forkCLIParkOptions{
				control:  forkCLIControlScope(),
				planMode: tc.planMode,
				steps: [][]chattest.AnthropicChunk{forkCLITwoCallStep(
					forkCLIBashStep(t, tc.command),
					forkCLIBashStep(t, forkCLIWaitCommand(child)),
				)},
				wrapControl: forkCLIStubs(map[string]func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error){
					waitAgentToolName: func(_ context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
						return forkCLIWaitResult(call)
					},
				}),
			})
			f.wait(t, database.ChatStatusWaiting)
			streams := f.streams()
			require.Len(t, streams, 2)
			text := promptLoadRequestText(t, streams[1])
			require.Equal(t, 1, strings.Count(text, forkCLIAlone(tc.tool)), text)
			require.NotContains(t, text, forkCLIAlone(waitAgentToolName))
			require.Contains(t, text, child.String())
			rows := f.controlRows(t)
			require.Len(t, rows, 1)
			require.Equal(t, forkCLIControlPauseToolID(waitAgentToolName), rows[0].ToolID)
			require.Equal(t, string(forkclitool.EventCompleted), rows[0].State)
		})
	}
}

// TestForkCLISharedStepInterrupt interrupts the chat while two wait_agent
// calls of one step wait. Both waits end, and the interrupt answers both
// bash calls.
func TestForkCLISharedStepInterrupt(t *testing.T) {
	t.Parallel()
	meet := newForkCLIMeetConn(2)
	var (
		mu       sync.Mutex
		canceled int
	)
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		control: forkCLIControlScope(),
		steps: [][]chattest.AnthropicChunk{forkCLITwoCallStep(
			forkCLIBashStep(t, forkCLIWaitCommand(uuid.New())),
			forkCLIBashStep(t, forkCLIWaitCommand(uuid.New())),
		)},
		wrapControl: forkCLIStubs(map[string]func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error){
			waitAgentToolName: func(ctx context.Context, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
				if err := meet.meet(ctx); err != nil {
					return fantasy.NewTextErrorResponse(err.Error()), nil
				}
				<-ctx.Done()
				mu.Lock()
				canceled++
				mu.Unlock()
				return fantasy.NewTextErrorResponse(ctx.Err().Error()), nil
			},
		}),
	})
	select {
	case <-meet.met:
	case <-f.ctx.Done():
		t.Fatal("the waits did not all start")
	}
	chat, err := f.store.db.GetChatByID(f.ctx, f.chat.ID)
	require.NoError(t, err)
	_, _, err = f.server.InterruptChat(f.ctx, chat)
	require.NoError(t, err)

	f.wait(t, database.ChatStatusWaiting)
	require.Len(t, f.streams(), 1)
	mu.Lock()
	require.Equal(t, 2, canceled)
	mu.Unlock()
	results := f.toolParts(t, codersdk.ChatMessagePartTypeToolResult)
	require.Len(t, results, 2)
	for _, result := range results {
		require.Contains(t, string(result.Result), interruptedToolResultErrorMessage)
	}
}

// TestForkCLIControlStepResult publishes the inner call's result as the
// bash call's result only when the step does not commit it.
func TestForkCLIControlStepResult(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		stepResult bool
		results    int
	}{
		{name: "Alone", results: 1},
		{name: "Step", stepResult: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			c := newForkCLIControlFixture(t, nil)
			var (
				mu    sync.Mutex
				parts []codersdk.ChatMessagePart
			)
			call := c.call(t, `coder tool create_workspace --json '{}'`)
			call.StepResult = tc.stepResult
			call.Publish = func(_ codersdk.ChatMessageRole, part codersdk.ChatMessagePart) {
				mu.Lock()
				defer mu.Unlock()
				parts = append(parts, part)
			}
			out := c.d.control(ctx, call)
			require.NoError(t, out.Err)
			require.Equal(t, forkclitool.CallCompleted, out.Result.Status)
			mu.Lock()
			defer mu.Unlock()
			results := 0
			for _, part := range parts {
				require.Equal(t, "call_bash", part.ToolCallID)
				if part.Type == codersdk.ChatMessagePartTypeToolResult {
					results++
				}
			}
			require.Equal(t, tc.results, results)
		})
	}
}

// TestForkCLIStepControlTools keeps the stepped list explicit: every
// standalone builtin runs inside the step, or is a pause, a lifecycle tool
// or advisor, which run alone.
func TestForkCLIStepControlTools(t *testing.T) {
	t.Parallel()
	for name, disposition := range forkCLIBuiltinDispositions {
		if disposition != forkCLIStandaloneCLI {
			continue
		}
		_, stepped := forkCLIStepControlTools[name]
		_, pause := forkCLIControlPauseNames[name]
		_, lifecycle := forkCLILifecycleTools[forkCLIControlPauseToolID(name)]
		alone := pause || lifecycle || name == chatadvisor.ToolName
		require.NotEqual(t, stepped, alone, name)
	}
	for name := range forkCLIStepControlTools {
		require.Equal(t, forkCLIStandaloneCLI, forkCLIBuiltinDispositions[name], name)
	}
}
