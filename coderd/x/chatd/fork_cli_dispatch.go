package chatd

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/x/chatd/chathooks"
	"github.com/coder/coder/v2/coderd/x/chatd/chatloop"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/x/agenthooks"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/codersdk/x/forktoolcli"
	"github.com/coder/quartz"
)

// forkCLIAuthority is the trusted classification of a tool for calls from a
// bash script. The zero value refuses the call.
type forkCLIAuthority int

const (
	forkCLIAuthorityUnknown forkCLIAuthority = iota
	forkCLIAuthorityScript
	forkCLIAuthorityStandalone
)

// forkCLIToolIdentity is what a classifier sees of a tool. ServerConfigID is
// zero for tools without a server config, such as workspace MCP tools. ID is
// the catalog ID, which carries the name the source listed, and Schema the
// full input schema the source listed.
type forkCLIToolIdentity struct {
	ID             string
	Name           string
	Builtin        bool
	Source         forkCLISource
	ServerConfigID uuid.UUID
	Server         string
	Disposition    forkCLIDisposition
	Schema         json.RawMessage
	Info           fantasy.ToolInfo
}

// forkCLIShellToolNames are never reachable from a script, so a script cannot
// start another shell or rediscover tools.
var forkCLIShellToolNames = map[string]bool{
	chattool.ExecuteToolName: true,
	"bash":                   true,
	chattool.FindToolsName:   true,
}

// forkCLIDispatcher runs one script tool call through the admission, hook
// and execution steps of a model tool call. Dispatch has no caller yet.
// control runs a server control action through the same steps, for the
// server control step.
type forkCLIDispatcher struct {
	Env turnEnvironment
	// MCPSources names the source of inline and internal MCP server IDs, as
	// for buildForkCLICatalog.
	MCPSources map[uuid.UUID]forkCLISource
	// Scope is the bash call a grant must name.
	Scope    forkCLIGrantScope
	Hooks    *chathooks.Trigger
	HookChat chathooks.Chat
	// Classify is read on every call, so a policy change between discovery
	// and invocation applies. It can only narrow the catalog disposition.
	// Nil refuses every tool.
	Classify        func(forkCLIToolIdentity) forkCLIAuthority
	ToolCallContext func(context.Context, fantasy.ToolCallContent) context.Context
	Stages          *chatloop.StageTracer
	Logger          slog.Logger
	Metrics         *chatloop.Metrics
	Clock           quartz.Clock

	// fileKeyMissing is set when the model call that runs this dispatcher
	// has no stable tool call ID, so its tools store no file.
	fileKeyMissing bool

	// schemaWarned is shared by every copy of the dispatcher, so a tool
	// whose schema does not encode is logged once. A nil one logs every
	// snapshot.
	schemaWarned *forkCLISchemaWarnings
}

// forkCLIInvocation is one call of a script. The tool is named only by its
// catalog ID, so the call binds to the tool that ID names in the current
// catalog and never to whichever tool carries a display name.
type forkCLIInvocation struct {
	RequestID uuid.UUID
	ToolID    string
	Input     json.RawMessage
	// NoAttach is the call's --no-attach: the files the tool stores are
	// saved to the chat and not shown to the model.
	NoAttach bool
	// Files bounds the files that the calls of one bash call store. It is
	// nil for a call with no bound.
	Files *forkCLIFileSlots
}

type forkCLIOutcome struct {
	Result forkclitool.CallResult
	// HookResults are the pre and post tool use results in dispatch order,
	// for the model-only transcript rows the caller writes.
	HookResults []*chathooks.Result
	// Billed is the runtime of the call, nil when it did not run or the
	// tool is not billed.
	Billed *chatloop.BilledInterval
	// Err fails the turn, as a hook dispatch failure does for a model call.
	Err error
	// claimed is set when this attempt claimed the call in the journal, so
	// its hooks ran or may have run. A replay, a lost call, a busy call and
	// a call refused before its claim leave it unset.
	claimed bool
	// literal is set for a literal server call, with the output format of
	// its command, so the bash result is the one `coder tool` prints.
	literal *forktoolcli.Output
	// userResult is the user-only result of the tool, for the journal row
	// and the UI. It never goes into Result, so no wire frame, CLI output,
	// model prompt, log or hook payload carries it.
	userResult json.RawMessage
	// touchedPaths are the paths a started call of a built-in file tool
	// read, wrote or edited, from the input it ran with after its pre tool
	// use hooks, in the form touchedFilePaths reads from a model call's
	// transcript row. They are server-only evidence for a later turn's
	// scoped rules. A journaled call also records them on its journal row
	// before it runs, for #729 to read. This field is never serialized,
	// logged or prompted, though the same strings can appear in the call's
	// input, hooks or output.
	touchedPaths []string
	// media is the image the tool returned, for a literal server call to
	// show to the model. It is never serialized or journaled, so a replay
	// has none.
	media *forkCLIImage
}

// Dispatch runs one call under grant, which the server issued for the bash
// call of d.Scope.
func (d *forkCLIDispatcher) Dispatch(ctx context.Context, grant forkclitool.Grant, inv forkCLIInvocation) forkCLIOutcome {
	return d.dispatch(ctx, grant, inv, nil, nil)
}

// forkCLISlot is the place of an authorized call among the calls of one
// script, held until the call settles.
type forkCLISlot interface {
	// admit waits for the calls this call must follow. call carries the
	// input the pre tool use hooks left.
	admit(ctx context.Context, call fantasy.ToolCallContent) (forkCLIAdmission, *forkclitool.Error)
	// settle frees the slot once the call, including its post tool use
	// hooks, has ended. turnErr is the error that fails the turn, if any,
	// and is recorded before any call that waits for this one is admitted.
	// Only the first settle counts.
	settle(result fantasy.ToolResultContent, turnErr error)
}

// forkCLIAdmission says how an admitted call runs. ctx runs the call. When
// halted is set the call does not run and halted is its result.
type forkCLIAdmission struct {
	ctx    context.Context
	halted *fantasy.ToolResultContent
}

// forkCLIScheduler reserves a slot for an authorized call before its pre
// tool use hooks run, so calls keep the order in which they arrived. replayed
// is set for a journal replay, which takes a slot only to settle the recorded
// outcome, and gets a free slot when the request ID already has one.
type forkCLIScheduler func(tool fantasy.AgentTool, call fantasy.ToolCallContent, replayed bool) forkCLISlot

type forkCLIFreeSlot struct{}

func (forkCLIFreeSlot) admit(ctx context.Context, _ fantasy.ToolCallContent) (forkCLIAdmission, *forkclitool.Error) {
	return forkCLIAdmission{ctx: ctx}, nil
}

func (forkCLIFreeSlot) settle(fantasy.ToolResultContent, error) {}

const forkCLITurnFailedMessage = "the call failed the turn; its effects may already have happened"

// errForkCLIReplayedTurnFailure fails the turn of a replayed call that failed
// the turn when it ran. The journal keeps no more of the original error.
var errForkCLIReplayedTurnFailure = xerrors.New("a script tool call failed the turn when it ran")

func forkCLIFailedTurn(result forkclitool.CallResult) bool {
	return result.Status == forkclitool.CallError && result.Error != nil && result.Error.Code == forkclitool.ErrorTurnFailed
}

// dispatch runs one call. The grant, the catalog digest and the binding are
// checked before the journal is read, so a call that fails them neither
// claims a request ID nor reads what the journal holds for it. With a
// journal, the call is claimed after it is authorized and before its hooks
// run, and its outcome is recorded when it returns.
func (d *forkCLIDispatcher) dispatch(ctx context.Context, grant forkclitool.Grant, inv forkCLIInvocation, schedule forkCLIScheduler, journal *forkCLIJournalScope) forkCLIOutcome {
	result := forkclitool.CallResult{
		Version:   forkclitool.Version,
		RequestID: inv.RequestID,
		ToolID:    inv.ToolID,
	}
	fail := func(status forkclitool.CallStatus, code forkclitool.ErrorCode, message string) forkCLIOutcome {
		result.Status = status
		result.Error = forkclitool.NewError(code, message)
		return forkCLIOutcome{Result: result}
	}
	refuse := func(refusal *forkclitool.Error) forkCLIOutcome {
		result.Status = forkclitool.CallError
		result.Error = refusal
		return forkCLIOutcome{Result: result}
	}
	if inv.RequestID == uuid.Nil {
		return fail(forkclitool.CallError, forkclitool.ErrorInvalidInput, "the call has no request ID")
	}
	if refusal := d.checkGrant(grant); refusal != nil {
		return refuse(refusal)
	}
	snap, err := d.snapshot()
	if err != nil {
		d.Logger.Warn(ctx, "read script tool catalog", slog.Error(err))
		return fail(forkclitool.CallError, forkclitool.ErrorInternal, "the tool catalog could not be read")
	}
	// Any listed change of tools or policy since the grant was issued
	// expires it, even when the change does not touch this tool.
	if grant.PolicyDigest != snap.digest {
		return fail(forkclitool.CallError, forkclitool.ErrorGrantExpired, "the tools or policy of the chat changed since the grant was issued")
	}
	index, refusal := snap.bind(inv.ToolID)
	if refusal != nil {
		return refuse(refusal)
	}
	entry := snap.catalog.Entries[index]
	// The policy decision of the snapshot applies on every call, a replay
	// included, whatever the grant covered.
	if refusal := snap.refusals[index]; refusal != nil {
		result.Status = forkclitool.CallError
		result.Error = refusal
		if journal != nil {
			// A journaled refusal reads as the denial it is recorded as, so
			// a replay of it is the same result. It is always this fresh
			// refusal, never what the journal holds for the request ID.
			result.Status = forkclitool.CallDenied
			journal.deny(ctx, inv, refusal)
		}
		return forkCLIOutcome{Result: result}
	}
	return d.run(ctx, snap, entry, inv, schedule, journal, forkCLIRunOptions{})
}

// forkCLIRunOptions are what the server control path adds to a run. The
// zero value is a script call's run.
type forkCLIRunOptions struct {
	// Publish receives the parts the tool streams. Nil publishes nothing.
	Publish func(codersdk.ChatMessageRole, codersdk.ChatMessagePart)
	// Billing receives the start and completion of the run under
	// BillingIndex, beside the run's own recorder. Nil records nothing else.
	Billing      chatloop.ToolBillingRecorder
	BillingIndex int
}

// run is the part of a call that follows its authorization: the journal
// claim, the pre tool use hooks under the bound tool's name, the run, the
// post tool use hooks and the record of the outcome. The caller has bound
// inv to entry in snap and checked that policy lets it run.
func (d *forkCLIDispatcher) run(ctx context.Context, snap *forkCLISnapshot, entry forkCLICatalogEntry, inv forkCLIInvocation, schedule forkCLIScheduler, journal *forkCLIJournalScope, opts forkCLIRunOptions) (out forkCLIOutcome) {
	result := forkclitool.CallResult{
		Version:   forkclitool.Version,
		RequestID: inv.RequestID,
		ToolID:    inv.ToolID,
	}
	fail := func(status forkclitool.CallStatus, code forkclitool.ErrorCode, message string) forkCLIOutcome {
		result.Status = status
		result.Error = forkclitool.NewError(code, message)
		return forkCLIOutcome{Result: result, claimed: out.claimed}
	}
	tool := entry.Tool
	// ctxEnded is set when the call ends because its context ended, before
	// it started or while it ran.
	var ctxEnded bool
	var claimed *forkCLIJournalClaim
	if journal != nil {
		claim, final, dispatched := journal.begin(ctx, inv)
		if final != nil {
			out = forkCLIOutcome{Result: *final}
			// A replay of a call that failed the turn fails it again, so no
			// later call of the script runs.
			if forkCLIFailedTurn(*final) {
				out.Err = errForkCLIReplayedTurnFailure
			}
			if dispatched && schedule != nil {
				forkCLIRestoreSlot(ctx, d.Logger, schedule, tool, entry.Name, inv, out)
			}
			return out
		}
		ctx = claim.ctx
		out.claimed = true
		claimed = claim
		// Registered before the slot settles, so it runs after. A replay
		// safe call that stopped because its task reruns stays open, so the
		// rerun runs it again.
		defer func() {
			if ctxEnded && claim.releasable() {
				claim.release()
				return
			}
			out.Result = claim.finish(out.Result, out.userResult)
		}()
	}
	// A call that failed the turn reads the same on every attempt and keeps
	// none of the raw error, which may hold hook output.
	defer func() {
		if out.Err != nil {
			out.Result = forkCLIJournalResult(inv, forkclitool.CallError, forkclitool.NewError(forkclitool.ErrorTurnFailed, forkCLITurnFailedMessage))
			out.userResult = nil
			out.media = nil
		}
	}()

	call := fantasy.ToolCallContent{
		ToolCallID: inv.RequestID.String(),
		ToolName:   entry.Name,
		Input:      string(inv.Input),
	}
	var slot forkCLISlot = forkCLIFreeSlot{}
	if schedule != nil {
		slot = schedule(tool, call, false)
	}
	// The slot settles when the call returns, after its post tool use hooks,
	// so a call that waits for this one starts only after it has fully ended
	// and any turn failure it caused is recorded. A call that ends without a
	// tool result settles with an error, so later calls of a halting tool
	// stop, as they do after a rejected call in a model step.
	settled := fantasy.ToolResultContent{
		ToolCallID: call.ToolCallID,
		ToolName:   call.ToolName,
		Result:     fantasy.ToolResultOutputContentError{Error: xerrors.New("the call did not run")},
	}
	defer func() { slot.settle(settled, out.Err) }()

	if _, _, rejected := partitionInvalidToolCalls(snap.env, []fantasy.ToolCallContent{call}); len(rejected) > 0 {
		text := forkCLIResultText(rejected[0].Result)
		if json.Valid(inv.Input) {
			text = forkSchemaErrorText(snap.env, entry.Name, inv.Input)
		}
		return fail(forkclitool.CallError, forkclitool.ErrorInvalidInput, text)
	}

	canceled := func() forkCLIOutcome {
		ctxEnded = true
		return fail(forkclitool.CallCanceled, forkclitool.ErrorCanceled, "the call was canceled before it started")
	}
	if ctx.Err() != nil {
		return canceled()
	}
	preflight, err := d.Hooks.PreflightPendingToolCalls(ctx, d.HookChat, []fantasy.ToolCallContent{call})
	// A hook that fails because the caller gave up is a cancellation, not a
	// hook dispatch failure that fails the turn.
	if err != nil && ctx.Err() != nil {
		return canceled()
	}
	if err != nil {
		out.Err = chathooks.GenerationDispatchError(agenthooks.EventPreToolUse, err)
		return out
	}
	if len(preflight.Denied) > 0 {
		out = fail(forkclitool.CallDenied, forkclitool.ErrorDenied, forkCLIResultText(preflight.Denied[0].Result))
		out.HookResults = preflight.Results
		return out
	}
	if err := validateOverriddenToolInputs(snap.env, preflight); err != nil {
		out.HookResults = preflight.Results
		out.Err = chathooks.GenerationDispatchError(agenthooks.EventPreToolUse, err)
		return out
	}
	out.HookResults = preflight.Results
	call = preflight.Allowed[0]

	admission, refusal := slot.admit(ctx, call)
	if refusal != nil {
		status := forkclitool.CallError
		if refusal.Code == forkclitool.ErrorCanceled {
			status = forkclitool.CallCanceled
			ctxEnded = true
		}
		refused := fail(status, refusal.Code, refusal.Message)
		refused.HookResults = out.HookResults
		return refused
	}
	var content []fantasy.Content
	media := &forkCLIMedia{requestID: inv.RequestID, noAttach: inv.NoAttach, files: inv.Files, keyMissing: d.fileKeyMissing}
	if admission.halted != nil {
		content = []fantasy.Content{*admission.halted}
	} else {
		paths := forkCLITouchedFilePaths(entry, call.Input)
		_, rewritten := preflight.Overrides[call.ToolCallID]
		// What the call runs with is durable before it runs, so a lost run
		// still says what it may have run with. A call that no hook rewrote
		// and that touches no file writes nothing more.
		if claimed != nil && (rewritten || len(paths) > 0) {
			if err := claimed.recordAdmission(admission.ctx, string(agenthooks.EventPreToolUse), json.RawMessage(call.Input), rewritten, paths); err != nil {
				if admission.ctx.Err() != nil {
					stopped := canceled()
					stopped.HookResults = out.HookResults
					return stopped
				}
				d.Logger.Warn(ctx, "record script tool call admission", slog.F("request_id", inv.RequestID), slog.Error(err))
				failed := fail(forkclitool.CallError, forkclitool.ErrorInternal, "the effective input of the call could not be recorded")
				failed.HookResults = out.HookResults
				return failed
			}
		}
		run := d.execute(withForkCLIMedia(admission.ctx, media), snap.env, tool, call, opts)
		out.Billed = run.billed
		if run.started {
			out.touchedPaths = paths
		}
		if run.err != nil {
			if run.started {
				ctxEnded = true
				out.Result = result
				out.Result.Status = forkclitool.CallUncertain
				out.Result.Error = forkclitool.NewError(forkclitool.ErrorUncertain, "the call was canceled after it started")
				out.Result.Attachments = media.attachments()
				return out
			}
			stopped := canceled()
			stopped.HookResults = out.HookResults
			return stopped
		}
		settled = forkCLIToolResult(call, run.content)
		content = run.content
	}
	if hookErr := chathooks.DispatchFailureFromResults(content); hookErr != nil {
		out.Err = chathooks.GenerationDispatchError(agenthooks.EventUserPromptSubmit, hookErr)
	}
	postCtx, cancelPost := forkCLIPostHookContext(ctx)
	defer cancelPost()
	postResults, postErr := d.Hooks.PostToolUseResults(postCtx, d.HookChat, content)
	out.HookResults = append(out.HookResults, postResults...)
	// A post tool use hook that a turn interrupt cut is not a hook failure:
	// the tool ran, so the call keeps its outcome.
	if postErr != nil && postCtx.Err() == nil && out.Err == nil {
		out.Err = chathooks.GenerationDispatchError(agenthooks.EventPostToolUse, postErr)
	}
	out.Result = forkCLICallResult(result, content)
	out.Result.Attachments = media.attachments()
	out.userResult = d.forkCLIUserResult(ctx, inv, content)
	out.media = forkCLIImageMedia(content)
	return out
}

// forkCLIHookScopeKey holds the context that bounds the post tool use hooks
// of a script's calls: the script's own context, which ends on a turn
// interrupt, a shutdown or a lost fence, but not when the bash call ends.
type forkCLIHookScopeKey struct{}

// forkCLIPostHookContext returns the context of the post tool use hooks of
// a call that ran. A script cancel, a call timeout or the end of the bash
// call cancels the call but not its post tool use hooks, which the hook
// dispatcher bounds by its own timeout. They end only with the hook scope
// of ctx, or with ctx when it carries none.
func forkCLIPostHookContext(ctx context.Context) (context.Context, context.CancelFunc) {
	scope, ok := ctx.Value(forkCLIHookScopeKey{}).(context.Context)
	if !ok {
		scope = ctx
	}
	postCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(scope, cancel)
	return postCtx, func() {
		stop()
		cancel()
	}
}

// forkCLIRestoreSlot settles the recorded outcome of a replayed call in a
// slot of its own, so the script's calls see it as a model step would: a
// failure halts a halting tool and the result joins the prior results of its
// order key. Nothing runs, so no hook fires and nothing is billed. The
// recorded outcome is returned whether or not the slot admits it. A recorded
// turn failure settles without waiting for admission, so the turn fails at
// once, as a live hook failure does, and the slot still frees only after the
// calls it follows. name is the model-facing name of the catalog entry the
// call binds to.
func forkCLIRestoreSlot(ctx context.Context, logger slog.Logger, schedule forkCLIScheduler, tool fantasy.AgentTool, name string, inv forkCLIInvocation, out forkCLIOutcome) {
	call := fantasy.ToolCallContent{
		ToolCallID: inv.RequestID.String(),
		ToolName:   name,
		Input:      string(inv.Input),
	}
	slot := schedule(tool, call, true)
	if out.Err == nil {
		if _, refusal := slot.admit(ctx, call); refusal != nil {
			logger.Debug(ctx, "a replayed script tool call settled without admission", slog.F("code", refusal.Code))
		}
	}
	slot.settle(forkCLIReplayedToolResult(call, out.Result), out.Err)
}

// forkCLIReplayedToolResult is the tool result a recorded outcome settles
// with. Only a completed call settles text; every other outcome settles an
// error, as it does when the call runs. A purged outcome holds only the fixed
// text the journal left.
func forkCLIReplayedToolResult(call fantasy.ToolCallContent, result forkclitool.CallResult) fantasy.ToolResultContent {
	settled := fantasy.ToolResultContent{ToolCallID: call.ToolCallID, ToolName: call.ToolName}
	if result.Status == forkclitool.CallCompleted {
		var text strings.Builder
		for _, content := range result.Content {
			text.WriteString(content.Text)
		}
		settled.Result = fantasy.ToolResultOutputContentText{Text: text.String()}
		return settled
	}
	message := "the call failed"
	if result.Error != nil && result.Error.Message != "" {
		message = result.Error.Message
	}
	settled.Result = fantasy.ToolResultOutputContentError{Error: xerrors.New(message)}
	return settled
}

type forkCLIExecution struct {
	content []fantasy.Content
	billed  *chatloop.BilledInterval
	started bool
	err     error
}

func (d *forkCLIDispatcher) execute(ctx context.Context, env turnEnvironment, tool fantasy.AgentTool, call fantasy.ToolCallContent, opts forkCLIRunOptions) forkCLIExecution {
	clock := d.Clock
	if clock == nil {
		clock = quartz.NewReal()
	}
	recorder := &forkCLIBillingRecorder{tee: opts.Billing, teeIndex: opts.BillingIndex}
	step, err := chatloop.ExecuteLocalTools(ctx, chatloop.ExecuteLocalToolsOptions{
		Tools:              []fantasy.AgentTool{tool},
		AllowInactiveTools: map[string]bool{call.ToolName: true},
		ToolCalls:          []fantasy.ToolCallContent{call},
		BuiltinToolNames:   env.BuiltinToolNames,
		ModelProvider:      env.modelProvider(),
		ModelName:          env.modelName(),
		ContextLimit:       env.ContextLimitFallback,
		UnbilledToolNames:  unbilledSubagentToolNames,
		BillingRecorder:    recorder,
		ToolCallContext:    d.ToolCallContext,
		PublishMessagePart: opts.Publish,
		Stages:             d.Stages,
		StageModel:         env.StageModel,
		Logger:             d.Logger,
		Metrics:            d.Metrics,
		Clock:              clock,
	})
	if err != nil {
		if recorder.started() {
			return forkCLIExecution{billed: recorder.interval(), started: true, err: err}
		}
		return forkCLIExecution{err: err}
	}
	run := forkCLIExecution{content: step.Content, started: true}
	if step.BatchBilledCalls > 0 {
		run.billed = recorder.interval()
	}
	return run
}

func forkCLIToolResult(call fantasy.ToolCallContent, content []fantasy.Content) fantasy.ToolResultContent {
	for _, block := range content {
		if toolResult, ok := fantasy.AsContentType[fantasy.ToolResultContent](block); ok {
			return toolResult
		}
	}
	return fantasy.ToolResultContent{
		ToolCallID: call.ToolCallID,
		ToolName:   call.ToolName,
		Result:     fantasy.ToolResultOutputContentError{Error: xerrors.New("the tool returned no result")},
	}
}

func forkCLIStandaloneError(name string) *forkclitool.Error {
	return forkclitool.NewError(forkclitool.ErrorStandalone, name+" must be called on its own, not from a script")
}

// forkCLICallResult keeps only what the model would read. Client metadata,
// attachments and provider metadata are UI or provider payloads and stay
// out of script output.
func forkCLICallResult(result forkclitool.CallResult, content []fantasy.Content) forkclitool.CallResult {
	result.Status = forkclitool.CallError
	result.Error = forkclitool.NewError(forkclitool.ErrorInternal, "the tool returned no result")
	for _, block := range content {
		toolResult, ok := fantasy.AsContentType[fantasy.ToolResultContent](block)
		if !ok {
			continue
		}
		result.Error = nil
		switch output := toolResult.Result.(type) {
		case fantasy.ToolResultOutputContentText:
			result.Status = forkclitool.CallCompleted
			result.Content = []forkclitool.Content{{Type: "text", Text: output.Text}}
		case fantasy.ToolResultOutputContentMedia:
			result.Status = forkclitool.CallCompleted
			if output.Text != "" {
				result.Content = []forkclitool.Content{{Type: "text", Text: output.Text}}
			}
			result.Notices = []string{forkCLIScriptMediaNotice(output.MediaType)}
		default:
			result.Status = forkclitool.CallError
			result.Error = forkclitool.NewError(forkclitool.ErrorToolFailed, forkCLIResultText(toolResult.Result))
		}
		return result
	}
	return result
}

func forkCLIResultText(output fantasy.ToolResultOutputContent) string {
	switch output := output.(type) {
	case fantasy.ToolResultOutputContentText:
		return output.Text
	case fantasy.ToolResultOutputContentError:
		if output.Error != nil {
			return output.Error.Error()
		}
	}
	return "the tool call failed"
}

func (p turnEnvironment) modelProvider() string {
	if !p.Model.Valid() {
		return ""
	}
	return p.Model.Provider()
}

func (p turnEnvironment) modelName() string {
	if !p.Model.Valid() {
		return ""
	}
	return p.Model.ModelID()
}

// forkCLIBillingRecorder keeps the interval of one run. tee, when set, also
// gets each record under teeIndex, the place of the call that runs it.
type forkCLIBillingRecorder struct {
	mu       sync.Mutex
	start    time.Time
	end      time.Time
	tee      chatloop.ToolBillingRecorder
	teeIndex int
}

func (r *forkCLIBillingRecorder) RecordStart(_ int, startedAt time.Time) {
	r.mu.Lock()
	r.start = startedAt
	r.mu.Unlock()
	if r.tee != nil {
		r.tee.RecordStart(r.teeIndex, startedAt)
	}
}

func (r *forkCLIBillingRecorder) RecordComplete(_ int, completedAt time.Time) {
	r.mu.Lock()
	r.end = completedAt
	r.mu.Unlock()
	if r.tee != nil {
		r.tee.RecordComplete(r.teeIndex, completedAt)
	}
}

func (r *forkCLIBillingRecorder) started() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return !r.start.IsZero()
}

func (r *forkCLIBillingRecorder) interval() *chatloop.BilledInterval {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.start.IsZero() || r.end.IsZero() {
		return nil
	}
	return &chatloop.BilledInterval{Start: r.start, End: r.end}
}
