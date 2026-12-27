package chatd

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"slices"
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
	"github.com/coder/coder/v2/codersdk"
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
	// forkCLIScriptKilledNote is the note of a bash result whose process
	// the server killed because its script failed the turn.
	forkCLIScriptKilledNote = "The server killed the command and the processes it started, " +
		"because a `coder tool` call of the command failed the turn."
	// forkCLIScriptLostNote is the note of a bash result whose process the
	// workspace agent no longer knows, as after a restart of the agent. The
	// process can outlive the agent, so the note says only what the server
	// knows.
	forkCLIScriptLostNote = "The workspace agent restarted and no longer knows this process, " +
		"so its output is lost and its `coder tool` calls fail. It has most likely ended. " +
		"Check what the command already did before you run it again."
	// forkCLIExecuteFileDumpNote is the note execute gives a command that
	// dumps a file. It names read_file, a command and not a tool on a CLI
	// turn, so a bash result drops it.
	forkCLIExecuteFileDumpNote = "Consider using read_file instead of dumping file contents with shell commands."
	// forkCLIScriptJobReadTimeout bounds the read of the job of a bash call
	// whose execute result read none, such as a background call.
	forkCLIScriptJobReadTimeout = 5 * time.Second
)

// forkCLIStartLevel is a set of features of a process start, newest
// first. An agent that cannot parse a bridged start closes the stream
// before it starts anything, so the start steps down one level and is
// tried again, and the step remembers the level for the connection.
type forkCLIStartLevel int

const (
	// forkCLIStartShell names bash as the shell, so the agent runs the
	// command as a job with a log (#723).
	forkCLIStartShell forkCLIStartLevel = iota
	// forkCLIStartPlain is the start of the first bridge version.
	// #726 adds the next level, with `cwd` and the attachment fields.
	forkCLIStartPlain
	// forkCLIStartLevels counts the levels.
	forkCLIStartLevels
)

// apply returns req with the features of level l.
func (l forkCLIStartLevel) apply(req workspacesdk.StartProcessRequest) workspacesdk.StartProcessRequest {
	req.Shell = ""
	if l <= forkCLIStartShell {
		req.Shell = forkclitool.ShellBash
	}
	return req
}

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
// script. Without it such a call is refused. The turn source sets it on
// every CLI turn. A runtime belongs to one step.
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
	// agents holds what the bash calls of the step found out about each
	// agent connection, so later calls on the same connection skip the
	// dial or the levels it refused. A new connection asks again. What
	// holds for the agent run beyond the step is in forkCLIAgentMemory.
	agents map[workspacesdk.AgentConn]forkCLIAgentStart
}

// forkCLIAgentStart is what a step knows about the starts of one agent
// connection.
type forkCLIAgentStart struct {
	// unbridged is why the connection runs bash without the bridge, once
	// probed is set.
	unbridged forkCLIUnbridged
	probed    bool
	// level is the newest start level the agent did not refuse.
	level forkCLIStartLevel
	// noted holds the job notes a bash call of the step already showed.
	noted forkCLIJobNote
}

// forkCLIJobNote is a job note that a chat shows once per agent run, or
// once per connection in a step when the agent run is not known.
type forkCLIJobNote uint8

const (
	forkCLIJobNoteLegacy forkCLIJobNote = 1 << iota
	forkCLIJobNoteSh
	forkCLIJobNoteNoLog
)

// firstNote reports whether no bash call of the step showed note n on conn
// yet, and records that one did. A connection that cannot be remembered
// gets every note.
func (r *forkCLIScriptRuntime) firstNote(conn workspacesdk.AgentConn, n forkCLIJobNote) bool {
	if !forkCLIConnKeyable(conn) {
		return true
	}
	var first bool
	r.update(conn, func(a *forkCLIAgentStart) {
		first = a.noted&n == 0
		a.noted |= n
	})
	return first
}

// unbridgedOn returns why conn runs bash without the bridge, and false
// when no bash call of the step found out on conn.
func (r *forkCLIScriptRuntime) unbridgedOn(conn workspacesdk.AgentConn) (forkCLIUnbridged, bool) {
	if !forkCLIConnKeyable(conn) {
		return forkCLIBridged, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.agents[conn]
	return a.unbridged, ok && a.probed
}

func (r *forkCLIScriptRuntime) rememberUnbridged(conn workspacesdk.AgentConn, u forkCLIUnbridged) {
	r.update(conn, func(a *forkCLIAgentStart) {
		a.unbridged, a.probed = u, true
	})
}

// levelOn returns the start level of the bridged starts on conn.
func (r *forkCLIScriptRuntime) levelOn(conn workspacesdk.AgentConn) forkCLIStartLevel {
	if !forkCLIConnKeyable(conn) {
		return forkCLIStartShell
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.agents[conn].level
}

// rememberLevel records that conn took a start of level l. The level only
// steps down.
func (r *forkCLIScriptRuntime) rememberLevel(conn workspacesdk.AgentConn, l forkCLIStartLevel) {
	r.update(conn, func(a *forkCLIAgentStart) {
		if l > a.level {
			a.level = l
		}
	})
}

func (r *forkCLIScriptRuntime) update(conn workspacesdk.AgentConn, f func(*forkCLIAgentStart)) {
	if !forkCLIConnKeyable(conn) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.agents == nil {
		r.agents = make(map[workspacesdk.AgentConn]forkCLIAgentStart)
	}
	a := r.agents[conn]
	f(&a)
	r.agents[conn] = a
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
	refuse := st.begin(ctx, id)
	if st.prepared.forkBinding == nil {
		return refuse("the workspace is not available")
	}
	binding, err := st.prepared.forkBinding(ctx)
	if err != nil {
		return refuse(err.Error())
	}
	if binding.conn == nil {
		return refuse("the workspace is not available")
	}
	if st.fence.Err() != nil {
		return fantasy.NewTextErrorResponse("the turn moved to another worker")
	}

	secrets, secretAnswers, err := st.secretAnswers(ctx)
	if err != nil {
		return refuse(err.Error())
	}
	journal, ctx, cancel := st.journal(ctx, binding, id, call.ID)
	defer cancel()
	scriptCtx := ctx
	if secrets {
		scriptCtx = withSecretScriptRoute(ctx, &secretScriptRoute{answers: secretAnswers})
	}
	starter := &forkCLIScriptStarter{
		ctx:        scriptCtx,
		facts:      newForkCLIAgentFacts(st.turn.script, &st.s.server.forkCLIAgents, binding, st.prepared.Chat.ID),
		dispatcher: st.dispatcher(binding, id, call.ID),
		ttl:        forkCLIScriptTTL(input),
		journal:    journal,
		take:       func() (func(), bool) { return st.s.server.forkCLIUnsent.take(id) },
	}
	starter.limits = forkCLIScriptLimits(st.turn.script.Limits, starter.ttl)
	conn := forkCLIScriptConn{AgentConn: binding.conn, starter: starter}
	execute, err := st.s.server.forkWorktreeExecute(ctx, st.prepared.Chat, chattool.Execute(chattool.ExecuteOptions{
		GetWorkspaceConn: func(context.Context) (workspacesdk.AgentConn, error) {
			return conn, nil
		},
		AgentBrowserSession: st.prepared.Chat.ID.String(),
		ForkModelEnv:        st.s.server.forkCommandModelEnv(st.prepared.StageModel),
	}))
	if err != nil {
		return refuse(err.Error())
	}
	if secrets {
		// The command gets the values as an execute call does, bridged or
		// not, and its output comes back scrubbed. The wrapper sits outside
		// the worktree binding, as on the registered execute.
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
	if starter.unknown != nil {
		resp = st.unknownResult(ctx, id, starter.unknown, starter.unknownCause)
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
	descendants := starter.descendantsRunning()
	running := !parsed || result.BackgroundProcessID != "" || descendants
	// The server cannot read or kill a process the agent no longer knows,
	// and one the server killed ended with the kill, so neither is handed
	// off.
	lost := starter.lost()
	var killed bool
	var notes []string
	if bridge != nil && bridge.Bridged() {
		if report.Err != nil && running && !lost {
			killed = st.kill(ctx, binding.conn, bridge.ProcessID())
		}
		if parsed && !killed && !lost && (result.BackgroundProcessID != "" || descendants) {
			notes = append(notes, forkCLIScriptHandoffNote)
		}
	}
	switch {
	case !parsed:
	case killed:
		notes = append(notes, forkCLIScriptKilledNote)
	case lost:
		notes = append(notes, forkCLIScriptLostNote)
	}
	if parsed && strings.Contains(input.Command, "coder tool") {
		switch {
		case unbridged != forkCLIBridged:
			notes = append(notes, unbridged.note())
		case starter.replayed:
			notes = append(notes, forkCLIScriptReplayedNote)
		case bridge != nil && !bridge.Bridged():
			notes = append(notes, forkCLIScriptNoBridgeNote)
		}
	}
	if parsed {
		job := starter.result(ctx, binding.conn)
		if job != nil && (killed || lost) {
			job.DescendantsRunning = false
		}
		if job != nil {
			if job.missingDir != "" {
				notes = append(notes, scrubSecretAnswers(job.missingDir, secretAnswers))
			}
			notes = append(notes, job.notes(result, starter.facts.firstNote, func(name string) string {
				return forkCLIToolRef(st.prepared, name)
			})...)
			if !job.shown(result) {
				job = nil
			}
		}
		resp = forkCLIScriptRespond(resp, result, job, notes)
	}
	resp = forkCLIBashWithRefs(ctx, st.chatFile, resp, report.Attachments)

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

// kill kills the process group of a bridged process and reports whether
// the agent took the signal. It runs after the bash call's context may
// have ended, so it has its own bound. A failed kill is logged and the
// turn still fails.
func (st *forkCLIScriptStep) kill(ctx context.Context, conn workspacesdk.AgentConn, processID string) bool {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), forkCLIScriptKillTimeout)
	defer cancel()
	if err := conn.SignalProcess(ctx, processID, "kill"); err != nil {
		st.s.opts.Logger.Warn(ctx, "kill the bash process whose script failed the turn",
			slog.F("chat_id", st.prepared.Chat.ID), slog.F("process_id", processID), slog.Error(err))
		return false
	}
	return true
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

// forkCLIToolRef is how a note names the tool name: as the model calls it
// when the turn offers it, and as its `coder tool` command otherwise.
func forkCLIToolRef(prepared turnEnvironment, name string) string {
	for _, tool := range prepared.Tools {
		if tool.Info().Name != name {
			continue
		}
		if len(prepared.ActiveTools) == 0 || slices.Contains(prepared.ActiveTools, name) {
			return name
		}
	}
	return "`coder tool " + name + "`"
}

// forkCLIBashResult is the result of a script bash call: the execute
// result, the job that ran the command, when the result shows it, and the
// files its calls stored.
type forkCLIBashResult struct {
	chattool.ExecuteResult
	Job         *forkCLIBashJob  `json:"job,omitempty"`
	Attachments []forkCLIBashRef `json:"attachments,omitempty"`
}

// forkCLIScriptRespond returns result with job and with notes added to its
// notes, without the file dump note of execute, resp when there is nothing
// to change, or resp when the result does not encode.
func forkCLIScriptRespond(resp fantasy.ToolResponse, result chattool.ExecuteResult, job *forkCLIBashJob, notes []string) fantasy.ToolResponse {
	dump := result.Note == forkCLIExecuteFileDumpNote
	if dump {
		result.Note = ""
	}
	if job == nil && len(notes) == 0 && !dump {
		return resp
	}
	if result.Note != "" {
		notes = append([]string{result.Note}, notes...)
	}
	result.Note = strings.Join(notes, "\n")
	data, err := json.Marshal(forkCLIBashResult{ExecuteResult: result, Job: job})
	if err != nil {
		return resp
	}
	return fantasy.NewTextResponse(string(data))
}

// forkCLIBashJob is the job of a bash call as its result shows it. Shell
// is always set: "bash", or "sh" when the agent found no bash or is too
// old to say.
type forkCLIBashJob struct {
	ProcessID          string                   `json:"process_id"`
	Shell              string                   `json:"shell"`
	PID                int                      `json:"pid,omitempty"`
	Signal             string                   `json:"signal,omitempty"`
	Tracking           string                   `json:"tracking,omitempty"`
	DescendantsRunning bool                     `json:"descendants_running,omitempty"`
	Detached           bool                     `json:"detached,omitempty"`
	Log                *workspacesdk.ForkJobLog `json:"log,omitempty"`

	// observed is set when an output read reported the job.
	observed bool
	// legacy is set when the agent reported no shell: it is from before
	// #723, ran the command with sh and kept no log.
	legacy bool
	// missingDir is the notice of the agent that the chat's directory does
	// not exist, set only for a call whose result has no output to show it.
	missingDir string
}

const (
	forkCLIScriptLegacyNote = "This workspace agent is older than this server: it ran the command with sh " +
		"and kept no log, so only the output in this result is kept. A restart of the workspace updates the agent."
	forkCLIScriptShNote    = "The workspace has no bash on its PATH, so the command ran with sh."
	forkCLIScriptNoLogNote = "This workspace agent keeps no log of the command, so only the output in this result is kept. " +
		"A restart of the workspace updates the agent."
	forkCLIScriptEvictedNote = "The log of this command was removed to make room for newer logs, " +
		"so only the output in this result is kept."
	forkCLIScriptDetachedNote = "Work the command started left its process group and still held its output " +
		"when the group ended. That work is not tracked, so stopping the job does not stop it."
)

// shown reports whether the result of the job's bash call shows the job:
// when the call went to the background or truncated its output, or the job
// is not a plain bash run with a whole log.
func (j *forkCLIBashJob) shown(result chattool.ExecuteResult) bool {
	return result.BackgroundProcessID != "" || result.Truncated != nil ||
		j.Shell == forkclitool.ShellSh || j.Signal != "" || j.DescendantsRunning || j.Detached ||
		(j.Log != nil && j.Log.Cut != "")
}

// notes returns the notes of a job that ran with sh or kept less than all
// of its output, the log of an output the result truncated, and the work
// the job left running. first reports whether the chat has not shown a
// note on the agent yet, and the legacy, sh and no log notes show
// once, except that the lack of a log is said again for a result that
// needs it. tool names a tool in a note.
func (j *forkCLIBashJob) notes(result chattool.ExecuteResult, first func(forkCLIJobNote) bool, tool func(string) string) []string {
	wantsLog := result.Truncated != nil || result.BackgroundProcessID != ""
	var notes []string
	if j.legacy {
		switch {
		case first(forkCLIJobNoteLegacy):
			notes = append(notes, forkCLIScriptLegacyNote)
		case wantsLog:
			notes = append(notes, forkCLIScriptNoLogNote)
		}
		return notes
	}
	if j.Shell == forkclitool.ShellSh && first(forkCLIJobNoteSh) {
		notes = append(notes, forkCLIScriptShNote)
	}
	switch log := j.Log; {
	case !j.observed:
	case log == nil:
		if first(forkCLIJobNoteNoLog) || wantsLog {
			notes = append(notes, forkCLIScriptNoLogNote)
		}
	case log.Cut == workspacesdk.ForkJobLogCutEvicted:
		notes = append(notes, forkCLIScriptEvictedNote)
	case log.Cut != "" && log.Path == "":
		notes = append(notes, "No log of this command was kept because "+forkCLIJobLogCutReason(log.Cut)+
			", so only the output in this result is kept.")
	case log.Cut != "":
		notes = append(notes, "The log at "+log.Path+" stopped taking output because "+forkCLIJobLogCutReason(log.Cut)+
			". It holds what the command wrote before then.")
	case result.Truncated != nil && log.Path != "":
		notes = append(notes, "The output in this result is truncated. The log at "+log.Path+
			" holds all of it: read the part you need with tail or grep.")
	}
	if j.DescendantsRunning {
		notes = append(notes, "The shell exited, but processes it started still run. "+
			tool("process_output")+" with process_id "+j.ProcessID+" reads their output, and "+
			tool("process_signal")+" stops them.")
	}
	if j.Detached {
		notes = append(notes, forkCLIScriptDetachedNote)
	}
	return notes
}

// forkCLIJobLogCutReason says why a job log stopped taking output.
func forkCLIJobLogCutReason(cut string) string {
	switch cut {
	case workspacesdk.ForkJobLogCutJobBytes:
		return "the command wrote more than a log holds"
	case workspacesdk.ForkJobLogCutJobLines:
		return "the command wrote more lines than a log holds"
	case workspacesdk.ForkJobLogCutChatQuota:
		return "the logs of this chat reached their quota"
	case workspacesdk.ForkJobLogCutAgentQuota:
		return "the logs on this workspace reached their quota"
	case workspacesdk.ForkJobLogCutLowDisk:
		return "the workspace disk is low on free space"
	case workspacesdk.ForkJobLogCutWriteFailed:
		return "the workspace agent could not write it"
	}
	return "the workspace agent stopped it"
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
	ctx context.Context
	// facts is what the step and the server know about the agent.
	facts      forkCLIAgentFacts
	dispatcher *forkCLIDispatcher
	ttl        time.Duration
	limits     forkclitool.Limits
	// journal claims the script's calls. It is nil when the step does not
	// journal them.
	journal *forkCLIJournalScope
	// take is forkCLIUnsentCalls.take of the bash call.
	take func() (giveBack func(), ok bool)

	mu      sync.Mutex
	started bool
	// sent is set while the agent may have a start of this call.
	sent   bool
	bridge *forkCLIBridge
	// replayed is set when the process came from an earlier start, and
	// unknown when nobody can say whether an earlier start ran, with the
	// error of the lookup as its cause.
	replayed              bool
	unknown, unknownCause error
	// unbridged is why the process started without the bridge.
	unbridged forkCLIUnbridged
	// processID and shell are the ID of the started process and the shell
	// its start reported.
	processID string
	shell     string
	// job is what the last output read of the process reported.
	job *workspacesdk.ForkProcessJob
	// gone is set when the last output read of the process found that the
	// agent does not know it.
	gone bool
}

// start starts the process. An agent that cannot bridge gets the process
// without tool access, but only when that is the answer to the first
// start, and the step remembers it for the connection, and the server for
// the agent run when the binding names one. A dial that fails sent
// nothing and is tried again. A call that may have been sent before, by an
// earlier attempt or by a start whose answer was lost, is never sent again:
// takeOver looks its process up, because an agent that restarted in between
// forgot the call and would run the command twice. A refusal is not tried
// again: the agent started nothing. A start the agent could not parse is the one
// exception: it steps down a start level, as forkCLIStartLevel says. An
// agent of another bridge version refuses with a typed version_mismatch
// before it claims the tool call ID, so it counts as an agent that cannot
// bridge. The dial, the handshake and the retries end with ctx, which is
// the foreground threshold of a foreground call. A
// background call has no threshold, so its start gets the default one.
func (r *forkCLIScriptStarter) start(ctx context.Context, conn workspacesdk.AgentConn, req workspacesdk.StartProcessRequest) (workspacesdk.StartProcessResponse, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.started {
		return workspacesdk.StartProcessResponse{}, xerrors.New("the bash call already started its process")
	}
	r.started = true
	u, unbridged := r.facts.unbridged()
	r.unbridged = u
	giveBack, ok := r.take()
	if !ok {
		return r.takeOver(conn)
	}
	defer func() {
		if !r.sent {
			giveBack()
		}
	}()
	if unbridged {
		return r.startPlain(ctx, conn, req)
	}
	bridged, ok := conn.(workspacesdk.ForkBridgedConn)
	if !ok {
		return r.startPlain(ctx, conn, req)
	}
	startCtx := ctx
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		startCtx, cancel = context.WithTimeout(ctx, forkCLIShellAsyncAfterDefault)
		defer cancel()
	}
	level := r.facts.level()
	for attempt := 0; ; {
		bridge, err := startForkCLIBridge(r.ctx, startCtx, forkCLIBridgeRequest{
			Conn:       forkCLISendingConn{ForkBridgedConn: bridged, sent: &r.sent},
			Dispatcher: r.dispatcher,
			Process:    level.apply(req),
			TTL:        r.ttl,
			Limits:     r.limits,
			Journal:    r.journal,
		})
		if err == nil {
			r.bridge, r.replayed = bridge, bridge.Replayed()
			r.processID, r.shell = bridge.ProcessID(), bridge.Shell()
			return workspacesdk.StartProcessResponse{ID: bridge.ProcessID(), Started: true, Shell: bridge.Shell()}, nil
		}
		// An agent that could not parse the start started nothing, so a
		// start with fewer features is not a second attempt. The error of
		// such a close unwraps to a refusal.
		var unread *forkCLIBridgeUnreadError
		var refusal *forkclitool.Error
		refused := errors.Is(err, errForkCLIBridgeUnsupported) || errors.Is(err, errForkCLIBridgeJournal) || errors.As(err, &refusal)
		if refused {
			r.sent = false
		}
		if errors.As(err, &unread) && level+1 < forkCLIStartLevels && startCtx.Err() == nil {
			level++
			r.facts.rememberLevel(level)
			r.dispatcher.Logger.Debug(r.ctx, "step down the bridged start of a bash call",
				slog.F("process_id", r.dispatcher.Scope.ProcessID), slog.F("level", int(level)), slog.Error(err))
			continue
		}
		switch {
		case errors.Is(err, errForkCLIBridgeUnsupported) && attempt == 0:
			r.unbridged = forkCLIUnbridgedOf(err)
			r.facts.rememberUnbridged(r.unbridged)
			return r.startPlain(ctx, conn, req)
		case r.sent:
			r.dispatcher.Logger.Debug(r.ctx, "lost the answer to a bridged start", slog.F("process_id", r.dispatcher.Scope.ProcessID), slog.Error(err))
			return r.takeOver(conn)
		case refused, startCtx.Err() != nil, attempt+1 >= forkCLIScriptStartAttempts:
			return workspacesdk.StartProcessResponse{}, err
		}
		attempt++
		r.dispatcher.Logger.Debug(r.ctx, "retry the bridged start of a bash call",
			slog.F("process_id", r.dispatcher.Scope.ProcessID), slog.F("attempt", attempt), slog.Error(err))
	}
}

// startPlain starts the process without the bridge, with bash as the
// shell. An agent from before #723 ignores the shell and reports none. A
// start that the agent answered with an error started nothing.
func (r *forkCLIScriptStarter) startPlain(ctx context.Context, conn workspacesdk.AgentConn, req workspacesdk.StartProcessRequest) (workspacesdk.StartProcessResponse, error) {
	r.sent = true
	resp, err := conn.StartProcess(ctx, forkCLIStartShell.apply(req))
	if err == nil {
		r.processID, r.shell = resp.ID, resp.Shell
		return resp, nil
	}
	var sdkErr *codersdk.Error
	if errors.As(err, &sdkErr) {
		r.sent = false
		return resp, err
	}
	return r.takeOver(conn)
}

// observe records the job an output read of process id reported.
func (r *forkCLIScriptStarter) observe(id string, job workspacesdk.ForkProcessJob) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if id == r.processID {
		r.job, r.gone = &job, false
	}
}

// observeErr records an output read of process id that failed. A 404
// means the agent does not know the process: a restarted agent lost it.
func (r *forkCLIScriptStarter) observeErr(id string, err error) {
	var sdkErr *codersdk.Error
	if !errors.As(err, &sdkErr) || sdkErr.StatusCode() != http.StatusNotFound {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if id == r.processID {
		r.gone = true
	}
}

// lost reports whether the last output read of the started process found
// that the agent does not know it.
func (r *forkCLIScriptStarter) lost() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.gone
}

// descendantsRunning reports whether the last output read of the started
// process found its shell exited while processes it started still run.
func (r *forkCLIScriptStarter) descendantsRunning() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.job != nil && r.job.DescendantsRunning
}

// result returns the job of the started process, or nil when nothing
// started. When no output read reported the job, as for a background
// call, it reads the job once from conn, unless the agent reported no
// shell and so has no job to report.
func (r *forkCLIScriptStarter) result(ctx context.Context, conn workspacesdk.AgentConn) *forkCLIBashJob {
	r.mu.Lock()
	id, shell, observed := r.processID, r.shell, r.job
	r.mu.Unlock()
	if id == "" {
		return nil
	}
	job := &forkCLIBashJob{ProcessID: id, Shell: shell}
	if observed == nil && shell != "" {
		readCtx, cancel := context.WithTimeout(ctx, forkCLIScriptJobReadTimeout)
		resp, err := conn.ProcessOutput(readCtx, id, nil)
		cancel()
		if err == nil {
			observed = &resp.ForkProcessJob
			job.missingDir = forkclitool.FindMissingDirNotice(resp.Output)
		}
	}
	if observed != nil {
		job.observed = true
		if job.Shell == "" {
			job.Shell = observed.Shell
		}
		job.PID, job.Signal, job.Tracking = observed.PID, observed.Signal, observed.Tracking
		job.DescendantsRunning, job.Detached, job.Log = observed.DescendantsRunning, observed.Detached, observed.Log
	}
	if job.Shell == "" {
		job.Shell, job.legacy = forkclitool.ShellSh, true
	}
	return job
}

// forkCLIScriptConn is the agent connection execute sees for a script
// bash call. StartProcess goes through the starter, and ProcessOutput
// also tells the starter the job, so execute reads the output and hands
// the command off as it does for its own calls.
type forkCLIScriptConn struct {
	workspacesdk.AgentConn
	starter *forkCLIScriptStarter
}

func (c forkCLIScriptConn) StartProcess(ctx context.Context, req workspacesdk.StartProcessRequest) (workspacesdk.StartProcessResponse, error) {
	return c.starter.start(ctx, c.AgentConn, req)
}

// forkShellExited reports whether the shell of the job of resp exited while
// processes that it started still run.
func forkShellExited(resp workspacesdk.ProcessOutputResponse) bool {
	return resp.Running && resp.DescendantsRunning && resp.ExitCode != nil
}

func (c forkCLIScriptConn) ProcessOutput(ctx context.Context, id string, opts *workspacesdk.ProcessOutputOptions) (workspacesdk.ProcessOutputResponse, error) {
	resp, err := c.AgentConn.ProcessOutput(ctx, id, opts)
	if err != nil {
		c.starter.observeErr(id, err)
		return resp, err
	}
	c.starter.observe(id, resp.ForkProcessJob)
	if forkShellExited(resp) {
		// The shell exited and processes it started still run. The
		// job stays running, but execute waits for the shell, so it
		// returns the exit code and the output now, and the result
		// shows the job.
		resp.Running = false
	}
	return resp, nil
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
