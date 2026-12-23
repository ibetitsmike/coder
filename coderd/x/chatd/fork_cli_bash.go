package chatd

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"time"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chathooks"
	"github.com/coder/coder/v2/coderd/x/chatd/chatloop"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

const (
	// forkCLIScriptTTLSlack is how long tool access may outlast the
	// foreground threshold of a bash call. Close ends access first when
	// the call returns.
	forkCLIScriptTTLSlack = 10 * time.Second
	// forkCLIScriptStartAttempts bounds the starts of one bash call. Every
	// attempt carries the same tool call ID, so the agent starts the
	// process at most once and a repeat finds the first start.
	forkCLIScriptStartAttempts = 3
	// forkCLIScriptKillTimeout bounds the kill of a process whose script
	// failed the turn.
	forkCLIScriptKillTimeout = 10 * time.Second
	// forkCLIScriptHandoffNote is the note of a bash result whose command
	// kept running after the call returned.
	forkCLIScriptHandoffNote = "Tool access ended when the bash call returned. " +
		"The command keeps running, but its `coder tool` calls now fail."
	// forkCLIScriptUnbridgedNote starts the note of a bash result whose
	// command names `coder tool` and ran on an agent without the bridge.
	forkCLIScriptUnbridgedNote = "`coder tool` does not work inside a script on this workspace agent"
	// forkCLIScriptLiteralHint ends the note of an unbridged bash result. It
	// tells the model what the server runs without the bridge, as
	// TestForkCLILiteralStepUnbridgedHint proves.
	forkCLIScriptLiteralHint = " To call a tool, run one `coder tool` command alone in the bash call, " +
		"without a pipe and without async_after_ms, and the server runs it. " +
		"That works for a tool call whose input is inline, as flags or as `--json '<object>'`, " +
		"and for `coder tool list`, `coder tool whoami` and `coder tool <name> --help`. " +
		"Input from `@file` or `--json -` needs a script, so it does not work on this agent."
	// forkCLIScriptReplayedNote is the note of a bash result whose command
	// names `coder tool` and whose start found an earlier one: the server
	// lost the stream of the first start, and tool access with it.
	forkCLIScriptReplayedNote = "Tool access ended because the server lost its first connection to this command, " +
		"so its `coder tool` calls fail. Check what the command already did before you run it again."
	// forkCLIScriptNoBridgeNote is the note of a bash result whose command
	// names `coder tool` and whose agent started it without the bridge.
	forkCLIScriptNoBridgeNote = "The workspace agent could not open the tool bridge for this command, " +
		"so its `coder tool` calls fail. Try the call again."
)

// forkCLIUnbridged tells why an agent connection runs bash without the
// bridge. The zero value is a connection that bridges or was not asked.
type forkCLIUnbridged int

const (
	forkCLIBridged forkCLIUnbridged = iota
	// forkCLIUnbridgedOutdated is an agent without the bridged route.
	forkCLIUnbridgedOutdated
	// forkCLIUnbridgedPlatform is an agent whose platform cannot bridge.
	forkCLIUnbridgedPlatform
	// forkCLIUnbridgedVersion is an agent that speaks another bridge
	// version, older or newer than this server.
	forkCLIUnbridgedVersion
)

// forkCLIUnbridgedOf returns the reason of a bridged start that failed
// with errForkCLIBridgeUnsupported.
func forkCLIUnbridgedOf(err error) forkCLIUnbridged {
	switch {
	case errors.Is(err, errForkCLIBridgeVersion):
		return forkCLIUnbridgedVersion
	case errors.Is(err, errForkCLIBridgePlatform):
		return forkCLIUnbridgedPlatform
	case errors.Is(err, errForkCLIBridgeUnsupported):
		return forkCLIUnbridgedOutdated
	}
	return forkCLIBridged
}

// note is the note of a bash result whose command names `coder tool`.
func (u forkCLIUnbridged) note() string {
	switch u {
	case forkCLIUnbridgedOutdated:
		return forkCLIScriptUnbridgedNote + ". A restart of the workspace updates the agent." + forkCLIScriptLiteralHint
	case forkCLIUnbridgedPlatform:
		return forkCLIScriptUnbridgedNote + ", because its platform does not support it." + forkCLIScriptLiteralHint
	case forkCLIUnbridgedVersion:
		return forkCLIScriptUnbridgedNote + ", because it speaks a different tool bridge version than this server. " +
			"A restart of the workspace gives the agent the server's version." + forkCLIScriptLiteralHint
	}
	return ""
}

// forkCLIScriptDefaultLimits are the limits of a bridged process when the
// script runtime sets none. CallTimeoutMS is clamped to the grant TTL.
var forkCLIScriptDefaultLimits = forkclitool.Limits{
	MaxRequestBytes:    1 << 20,
	MaxResultBytes:     1 << 20,
	MaxConcurrentCalls: 4,
	CallTimeoutMS:      (5 * time.Minute).Milliseconds(),
}

// forkCLIScriptRuntime runs the bash calls that admitShell admits as a
// script. Without it such a call is refused. Only tests set it. A runtime
// belongs to one turn.
type forkCLIScriptRuntime struct {
	// Dispatcher runs the script's tool calls. The step fills in the
	// scope, hooks and telemetry of each bash call.
	Dispatcher forkCLIDispatcher
	// Limits bounds the script's calls. The zero value means
	// forkCLIScriptDefaultLimits.
	Limits forkclitool.Limits
	// Journal, when set, claims each call of a script in the nested call
	// journal, fenced to the task and generation attempt of the step. The
	// step fills in the bash call. Nil runs the calls unjournaled.
	Journal *forkCLIJournalScope

	mu sync.Mutex
	// unbridged holds the agent connections of the step that answered a
	// bridged start with the bridge unsupported, so later bash calls on
	// the same connection skip the dial. A new connection asks again.
	unbridged map[workspacesdk.AgentConn]forkCLIUnbridged
}

// unbridgedOn returns why conn runs bash without the bridge, and false
// when no bash call of the step found out on conn.
func (r *forkCLIScriptRuntime) unbridgedOn(conn workspacesdk.AgentConn) (forkCLIUnbridged, bool) {
	if !forkCLIConnKeyable(conn) {
		return forkCLIBridged, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	u, ok := r.unbridged[conn]
	return u, ok
}

func (r *forkCLIScriptRuntime) rememberUnbridged(conn workspacesdk.AgentConn, u forkCLIUnbridged) {
	if !forkCLIConnKeyable(conn) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.unbridged == nil {
		r.unbridged = make(map[workspacesdk.AgentConn]forkCLIUnbridged)
	}
	r.unbridged[conn] = u
}

// forkCLIConnKeyable reports whether conn can key a map without a panic.
// Agent connections are pointers, and any other kind is not remembered.
func forkCLIConnKeyable(conn workspacesdk.AgentConn) bool {
	return conn != nil && reflect.TypeOf(conn).Kind() == reflect.Pointer
}

type forkCLIScriptStepKey struct{}

// forkCLIScriptStep is the state the bash calls of one generation step
// share. It lives only for the step, in the context that runs its tools.
// Each script bash call leaves a report, and forkPostToolUseResults reads
// the reports once every call has returned. Literal and bootstrap calls of
// the step run through its own coordinator, as forkCLIScriptStep.runLiteral
// describes.
type forkCLIScriptStep struct {
	s        *taskStarter
	prepared turnEnvironment
	turn     *forkCLITurn
	hooks    forkCLIShellHooks
	// order holds the provider call IDs of the step's bash calls in call
	// order.
	order []string

	// machine, input, messageID and attempt fence the journal claims of
	// the literal calls to this task and generation attempt.
	machine   *chatstate.ChatMachine
	input     chatWorkerTaskStartInput
	messageID int64
	attempt   generationAttempt
	// coord places the inner calls of the literal calls, so reads run at
	// the same time and serial tools and calls with the same order key
	// wait. Nil when the step has no literal call.
	coord *forkCLICoordinator
	// chain holds the literal calls by provider call ID, so they enter coord
	// in call order.
	chain map[string]*forkCLILiteralLink
	// fence is the first fence error of a literal call's or a script
	// call's claim. The step commits nothing after one.
	fence forkCLIFence

	mu      sync.Mutex
	reports map[string]forkCLIScriptReport
}

// forkCLIScriptReport is what one bash call left for the turn: its inner
// calls' hook results, their runtime outside the bash call and the first
// error that fails the turn. skipPost is set for a literal call that did
// not claim its journal row on this attempt, so the bash post tool use
// hook does not run for it again.
type forkCLIScriptReport struct {
	hookResults []*chathooks.Result
	uncovered   time.Duration
	err         error
	skipPost    bool
}

// forkCLIScriptContext returns ctx with the bash state of the step when the
// step has a script bash call and the turn has the script runtime, or has a
// literal, bootstrap or discovery call. Otherwise it returns ctx as it is,
// and a bash call returns the stub refusal. allowed are the calls the step
// runs. The returned func ends the step's literal calls and must run after
// the step's tools have returned.
func (s *taskStarter) forkCLIScriptContext(
	ctx context.Context,
	machine *chatstate.ChatMachine,
	input chatWorkerTaskStartInput,
	prepared turnEnvironment,
	decision generationDecision,
	attempt generationAttempt,
	allowed []fantasy.ToolCallContent,
) (context.Context, func()) {
	turn := prepared.forkCLI
	if turn == nil || !forkCLITurnHasBash(prepared) {
		return ctx, func() {}
	}
	var order []string
	for _, call := range decision.localToolCalls {
		if call.ToolName == forkCLIBashToolName {
			order = append(order, call.ToolCallID)
		}
	}
	var literals []string
	discoveries := 0
	for _, call := range allowed {
		if turn.isStepCall(call) {
			literals = append(literals, call.ToolCallID)
		}
		if turn.isDiscoveryCall(call) {
			discoveries++
		}
	}
	if len(order) == 0 || turn.script == nil && len(literals) == 0 && discoveries == 0 {
		return ctx, func() {}
	}
	st := &forkCLIScriptStep{
		s:        s,
		prepared: prepared,
		turn:     turn,
		hooks: forkCLIShellHooks{
			Hooks: s.server.hooks,
			Chat:  chathooks.ChatFor(prepared.Chat, input.hookTurnID()),
			Admit: turn.admit,
		},
		order:     order,
		machine:   machine,
		input:     input,
		messageID: decision.toolCallMessageID,
		attempt:   attempt,
		reports:   make(map[string]forkCLIScriptReport),
	}
	end := func() {}
	if len(literals) > 0 {
		// The coordinator only places calls. Nothing calls its Call, so it
		// needs no dispatcher or grant.
		st.coord = newForkCLICoordinator(ctx, nil, forkclitool.Grant{}, 1)
		st.chain = forkCLILiteralChain(literals)
		end = func() { st.coord.Close() }
	}
	return context.WithValue(ctx, forkCLIScriptStepKey{}, st), end
}

// isScriptCall reports whether call is a bash call that the turn runs as a
// script, so it takes the upstream tool path and not the control step.
func (t *forkCLITurn) isScriptCall(call fantasy.ToolCallContent) bool {
	if t.script == nil || call.ToolName != forkCLIBashToolName {
		return false
	}
	input, err := forkCLIDecodeShellInput([]byte(call.Input))
	return err == nil && t.snap.admitShell(t.shell, input).Kind == forkCLIForegroundScript
}

// run runs one script bash call as an execute call whose process is
// started through the bridge. The call's pre tool use hooks ran when the
// step was committed, and its input is the input the hooks admitted. The
// call is decided again on the current tools, policy and shell state,
// without hooks, and a refusal answers with the reason admission gives.
//
// Tool access lasts as long as this call: the bridge closes when execute
// returns, even when the command keeps running. A script error that fails
// the turn also kills the process this call started. A step that lost its
// fence leaves the process to the worker that owns the chat now.
func (st *forkCLIScriptStep) run(ctx context.Context, call fantasy.ToolCall) fantasy.ToolResponse {
	if link := st.chain[call.ID]; link != nil {
		defer link.release()
	}
	clock := st.s.opts.Clock
	start := clock.Now()
	input, err := forkCLIDecodeShellInput([]byte(call.Input))
	if err != nil {
		return fantasy.NewTextErrorResponse("invalid input: " + err.Error())
	}
	if err := st.hooks.admit(input); err != nil {
		return fantasy.NewTextErrorResponse(err.Error())
	}
	switch decision := st.turn.snap.admitShell(st.turn.shell, input); decision.Kind {
	case forkCLIForegroundScript:
		if st.turn.script == nil {
			return fantasy.NewTextErrorResponse("bash is not available in this chat yet")
		}
	case forkCLIForegroundLiteral, forkCLIForegroundBootstrap:
		return st.runLiteral(ctx, call)
	case forkCLIForegroundControl:
		if !st.turn.snap.steppedControl(decision) {
			return fantasy.NewTextErrorResponse("bash is not available in this chat yet")
		}
		return st.runLiteral(ctx, call)
	case forkCLIForegroundDiscovery:
		return st.runDiscovery(ctx, call)
	case forkCLIForegroundRejected:
		return fantasy.NewTextErrorResponse(decision.Refusal.Error())
	default:
		return fantasy.NewTextErrorResponse("bash is not available in this chat yet")
	}
	id, ok := workspacesdk.ToolCallIDFromContext(ctx)
	if !ok {
		return fantasy.NewTextErrorResponse("the bash call has no tool call ID")
	}
	if st.prepared.forkBinding == nil {
		return fantasy.NewTextErrorResponse("the workspace is not available")
	}
	binding, err := st.prepared.forkBinding(ctx)
	if err != nil {
		return fantasy.NewTextErrorResponse(err.Error())
	}
	if binding.conn == nil {
		return fantasy.NewTextErrorResponse("the workspace is not available")
	}
	if st.fence.Err() != nil {
		return fantasy.NewTextErrorResponse("the turn moved to another worker")
	}

	secrets, secretAnswers, err := st.secretAnswers(ctx)
	if err != nil {
		return fantasy.NewTextErrorResponse(err.Error())
	}
	journal, ctx, cancel := st.journal(ctx, binding, id, call.ID)
	defer cancel()
	scriptCtx := ctx
	if secrets {
		scriptCtx = withSecretScriptRoute(ctx, &secretScriptRoute{answers: secretAnswers})
	}
	starter := &forkCLIScriptStarter{
		ctx:        scriptCtx,
		runtime:    st.turn.script,
		dispatcher: st.dispatcher(binding, id, call.ID),
		ttl:        forkCLIScriptTTL(input),
		journal:    journal,
	}
	starter.limits = forkCLIScriptLimits(st.turn.script.Limits, starter.ttl)
	conn := forkCLIScriptConn{AgentConn: binding.conn, starter: starter}
	execute := chattool.Execute(chattool.ExecuteOptions{
		GetWorkspaceConn: func(context.Context) (workspacesdk.AgentConn, error) {
			return conn, nil
		},
		AgentBrowserSession: st.prepared.Chat.ID.String(),
	})
	if secrets {
		// The command gets the values as an execute call does, bridged or
		// not, and its output comes back scrubbed.
		execute = secretAnswerTool{
			AgentTool:  execute,
			server:     st.s.server,
			chatID:     st.prepared.Chat.ID,
			answers:    secretAnswers,
			substitute: true,
		}
	}
	view, err := json.Marshal(forkCLIExecuteView(input))
	if err != nil {
		return fantasy.NewTextErrorResponse("invalid input: " + err.Error())
	}
	resp, err := execute.Run(withSecretScriptRoute(ctx, nil), fantasy.ToolCall{ID: call.ID, Name: chattool.ExecuteToolName, Input: string(view)})
	if err != nil {
		resp = fantasy.NewTextErrorResponse(err.Error())
	}
	bridge, unbridged := starter.bridge, starter.unbridged
	var report forkCLIBridgeReport
	if bridge != nil {
		report = bridge.Close()
	}
	if st.fence.Err() != nil {
		// The step commits nothing, and the worker that owns the chat now
		// runs the call again and finds the process.
		return resp
	}

	result, parsed := forkCLIScriptResult(resp)
	running := !parsed || result.BackgroundProcessID != ""
	if bridge != nil && bridge.Bridged() {
		if report.Err != nil && running {
			st.kill(ctx, binding.conn, bridge.ProcessID())
		}
		if parsed && result.BackgroundProcessID != "" {
			resp = forkCLIScriptNote(resp, result, forkCLIScriptHandoffNote)
		}
	}
	if parsed && strings.Contains(input.Command, "coder tool") {
		switch {
		case unbridged != forkCLIBridged:
			resp = forkCLIScriptNote(resp, result, unbridged.note())
		case bridge != nil && bridge.Replayed():
			resp = forkCLIScriptNote(resp, result, forkCLIScriptReplayedNote)
		case bridge != nil && !bridge.Bridged():
			resp = forkCLIScriptNote(resp, result, forkCLIScriptNoBridgeNote)
		}
	}

	st.mu.Lock()
	st.reports[call.ID] = forkCLIScriptReport{
		hookResults: report.HookResults,
		uncovered:   report.Usage.Uncovered(chatloop.BilledInterval{Start: start, End: clock.Now()}),
		err:         report.Err,
	}
	st.mu.Unlock()
	return resp
}

// secretAnswers returns the answer set of one script bash call, and false
// when the turn does not wrap its tools for secret answers. A turn that
// could not read the answers at its start reads them here.
func (st *forkCLIScriptStep) secretAnswers(ctx context.Context) (bool, []forkdb.ChatSecretAnswer, error) {
	wrapped, ok := forkCLISecretTool(st.turn.script.Dispatcher.Env.Tools)
	if !ok {
		return false, nil, nil
	}
	if !wrapped.readPerCall {
		return true, wrapped.answers, nil
	}
	answers, err := st.s.server.secretAnswers(ctx, st.prepared.Chat.ID)
	if err != nil {
		st.s.opts.Logger.Error(ctx, "read secret answers", slog.F("chat_id", st.prepared.Chat.ID), slog.Error(err))
		return false, nil, xerrors.New("failed to read the secret answers of this chat; try again")
	}
	return true, answers, nil
}

// dispatcher is the turn's script dispatcher for one bash call. The scope
// names the agent the call runs on and the agent's tool call ID, which is
// the process ID. Each call of the script gets its own tool call ID,
// derived from the bash call's, so a tool that keys its effect by tool
// call ID tells the calls apart and sees the same ID on a replay.
func (st *forkCLIScriptStep) dispatcher(binding workspaceBinding, id uuid.UUID, providerCallID string) *forkCLIDispatcher {
	d := st.turn.script.Dispatcher
	d.Hooks = st.s.server.hooks
	d.HookChat = st.hooks.Chat
	d.Logger = st.s.opts.Logger
	d.Clock = st.s.opts.Clock
	d.Metrics = st.s.server.metrics
	d.Stages = st.s.server.stages
	d.ToolCallContext = func(ctx context.Context, tc fantasy.ToolCallContent) context.Context {
		return workspacesdk.WithToolCallID(ctx, uuid.NewSHA1(id, []byte(tc.ToolCallID)))
	}
	if d.Env.Chat.ID == uuid.Nil {
		d.Env.Chat = st.prepared.Chat
	}
	chat := st.prepared.Chat
	d.Scope = forkCLIGrantScope{
		ActorID:        chat.OwnerID,
		OrganizationID: chat.OrganizationID,
		ChatID:         chat.ID,
		AgentID:        binding.agent.ID,
		WorkspaceID:    binding.workspaceID,
		ProcessID:      id.String(),
		ParentCallID:   providerCallID,
	}
	return &d
}

// journal returns the journal scope of one bash call and the context the
// call runs in, or a nil scope when the turn does not journal its scripts.
// A claim refused because the task no longer owns the chat or its
// generation records the step's fence and ends that context, so execute
// returns and the process keeps running. A call that its script or its
// timeout canceled, and a claim that failed for another reason, refuse
// only that call.
func (st *forkCLIScriptStep) journal(ctx context.Context, binding workspaceBinding, id uuid.UUID, providerCallID string) (*forkCLIJournalScope, context.Context, context.CancelFunc) {
	base := st.turn.script.Journal
	if base == nil {
		return nil, ctx, func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	scope, _ := st.s.forkCLIStepJournal(st.machine, st.input, st.prepared, st.attempt.number, st.messageID, providerCallID, *base)
	scope.AgentID = binding.agent.ID
	scope.ProcessID = id.String()
	claimTx := scope.ClaimTx
	scope.ClaimTx = func(callCtx context.Context, claim func(forkdb.Store) error) error {
		var own error
		err := claimTx(callCtx, func(tx forkdb.Store) error {
			own = claim(tx)
			return own
		})
		if err != nil && own == nil && callCtx.Err() == nil && forkCLIClaimStopped(err) {
			st.setFence(err)
			cancel()
		}
		return err
	}
	return &scope, ctx, cancel
}

// kill kills the process group of a bridged process. It runs after the
// bash call's context may have ended, so it has its own bound. A failed
// kill is logged and the turn still fails.
func (st *forkCLIScriptStep) kill(ctx context.Context, conn workspacesdk.AgentConn, processID string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), forkCLIScriptKillTimeout)
	defer cancel()
	if err := conn.SignalProcess(ctx, processID, "kill"); err != nil {
		st.s.opts.Logger.Warn(ctx, "kill the bash process whose script failed the turn",
			slog.F("chat_id", st.prepared.Chat.ID), slog.F("process_id", processID), slog.Error(err))
	}
}

// forkCLIScriptResult decodes the execute result of a text response. An
// error response or one that does not decode is not parsed.
func forkCLIScriptResult(resp fantasy.ToolResponse) (chattool.ExecuteResult, bool) {
	var result chattool.ExecuteResult
	if resp.IsError || resp.Type != "text" {
		return result, false
	}
	if err := json.Unmarshal([]byte(resp.Content), &result); err != nil {
		return result, false
	}
	return result, true
}

// forkCLIScriptNote returns result with note added to its notes, or resp
// when result does not encode.
func forkCLIScriptNote(resp fantasy.ToolResponse, result chattool.ExecuteResult, note string) fantasy.ToolResponse {
	if result.Note != "" {
		result.Note += "\n"
	}
	result.Note += note
	data, err := json.Marshal(result)
	if err != nil {
		return resp
	}
	return fantasy.NewTextResponse(string(data))
}

// forkCLIScriptTTL is the grant lifetime of a bash call: its foreground
// threshold and some slack, within forkclitool.MaxBridgedTTL.
func forkCLIScriptTTL(input forkCLIShellInput) time.Duration {
	ttl := forkCLIShellAsyncAfter(input)
	if ttl > forkclitool.MaxBridgedTTL-forkCLIScriptTTLSlack {
		return forkclitool.MaxBridgedTTL
	}
	return ttl + forkCLIScriptTTLSlack
}

func forkCLIScriptLimits(limits forkclitool.Limits, ttl time.Duration) forkclitool.Limits {
	if limits == (forkclitool.Limits{}) {
		limits = forkCLIScriptDefaultLimits
	}
	if limits.CallTimeoutMS > ttl.Milliseconds() {
		limits.CallTimeoutMS = ttl.Milliseconds()
	}
	return limits
}

// forkCLIScriptStarter starts the process of one bash call through the
// bridge.
type forkCLIScriptStarter struct {
	// ctx is the bash call's context. The bridge serves calls under it, so
	// the foreground threshold does not end tool access before Close. The
	// start itself is bounded by the context execute starts the process
	// with.
	ctx        context.Context
	runtime    *forkCLIScriptRuntime
	dispatcher *forkCLIDispatcher
	ttl        time.Duration
	limits     forkclitool.Limits
	// journal claims the script's calls. It is nil when the turn does not
	// journal them.
	journal *forkCLIJournalScope

	mu      sync.Mutex
	started bool
	bridge  *forkCLIBridge
	// unbridged is why the process started without the bridge.
	unbridged forkCLIUnbridged
}

// start starts the process. An agent that cannot bridge gets the process
// without tool access, but only when that is the answer to the first
// start, and the turn remembers it for the connection. After an error that
// leaves the start unknown it tries again with the same tool call ID, so
// the agent either starts the process or reports the earlier start, and it
// never starts the process another way. A refusal is not tried again: the
// agent started nothing. An agent of another bridge version refuses with a
// typed version_mismatch before it claims the tool call ID, so it counts
// as an agent that cannot bridge. The dial, the handshake and the retries
// end with ctx, which is the foreground threshold of a foreground call. A
// background call has no threshold, so its start gets the default one.
func (r *forkCLIScriptStarter) start(ctx context.Context, conn workspacesdk.AgentConn, req workspacesdk.StartProcessRequest) (workspacesdk.StartProcessResponse, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.started {
		return workspacesdk.StartProcessResponse{}, xerrors.New("the bash call already started its process")
	}
	r.started = true
	if u, ok := r.runtime.unbridgedOn(conn); ok {
		r.unbridged = u
		return conn.StartProcess(ctx, req)
	}
	bridged, ok := conn.(workspacesdk.ForkBridgedConn)
	if !ok {
		return conn.StartProcess(ctx, req)
	}
	startCtx := ctx
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		startCtx, cancel = context.WithTimeout(ctx, forkCLIShellAsyncAfterDefault)
		defer cancel()
	}
	for attempt := 0; ; attempt++ {
		bridge, err := startForkCLIBridge(r.ctx, startCtx, forkCLIBridgeRequest{
			Conn:       bridged,
			Dispatcher: r.dispatcher,
			Process:    req,
			TTL:        r.ttl,
			Limits:     r.limits,
			Journal:    r.journal,
		})
		if err == nil {
			r.bridge = bridge
			return workspacesdk.StartProcessResponse{ID: bridge.ProcessID(), Started: true}, nil
		}
		var refusal *forkclitool.Error
		switch {
		case errors.Is(err, errForkCLIBridgeUnsupported) && attempt == 0:
			r.unbridged = forkCLIUnbridgedOf(err)
			r.runtime.rememberUnbridged(conn, r.unbridged)
			return conn.StartProcess(ctx, req)
		case errors.Is(err, errForkCLIBridgeUnsupported), errors.Is(err, errForkCLIBridgeJournal), errors.As(err, &refusal),
			startCtx.Err() != nil, attempt+1 >= forkCLIScriptStartAttempts:
			return workspacesdk.StartProcessResponse{}, err
		}
		r.dispatcher.Logger.Debug(r.ctx, "retry the bridged start of a bash call",
			slog.F("process_id", r.dispatcher.Scope.ProcessID), slog.F("attempt", attempt+1), slog.Error(err))
	}
}

// forkCLIScriptConn is the agent connection execute sees for a script
// bash call. Only StartProcess differs, so execute reads the output and
// hands the command off as it does for its own calls.
type forkCLIScriptConn struct {
	workspacesdk.AgentConn
	starter *forkCLIScriptStarter
}

func (c forkCLIScriptConn) StartProcess(ctx context.Context, req workspacesdk.StartProcessRequest) (workspacesdk.StartProcessResponse, error) {
	return c.starter.start(ctx, c.AgentConn, req)
}

// forkPostToolUseResults runs the post tool use hooks of a step's results
// as executeLocalTools does. In a step with script bash calls the bash
// results are presented as execute results, as forkCLIShellHooks.Post
// presents them, and the hook results of the scripts' calls come first, in
// call order. The scripts' runtime outside their bash calls adds to the
// batch, and the first script error fails the turn unless the step already
// failed it.
func (s *taskStarter) forkPostToolUseResults(
	ctx context.Context,
	input chatWorkerTaskStartInput,
	prepared turnEnvironment,
	outcome *chatloop.PersistedStep,
	spawnErr *error,
) ([]*chathooks.Result, error) {
	chat := chathooks.ChatFor(prepared.Chat, input.hookTurnID())
	st, ok := ctx.Value(forkCLIScriptStepKey{}).(*forkCLIScriptStep)
	if !ok {
		return s.server.hooks.PostToolUseResults(ctx, chat, outcome.Content)
	}
	bash := make(map[string]bool, len(st.order))
	for _, id := range st.order {
		bash[id] = true
	}
	content := make([]fantasy.Content, 0, len(outcome.Content))
	st.mu.Lock()
	for _, block := range outcome.Content {
		if result, ok := fantasy.AsContentType[fantasy.ToolResultContent](block); ok && bash[result.ToolCallID] {
			// A literal call that replayed or never claimed its row ran no
			// hook on this attempt, so its bash post hook does not run.
			if st.reports[result.ToolCallID].skipPost {
				continue
			}
			result.ToolName = chattool.ExecuteToolName
			block = result
		}
		content = append(content, block)
	}
	st.mu.Unlock()
	post, postErr := s.server.hooks.PostToolUseResults(ctx, chat, content)

	var results []*chathooks.Result
	st.mu.Lock()
	for _, id := range st.order {
		report := st.reports[id]
		results = append(results, report.hookResults...)
		outcome.BatchRuntime += report.uncovered
		if report.err == nil {
			continue
		}
		if *spawnErr == nil {
			*spawnErr = report.err
			continue
		}
		s.opts.Logger.Warn(ctx, "a bash script failed the turn after another failure",
			slog.F("chat_id", input.ChatID), slog.F("tool_call_id", id), slog.Error(report.err))
	}
	st.mu.Unlock()
	return append(results, post...), postErr
}

// forkCLICancelName is the name an interrupt cancels a call as. A bash
// call of the CLI runtime runs as an execute process on the agent, unless
// the chat declares its own bash tool.
func (s *taskStarter) forkCLICancelName(chat database.Chat, name string) string {
	if name == forkCLIBashToolName && s.server.forkCLITurnSource != nil && !dynamicToolNamesFromChat(chat)[forkCLIBashToolName] {
		return chattool.ExecuteToolName
	}
	return name
}

// forkCLICancelToolCall cancels call id of assistant message messageID in
// an interrupted turn, as chattool.CancelToolCall does. A bash call is
// canceled once. A literal server call is canceled as the tool it bound,
// by its journal row. When the agent has no record of a bash call, it
// returns an error so the call gets the default interrupt result.
func (s *taskStarter) forkCLICancelToolCall(ctx context.Context, conn workspacesdk.AgentConn, chat database.Chat, messageID int64, call fantasy.ToolCallContent, id uuid.UUID) (fantasy.ToolResponse, error) {
	name := call.ToolName
	if name != forkCLIBashToolName || s.forkCLICancelName(chat, name) == name {
		return chattool.CancelToolCall(ctx, conn, id, name)
	}
	if resp, ok, err := s.forkCLICancelLiteral(ctx, conn, chat.ID, messageID, call, id); ok || err != nil {
		return resp, err
	}
	canceled, err := conn.CancelToolCall(ctx, id)
	if err != nil {
		return fantasy.ToolResponse{}, xerrors.Errorf("cancel tool call: %w", err)
	}
	if !canceled.Received {
		return fantasy.ToolResponse{}, xerrors.New("the agent has no process for the bash call")
	}
	return chattool.CancelToolCall(ctx, forkCLICancelConn{AgentConn: conn, canceled: canceled}, id, chattool.ExecuteToolName)
}

// forkCLICancelConn answers the cancel that chattool.CancelToolCall sends
// with the answer of the cancel already sent, so the agent gets one cancel.
type forkCLICancelConn struct {
	workspacesdk.AgentConn
	canceled workspacesdk.CancelToolCallResponse
}

func (c forkCLICancelConn) CancelToolCall(context.Context, uuid.UUID) (workspacesdk.CancelToolCallResponse, error) {
	return c.canceled, nil
}
