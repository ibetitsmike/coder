package chatd

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/websocket"
)

const (
	// forkCLIUnsentMax bounds the bash calls that the server remembers.
	forkCLIUnsentMax = 4096
	// forkCLIScriptLookupTimeout bounds the lookup of a process whose start
	// may have been sent before, so a connection has time to come back.
	forkCLIScriptLookupTimeout = 30 * time.Second
)

var (
	// errForkCLIScriptGone is a lost call whose process the agent does not know.
	errForkCLIScriptGone = xerrors.New("The server lost this call before it got the result, and the workspace agent does not know its process. " +
		"The command may have run, in part or in full, and its output is lost. The server did not start it again. " +
		"Check what the command already did before you run it again.")
	// errForkCLIScriptUnknown is a lost call whose process the server cannot read.
	errForkCLIScriptUnknown = xerrors.New("The server lost this call before it got the result, and it cannot reach the process on the workspace agent. " +
		"The command may have run or may still run. The server did not start it again. " +
		"Check what the command already did and whether it still runs before you run it again.")
)

// forkCLIUnsentCall says whether a bash call was sent to an agent, as of one
// generation attempt.
type forkCLIUnsentCall struct {
	unsent           bool
	history, attempt int64
}

// forkCLIUnsentCalls remembers, by agent tool call ID, the bash calls that
// this server ran and did not send. A later attempt of a call it does not
// know looks the process up on the agent. The zero value is ready to use.
type forkCLIUnsentCalls struct {
	mu    sync.Mutex
	calls forkCLICappedMap[uuid.UUID, forkCLIUnsentCall]
}

// begin records that an attempt on a history version runs the call. The call
// is unsent when first says that no attempt ran its step before, or when the
// attempt right before this one left it unsent on this server.
func (m *forkCLIUnsentCalls) begin(id uuid.UUID, history, attempt int64, first bool) (unsent bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	prev, _ := m.calls.get(id)
	unsent = first || prev.unsent && prev.history == history && prev.attempt+1 == attempt
	m.calls.put(id, forkCLIUnsentCall{unsent: unsent, history: history, attempt: attempt}, forkCLIUnsentMax)
	return unsent
}

// take reports whether the call is unsent and marks it sent, so only one
// caller sends it. giveBack undoes a take whose caller sent nothing.
func (m *forkCLIUnsentCalls) take(id uuid.UUID) (giveBack func(), ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	call, _ := m.calls.get(id)
	if !call.unsent {
		return nil, false
	}
	m.calls.put(id, forkCLIUnsentCall{}, forkCLIUnsentMax)
	return func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.calls.put(id, call, forkCLIUnsentMax)
	}, true
}

// begin records the attempt that runs bash call id. The first attempt on a
// history that ends with the call's message is the first run of the step: a
// later message moves the history version, and context messages wait until
// every call has its result. refuse answers a call that the server cannot
// send: with the reason, or, when an earlier attempt may have sent it, as a
// call whose outcome is unknown.
func (st *forkCLIScriptStep) begin(ctx context.Context, id uuid.UUID) (refuse func(reason string) fantasy.ToolResponse) {
	first := false
	for _, msg := range st.prepared.Messages {
		if msg.ID == st.messageID {
			first = st.attempt.number == 1 && msg.Revision == st.input.HistoryVersion
		}
	}
	if st.s.server.forkCLIUnsent.begin(id, st.input.HistoryVersion, st.attempt.number, first) {
		return fantasy.NewTextErrorResponse
	}
	return func(reason string) fantasy.ToolResponse {
		return st.unknownResult(ctx, id, errForkCLIScriptUnknown, xerrors.New(reason))
	}
}

// forkCLISendingConn records that a bridged dial succeeded. The start goes
// out right after it, so from then on the agent may have it.
type forkCLISendingConn struct {
	workspacesdk.ForkBridgedConn
	sent *bool
}

func (c forkCLISendingConn) ForkDialBridgedProcess(ctx context.Context) (*websocket.Conn, error) {
	ws, err := c.ForkBridgedConn.ForkDialBridgedProcess(ctx)
	if err == nil {
		*c.sent = true
	}
	return ws, err
}

// takeOver answers a start that may have been sent before, by this server or
// another one. A process the agent knows is taken over, without tool access.
// Otherwise the outcome is unknown, and nothing starts. The read runs under
// the bash call's context, because the start's context may have ended.
func (r *forkCLIScriptStarter) takeOver(conn workspacesdk.AgentConn) (workspacesdk.StartProcessResponse, error) {
	id := r.dispatcher.Scope.ProcessID
	ctx, cancel := context.WithTimeout(r.ctx, forkCLIScriptLookupTimeout)
	defer cancel()
	resp, err := conn.ProcessOutput(ctx, id, nil)
	if err == nil {
		r.replayed, r.processID, r.shell = true, id, resp.Shell
		return workspacesdk.StartProcessResponse{ID: id, Shell: resp.Shell}, nil
	}
	r.unknown, r.unknownCause = errForkCLIScriptUnknown, err
	var sdkErr *codersdk.Error
	if errors.As(err, &sdkErr) && sdkErr.StatusCode() == http.StatusNotFound {
		r.unknown = errForkCLIScriptGone
	}
	return workspacesdk.StartProcessResponse{}, r.unknown
}

// unknownResult is the result of a bash call whose outcome is unknown. It
// logs the outcome, unless ctx ended and the step commits no result.
func (st *forkCLIScriptStep) unknownResult(ctx context.Context, id uuid.UUID, unknown, cause error) fantasy.ToolResponse {
	if ctx.Err() == nil {
		st.s.opts.Logger.Info(ctx, "the outcome of a bash call is unknown",
			slog.F("chat_id", st.prepared.Chat.ID), slog.F("process_id", id),
			slog.F("process_not_found", errors.Is(unknown, errForkCLIScriptGone)),
			slog.F("generation_attempt", st.attempt.number), slog.Error(cause))
	}
	data, err := json.Marshal(chattool.ExecuteResult{ExitCode: -1, Error: unknown.Error()})
	if err != nil {
		return fantasy.NewTextErrorResponse(unknown.Error())
	}
	return fantasy.NewTextResponse(string(data))
}
