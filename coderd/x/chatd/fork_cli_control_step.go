package chatd

import (
	"context"
	"errors"
	"time"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/x/chatd/chathooks"
	"github.com/coder/coder/v2/coderd/x/chatd/chatloop"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/coderd/x/chatd/forkclijournal"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

// forkCLIControlRuntime runs the server control actions of a turn. The
// dispatcher sees the turn's tools before the bash projection. The step
// fills the dispatcher's hooks, clock, logger and metrics, and the
// journal's store, owner, actor and key when they are unset.
type forkCLIControlRuntime struct {
	Dispatcher forkCLIDispatcher
	Journal    forkCLIJournalScope
}

// forkCLIControlUnsupported is the refusal of a server control action that
// bash cannot run yet, or "" when it can. A tool that ends the turn after
// it runs is one of them, unless it is a pause name, whose bash call ends
// the turn through forkDecideGenerationAction.
func forkCLIControlUnsupported(prepared turnEnvironment, name string) string {
	_, stopAfter := prepared.StopAfterTools[name]
	_, pause := forkCLIControlPauseNames[name]
	if stopAfter && !pause {
		return name + " cannot run from bash yet"
	}
	return ""
}

// forkExecuteCLIControl runs the one unanswered bash call of a step that
// the step's admission left for a server control action, and commits its
// result. handled is false when the step is not such a step, so
// executeLocalTools runs it as upstream does. A literal or bootstrap call
// is not a control action here: it runs inside the step beside its
// siblings, through forkCLIScriptStep.run. A control action that
// steppedControl admits runs here only when it is the step's one call.
//
// The bash pre tool use hooks ran when the step was committed. The call is
// decided again on the current tools and policy, without hooks. Then the
// dispatcher claims the call in the journal under the generation fence,
// runs the bound tool's hooks and the tool, and records the outcome. The
// bash post tool use hook runs once, after the record, only on the attempt
// that claimed the call. A retry on any worker finds the call in history
// with the same request ID and replays the record with no hook.
//
// The step commits nothing when the context ends or the fence moves, so an
// interrupt answers the call as upstream does. A call that another worker
// still holds is retried every lease renewal until that worker finishes or
// its lease expires.
func (s *taskStarter) forkExecuteCLIControl(
	ctx context.Context,
	machine *chatstate.ChatMachine,
	input chatWorkerTaskStartInput,
	prepared turnEnvironment,
	decision generationDecision,
) (bool, error) {
	turn := prepared.forkCLI
	if turn == nil || turn.control == nil || len(decision.localToolCalls) != 1 ||
		decision.localToolCalls[0].ToolName != forkCLIBashToolName || !forkCLITurnHasBash(prepared) ||
		turn.isScriptCall(decision.localToolCalls[0]) || turn.isLiteralCall(decision.localToolCalls[0]) ||
		turn.isDiscoveryCall(decision.localToolCalls[0]) {
		return false, nil
	}
	call := decision.localToolCalls[0]
	attempt, err := s.beginGenerationAttempt(ctx, machine, input)
	if err != nil {
		return true, xerrors.Errorf("beginGenerationAttempt: %w", err)
	}
	defer attempt.closeEpisode()

	ctx = forkToolRunContext(ctx, input, prepared, decision, attempt.number)
	hooks := forkCLIShellHooks{
		Hooks: s.server.hooks,
		Chat:  chathooks.ChatFor(prepared.Chat, input.hookTurnID()),
		Admit: turn.admit,
	}
	commit := func(result fantasy.ToolResultContent, hookResults []*chathooks.Result, billed *chatloop.BilledInterval, postErr error, asked []fantasy.Content) error {
		step := chatloop.PersistedStep{
			Content:             []fantasy.Content{result},
			ToolResultCreatedAt: map[string]time.Time{call.ToolCallID: s.opts.Clock.Now()},
		}
		if billed != nil {
			step.BatchRuntime = chatloop.BilledIntervalsDuration([]chatloop.BilledInterval{*billed})
			step.BatchBilledCalls = 1
		}
		messages, err := buildCommitStepMessages(buildCommitStepMessagesInput{
			modelConfigID:       prepared.ModelConfigID,
			step:                stepDataFromPersisted(step),
			toolNameToConfigID:  prepared.ToolNameToConfigID,
			logger:              s.opts.Logger,
			contentVersion:      chatprompt.CurrentContentVersion,
			reasoningProvenance: prepared.stepReasoningProvenance(),
		})
		if err == nil {
			messages, err = appendHookResultMessages(messages, hookResults, prepared.ModelConfigID)
		}
		if err != nil {
			return s.finishGenerationError(ctx, machine, input, err, requireGenerationAttempt(attempt.number))
		}
		return s.commitGenerationStep(ctx, machine, input, attempt.number, generationActionExecuteLocalTools, messages, generationCommitHooks{
			PostCommitError: postErr,
			AsyncQuestion:   s.lastAsyncQuestion(ctx, input, asked),
			RootQuestion:    s.server.forkRootQuestion(prepared.Chat, asked),
		})
	}

	refusal := ""
	shellInput, err := forkCLIDecodeShellInput([]byte(call.Input))
	if err != nil {
		refusal = "invalid input: " + err.Error()
	} else if err := hooks.admit(shellInput); err != nil {
		refusal = err.Error()
	} else if d := turn.snap.admitShell(turn.shell, shellInput); d.Kind != forkCLIForegroundRejected {
		refusal = forkCLIControlUnsupported(prepared, d.Entry.Name)
	}
	if refusal != "" {
		return true, commit(*forkCLIShellRefusal(call, refusal), nil, nil, nil, nil)
	}

	dispatcher := turn.control.Dispatcher
	dispatcher.Hooks = s.server.hooks
	dispatcher.HookChat = hooks.Chat
	dispatcher.Logger = s.opts.Logger
	dispatcher.Clock = s.opts.Clock
	dispatcher.Metrics = s.server.metrics
	dispatcher.Stages = s.server.stages
	// The bound tool gets the ID that upstream gives the bash call, so a
	// tool that keys its effect by tool call ID is the same on every retry.
	toolCallID := chattool.ToolCallID(input.ChatID, decision.toolCallMessageID, call.ToolCallID)
	dispatcher.ToolCallContext = func(ctx context.Context, _ fantasy.ToolCallContent) context.Context {
		return workspacesdk.WithToolCallID(ctx, toolCallID)
	}
	if dispatcher.Env.Chat.ID == uuid.Nil {
		dispatcher.Env.Chat = prepared.Chat
	}
	journal, fence := s.forkCLIStepJournal(machine, input, prepared, attempt.number, decision.toolCallMessageID, call.ToolCallID, turn.control.Journal)
	billing := &bufferToolBillingRecorder{
		allowedIndexes: []int{0},
		recordStart:    attempt.recordToolStart,
		recordComplete: attempt.recordToolCompletion,
	}

	var out forkCLIOutcome
	for busy := 0; ; busy++ {
		fence.Reset()
		out = dispatcher.control(ctx, forkCLIControlCall{
			Shell:      turn.shell,
			Call:       call,
			Journal:    &journal,
			Publish:    attempt.publish,
			Billing:    billing,
			ReplaySafe: s.server.forkCLIReplaySafe(prepared.Chat),
		})
		if fenceErr := fence.Err(); fenceErr != nil {
			return true, normalizeTaskTransitionError(fenceErr, "claim control action")
		}
		if ctx.Err() != nil {
			return true, errors.Join(errTaskExpectedExit, xerrors.Errorf("run control action: %w", ctx.Err()))
		}
		if out.claimed || out.Result.Error == nil || out.Result.Error.Code != forkclitool.ErrorBusy {
			break
		}
		log := s.opts.Logger.Debug
		if busy == 0 {
			log = s.opts.Logger.Info
		}
		log(ctx, "control action is held by another worker, waiting",
			slog.F("chat_id", input.ChatID), slog.F("tool_call_id", call.ToolCallID))
		if err := s.forkWaitCLIControl(ctx, forkCLIControlBusyWait(journal)); err != nil {
			return true, err
		}
	}

	result := forkCLIReplayedToolResult(call, forkCLIControlStatus(forkCLIUncertainHint(out.Result)))
	hookResults := out.HookResults
	postErr := out.Err
	// No bash pre hook saw a server-made ACP call, so no post hook does.
	if out.claimed && !isServerACPCall(call.ToolCallID) {
		post, err := hooks.Post(ctx, result)
		hookResults = append(hookResults, post...)
		switch {
		case postErr == nil:
			postErr = err
		case err != nil:
			s.opts.Logger.Warn(ctx, "bash post_tool_use hook dispatch failed after the control action failed the turn",
				slog.F("chat_id", input.ChatID), slog.Error(err))
		}
	}
	// The commit offers and stores the question that ask_user_question
	// asked, as its own result would. The answer names the request ID.
	var asked []fantasy.Content
	if out.Result.Status == forkclitool.CallCompleted && out.Result.ToolID == forkCLIControlPauseToolID(askUserQuestionToolName) {
		question := result
		question.ToolName = askUserQuestionToolName
		question.ToolCallID = out.Result.RequestID.String()
		asked = []fantasy.Content{question}
	}
	return true, commit(result, hookResults, out.Billed, postErr, asked)
}

// forkCLILifecycleTools are the workspace lifecycle tools. Each reads the
// chat's workspace before it acts, so a second call returns the workspace
// as it is and changes it only when it still needs to.
var forkCLILifecycleTools = map[string]struct{}{
	forkCLIControlPauseToolID("create_workspace"): {},
	forkCLIControlPauseToolID("start_workspace"):  {},
	forkCLIControlPauseToolID("stop_workspace"):   {},
}

// forkCLIUncertainHint tells the model what is safe after a call that may
// have run. A lifecycle call is safe to run again. A built-in tool that
// declares at_least_once repeats its effect when it runs again, so the model
// checks the effect first. Without the hint the model may ask the user, give
// up, or repeat an effect.
func forkCLIUncertainHint(result forkclitool.CallResult) forkclitool.CallResult {
	if result.Status != forkclitool.CallUncertain || result.Error == nil {
		return result
	}
	var hint string
	if _, ok := forkCLILifecycleTools[result.ToolID]; ok {
		hint = ". The workspace may have changed. It is safe to run the same command again: it reads the chat's workspace first, returns it as it is, and creates, starts or stops nothing that is already done"
	} else if forkCLIAtLeastOnce(result.ToolID) {
		hint = ". The command may have taken effect. Running it again repeats its effect, so check whether it took effect before you run it again"
	}
	if hint == "" {
		return result
	}
	hinted := *result.Error
	hinted.Message += hint
	result.Error = &hinted
	return result
}

// forkCLIAtLeastOnce reports whether toolID names a built-in tool that
// repeats its effect when it runs again. A built-in tool without a
// declaration counts as one.
func forkCLIAtLeastOnce(toolID string) bool {
	id, err := forkclitool.ParseToolID(toolID)
	if err != nil || id.Source != forkclitool.SourceBuiltin {
		return false
	}
	decl, ok := forkToolDeclarations[id.Name]
	return !ok || decl.replay == forkReplayAtLeastOnce
}

// forkCLIControlBusyWait is how long the step waits before it claims a busy
// call again: one renewal of the holder's lease. A holder that died frees
// the call within its lease, so the wait ends within a lease and a renewal.
func forkCLIControlBusyWait(journal forkCLIJournalScope) time.Duration {
	if journal.RenewEvery > 0 {
		return journal.RenewEvery
	}
	if journal.Lease > 0 {
		return journal.Lease / 3
	}
	return forkclijournal.DefaultLease / 3
}

func (s *taskStarter) forkWaitCLIControl(ctx context.Context, delay time.Duration) error {
	timer := s.opts.Clock.NewTimer(delay, "chatworker", "fork-cli-control-busy")
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return errors.Join(errTaskExpectedExit, xerrors.Errorf("wait for busy control action: %w", ctx.Err()))
	}
}
