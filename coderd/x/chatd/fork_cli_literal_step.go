package chatd

import (
	"context"
	"sync"
	"time"

	"charm.land/fantasy"
	"github.com/google/uuid"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/x/chatd/chatloop"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

// isLiteralCall reports whether call is a bash call that the turn runs on
// the server as one literal or bootstrap call, inside the step beside its
// siblings. isStepCall also takes the control actions that run there.
func (t *forkCLITurn) isLiteralCall(call fantasy.ToolCallContent) bool {
	if t.control == nil || call.ToolName != forkCLIBashToolName {
		return false
	}
	input, err := forkCLIDecodeShellInput([]byte(call.Input))
	if err != nil {
		return false
	}
	decision := t.snap.admitShell(t.shell, input)
	return decision.Route == forkCLIControlServer &&
		(decision.Kind == forkCLIForegroundLiteral || decision.Kind == forkCLIForegroundBootstrap)
}

// forkCLILiteralLink orders the literal calls of a step: a call places its
// inner call in the step's coordinator only after the call before it has
// placed its own, or has ended. A call that waits for a claim another
// worker holds places its inner call before it waits, so a later serial
// call or a later call with the same order key waits for it, and the
// other calls go on.
type forkCLILiteralLink struct {
	prev <-chan struct{}
	done chan struct{}
	once sync.Once
}

func (l *forkCLILiteralLink) release() {
	l.once.Do(func() { close(l.done) })
}

// forkCLILiteralChain links the literal calls ids in call order.
func forkCLILiteralChain(ids []string) map[string]*forkCLILiteralLink {
	chain := make(map[string]*forkCLILiteralLink, len(ids))
	var prev <-chan struct{}
	for _, id := range ids {
		link := &forkCLILiteralLink{prev: prev, done: make(chan struct{})}
		chain[id] = link
		prev = link.done
	}
	return chain
}

// setFence records the first fence error of the step and ends its literal
// calls. The step commits nothing after one.
func (st *forkCLIScriptStep) setFence(err error) {
	st.fence.set(err)
	if st.coord != nil {
		st.coord.stop()
	}
}

// forkCLIStepFenceError is the error that ends the step after a call of the
// step lost its fenced claim, or nil. executeLocalTools returns it before
// it commits anything.
func forkCLIStepFenceError(ctx context.Context) error {
	st, ok := ctx.Value(forkCLIScriptStepKey{}).(*forkCLIScriptStep)
	if !ok {
		return nil
	}
	if err := st.fence.Err(); err != nil {
		return normalizeTaskTransitionError(err, "claim literal call")
	}
	return nil
}

// runLiteral runs one literal or bootstrap bash call of the step on the
// server, or one control action that steppedControl admits. The call is
// decided again on the current tools and policy,
// without hooks. Then the dispatcher claims it in the journal under the
// generation fence, with its own key, runs the bound tool's hooks and the
// tool, and records the outcome. The step's coordinator places the inner
// call among the step's other literal calls, so reads run at the same time
// and serial tools and calls with the same order key wait. A retry on any
// worker replays the record with no hook.
//
// The bash call bills only the inner call's run, as a native call bills
// only its tool: waiting for an earlier call or a busy claim, the hooks
// and the journal record are not billed, and a replay bills nothing. A
// lost fence ends every literal call of the step, and the step commits
// nothing. A call that another worker still holds keeps its place in the
// coordinator and is retried every lease renewal until that worker
// finishes or its lease expires.
func (st *forkCLIScriptStep) runLiteral(ctx context.Context, call fantasy.ToolCall) fantasy.ToolResponse {
	turn := st.turn
	link := st.chain[call.ID]
	if link == nil || turn.control == nil || st.coord == nil {
		return fantasy.NewTextErrorResponse("bash is not available in this chat yet")
	}
	defer link.release()
	report := func(r forkCLIScriptReport) {
		st.mu.Lock()
		st.reports[call.ID] = r
		st.mu.Unlock()
	}
	canceled := func() fantasy.ToolResponse {
		chatloop.ForkUnbillCall(ctx)
		report(forkCLIScriptReport{skipPost: true})
		return fantasy.NewTextErrorResponse("the call was canceled")
	}
	if link.prev != nil {
		select {
		case <-link.prev:
		case <-ctx.Done():
			return canceled()
		}
	}
	// A call after a lost fence or a failed turn does not start.
	if st.fence.Err() != nil || st.coord.scope.Err() != nil {
		return canceled()
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(st.coord.scope, cancel)()

	input, err := forkCLIDecodeShellInput([]byte(call.Input))
	if err != nil {
		return fantasy.NewTextErrorResponse("invalid input: " + err.Error())
	}
	admitted := turn.snap.admitShell(turn.shell, input)
	if refusal := forkCLIControlUnsupported(st.prepared, admitted.Entry.Name); refusal != "" {
		return fantasy.NewTextErrorResponse(refusal)
	}

	clock := st.s.opts.Clock
	dispatcher := turn.control.Dispatcher
	dispatcher.Hooks = st.s.server.hooks
	dispatcher.HookChat = st.hooks.Chat
	dispatcher.Logger = st.s.opts.Logger
	dispatcher.Clock = clock
	dispatcher.Metrics = st.s.server.metrics
	dispatcher.Stages = st.s.server.stages
	// The bound tool gets the ID that upstream gives the bash call, so a
	// tool that keys its effect by tool call ID is the same on every retry.
	toolCallID := chattool.ToolCallID(st.input.ChatID, st.messageID, call.ID)
	dispatcher.ToolCallContext = func(ctx context.Context, _ fantasy.ToolCallContent) context.Context {
		return workspacesdk.WithToolCallID(ctx, toolCallID)
	}
	// Upstream gives no tool call ID to a call with an empty or repeated
	// provider ID. A file of such a call has no stable ID, so the call
	// stores none.
	_, keyed := workspacesdk.ToolCallIDFromContext(ctx)
	dispatcher.fileKeyMissing = !keyed
	if dispatcher.Env.Chat.ID == uuid.Nil {
		dispatcher.Env.Chat = st.prepared.Chat
	}
	journal, fence := st.s.forkCLIStepJournal(st.machine, st.input, st.prepared, st.attempt.number, st.messageID, call.ID, turn.control.Journal)
	content := fantasy.ToolCallContent{ToolCallID: call.ID, ToolName: forkCLIBashToolName, Input: call.Input}
	// held is the place a busy call took before it waits, so the calls
	// after it that must follow it do not overtake it. The claim or replay
	// that ends the wait runs in it. The dispatcher schedules on this
	// goroutine, so held needs no lock.
	var held *forkCLICoordinatorSlot
	schedule := func(tool fantasy.AgentTool, c fantasy.ToolCallContent, replayed bool) forkCLISlot {
		if held != nil {
			slot := held
			held = nil
			return slot
		}
		slot := st.coord.reserve(tool, c, replayed)
		link.release()
		return slot
	}
	// A held place that no claim or replay took ends with no result, so
	// the calls after it go on and no halting tool halts.
	defer func() {
		if held != nil {
			held.drop()
		}
	}()

	var out forkCLIOutcome
	var wall time.Duration
	for busy := 0; ; busy++ {
		fence.Reset()
		start := clock.Now()
		out = dispatcher.control(ctx, forkCLIControlCall{
			Shell:      turn.shell,
			Call:       content,
			Journal:    &journal,
			Publish:    st.attempt.publish,
			Schedule:   schedule,
			StepResult: true,
			ReplaySafe: st.s.server.forkCLIReplaySafe(st.prepared.Chat),
		})
		wall = clock.Since(start)
		if fenceErr := fence.Err(); fenceErr != nil {
			st.setFence(fenceErr)
			return canceled()
		}
		if out.claimed || ctx.Err() != nil || out.Result.Error == nil || out.Result.Error.Code != forkclitool.ErrorBusy {
			break
		}
		log := st.s.opts.Logger.Debug
		if busy == 0 {
			log = st.s.opts.Logger.Info
		}
		log(ctx, "literal call is held by another worker, waiting",
			slog.F("chat_id", st.input.ChatID), slog.F("tool_call_id", call.ID))
		// A call bound to another tool than the step decided keeps the
		// calls after it waiting instead.
		if held == nil && admitted.Entry.Tool != nil && admitted.Entry.ID == out.Result.ToolID {
			held = st.coord.place(admitted.Entry.Tool, fantasy.ToolCallContent{
				ToolCallID: out.Result.RequestID.String(),
				ToolName:   admitted.Entry.Name,
				Input:      string(admitted.Input),
			}, false)
			link.release()
		}
		if err := st.s.forkWaitCLIControl(ctx, forkCLIControlBusyWait(journal)); err != nil {
			return canceled()
		}
	}

	if out.Err != nil {
		st.coord.fail(out.Err)
	}
	if out.Billed != nil {
		chatloop.ForkBillCallSpan(ctx, *out.Billed)
	} else {
		chatloop.ForkUnbillCall(ctx)
	}
	hinted := forkCLIUncertainHint(out.Result)
	result := forkCLIReplayedToolResult(content, forkCLIControlStatus(hinted))
	if out.literal != nil {
		result = forkCLILiteralResult(content, *out.literal, hinted, wall)
	}
	report(forkCLIScriptReport{hookResults: out.HookResults, err: out.Err, skipPost: !out.claimed})
	var resp fantasy.ToolResponse
	switch r := result.Result.(type) {
	case fantasy.ToolResultOutputContentText:
		resp = fantasy.NewTextResponse(r.Text)
	case fantasy.ToolResultOutputContentError:
		resp = fantasy.NewTextErrorResponse(r.Error.Error())
	default:
		resp = fantasy.NewTextErrorResponse("the call returned no result")
	}
	return forkCLIBashWithRefs(ctx, st.chatFile, forkCLILiteralImageResponse(resp, out.media), out.Result.Attachments)
}
