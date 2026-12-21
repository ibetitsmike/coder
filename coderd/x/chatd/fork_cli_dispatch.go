package chatd

import (
	"context"
	"encoding/json"
	"slices"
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
	"github.com/coder/coder/v2/coderd/x/chatd/mcpclient"
	"github.com/coder/coder/v2/codersdk/x/agenthooks"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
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
// zero for tools without a server config, such as workspace MCP tools.
type forkCLIToolIdentity struct {
	Name           string
	Builtin        bool
	ServerConfigID uuid.UUID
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
// and execution steps of a model tool call. It has no caller yet.
type forkCLIDispatcher struct {
	Env      turnEnvironment
	Hooks    *chathooks.Trigger
	HookChat chathooks.Chat
	// Classify is read on every call, so a policy change between discovery
	// and invocation applies. Nil refuses every tool.
	Classify        func(forkCLIToolIdentity) forkCLIAuthority
	ToolCallContext func(context.Context, fantasy.ToolCallContent) context.Context
	Stages          *chatloop.StageTracer
	Logger          slog.Logger
	Metrics         *chatloop.Metrics
	Clock           quartz.Clock
}

type forkCLIInvocation struct {
	RequestID uuid.UUID
	ToolID    string
	ToolName  string
	Input     json.RawMessage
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
}

func (d *forkCLIDispatcher) Dispatch(ctx context.Context, inv forkCLIInvocation) forkCLIOutcome {
	return d.dispatch(ctx, inv, nil, nil)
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

// dispatch runs one call. With a journal, the call is claimed after it is
// authorized and before its hooks run, and its outcome is recorded when it
// returns.
func (d *forkCLIDispatcher) dispatch(ctx context.Context, inv forkCLIInvocation, schedule forkCLIScheduler, journal *forkCLIJournalScope) (out forkCLIOutcome) {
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
	if inv.RequestID == uuid.Nil {
		return fail(forkclitool.CallError, forkclitool.ErrorInvalidInput, "the call has no request ID")
	}
	tool, refusal := d.authorize(inv.ToolName)
	if refusal != nil {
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
				forkCLIRestoreSlot(ctx, d.Logger, schedule, tool, inv, out)
			}
			return out
		}
		ctx = claim.ctx
		// Registered before the slot settles, so it runs after.
		defer func() { out.Result = claim.finish(out.Result) }()
	}
	// A call that failed the turn reads the same on every attempt and keeps
	// none of the raw error, which may hold hook output.
	defer func() {
		if out.Err != nil {
			out.Result = forkCLIJournalResult(inv, forkclitool.CallError, forkclitool.NewError(forkclitool.ErrorTurnFailed, forkCLITurnFailedMessage))
		}
	}()

	call := fantasy.ToolCallContent{
		ToolCallID: inv.RequestID.String(),
		ToolName:   inv.ToolName,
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

	if _, _, rejected := partitionInvalidToolCalls(d.Env, []fantasy.ToolCallContent{call}); len(rejected) > 0 {
		return fail(forkclitool.CallError, forkclitool.ErrorInvalidInput, forkCLIResultText(rejected[0].Result))
	}

	canceled := func() forkCLIOutcome {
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
	if err := validateOverriddenToolInputs(d.Env, preflight); err != nil {
		out.HookResults = preflight.Results
		out.Err = err
		return out
	}
	out.HookResults = preflight.Results
	call = preflight.Allowed[0]

	admission, refusal := slot.admit(ctx, call)
	if refusal != nil {
		status := forkclitool.CallError
		if refusal.Code == forkclitool.ErrorCanceled {
			status = forkclitool.CallCanceled
		}
		refused := fail(status, refusal.Code, refusal.Message)
		refused.HookResults = out.HookResults
		return refused
	}
	var content []fantasy.Content
	if admission.halted != nil {
		content = []fantasy.Content{*admission.halted}
	} else {
		run := d.execute(admission.ctx, tool, call)
		out.Billed = run.billed
		if run.err != nil {
			if run.started {
				out.Result = result
				out.Result.Status = forkclitool.CallUncertain
				out.Result.Error = forkclitool.NewError(forkclitool.ErrorUncertain, "the call was canceled after it started")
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
	postResults, postErr := d.Hooks.PostToolUseResults(ctx, d.HookChat, content)
	out.HookResults = append(out.HookResults, postResults...)
	if postErr != nil && out.Err == nil {
		out.Err = chathooks.GenerationDispatchError(agenthooks.EventPostToolUse, postErr)
	}
	out.Result = forkCLICallResult(result, content)
	return out
}

// forkCLIRestoreSlot settles the recorded outcome of a replayed call in a
// slot of its own, so the script's calls see it as a model step would: a
// failure halts a halting tool and the result joins the prior results of its
// order key. Nothing runs, so no hook fires and nothing is billed. The
// recorded outcome is returned whether or not the slot admits it. A recorded
// turn failure settles without waiting for admission, so the turn fails at
// once, as a live hook failure does, and the slot still frees only after the
// calls it follows.
func forkCLIRestoreSlot(ctx context.Context, logger slog.Logger, schedule forkCLIScheduler, tool fantasy.AgentTool, inv forkCLIInvocation, out forkCLIOutcome) {
	call := fantasy.ToolCallContent{
		ToolCallID: inv.RequestID.String(),
		ToolName:   inv.ToolName,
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

func (d *forkCLIDispatcher) execute(ctx context.Context, tool fantasy.AgentTool, call fantasy.ToolCallContent) forkCLIExecution {
	clock := d.Clock
	if clock == nil {
		clock = quartz.NewReal()
	}
	recorder := &forkCLIBillingRecorder{}
	step, err := chatloop.ExecuteLocalTools(ctx, chatloop.ExecuteLocalToolsOptions{
		Tools:              []fantasy.AgentTool{tool},
		AllowInactiveTools: map[string]bool{call.ToolName: true},
		ToolCalls:          []fantasy.ToolCallContent{call},
		BuiltinToolNames:   d.Env.BuiltinToolNames,
		ModelProvider:      d.Env.modelProvider(),
		ModelName:          d.Env.modelName(),
		ContextLimit:       d.Env.ContextLimitFallback,
		UnbilledToolNames:  unbilledSubagentToolNames,
		BillingRecorder:    recorder,
		ToolCallContext:    d.ToolCallContext,
		Stages:             d.Stages,
		StageModel:         d.Env.StageModel,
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

// authorize resolves the tool and refuses it unless the classifier allows
// scripts to call it. Hard limits apply before the classifier, so no
// classification can reach a client handler, a provider tool, another shell
// or a tool that must stay the sole foreground call. A name that more than
// one tool carries is refused, so the call never binds to a handler other
// than the one that was classified.
func (d *forkCLIDispatcher) authorize(name string) (fantasy.AgentTool, *forkclitool.Error) {
	unavailable := forkclitool.NewError(forkclitool.ErrorUnavailable, name+" cannot be called from a script")
	for _, provider := range d.Env.ProviderTools {
		if provider.Runner != nil && provider.Runner.Info().Name == name {
			return nil, unavailable
		}
	}
	var tool fantasy.AgentTool
	for _, candidate := range d.Env.Tools {
		if candidate.Info().Name != name {
			continue
		}
		if tool != nil {
			return nil, forkclitool.NewError(forkclitool.ErrorUnavailable, "more than one tool is named "+name)
		}
		tool = candidate
	}
	active := len(d.Env.ActiveTools) == 0 || slices.Contains(d.Env.ActiveTools, name) || d.Env.AllowInactiveTools[name]
	if tool == nil || !active {
		return nil, forkclitool.NewError(forkclitool.ErrorUnknownTool, "no tool named "+name+" is available in this chat")
	}
	if d.Env.DynamicToolNames[name] || forkCLIShellToolNames[name] {
		return nil, unavailable
	}
	builtin := d.Env.BuiltinToolNames[name]
	_, stopAfter := d.Env.StopAfterTools[name]
	if builtin && (stopAfter || d.Env.ExclusiveToolNames[name] || unbilledSubagentToolNames[name]) {
		return nil, forkCLIStandaloneError(name)
	}
	identity := forkCLIToolIdentity{Name: name, Builtin: builtin, Info: tool.Info()}
	if mcp, ok := tool.(mcpclient.MCPToolIdentifier); ok {
		identity.ServerConfigID = mcp.MCPServerConfigID()
	}
	authority := forkCLIAuthorityUnknown
	if d.Classify != nil {
		authority = d.Classify(identity)
	}
	switch {
	case authority == forkCLIAuthorityScript:
		return tool, nil
	case authority == forkCLIAuthorityStandalone && builtin:
		return nil, forkCLIStandaloneError(name)
	default:
		return nil, unavailable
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
			result.Notices = []string{"the tool returned " + output.MediaType + " media, which scripts do not receive"}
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

type forkCLIBillingRecorder struct {
	mu    sync.Mutex
	start time.Time
	end   time.Time
}

func (r *forkCLIBillingRecorder) RecordStart(_ int, startedAt time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.start = startedAt
}

func (r *forkCLIBillingRecorder) RecordComplete(_ int, completedAt time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.end = completedAt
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
