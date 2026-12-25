package chatd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/x/chatd/chathooks"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/quartz"
	"github.com/coder/websocket"
)

// forkCLIBridgeCapabilities are the features of `coder tool` that a script
// can use: a call can be canceled, and --json - reads the input from stdin.
var forkCLIBridgeCapabilities = []forkclitool.Capability{forkclitool.CapabilityCancel, forkclitool.CapabilityStdin}

const (
	// forkCLIBridgeStartTimeout bounds each of the start write and the
	// started read.
	forkCLIBridgeStartTimeout = 10 * time.Second
	// forkCLIBridgeWriteTimeout bounds one response write.
	forkCLIBridgeWriteTimeout = 10 * time.Second
	// forkCLIBridgeFrameOverhead is the room a frame envelope takes on top
	// of its params.
	forkCLIBridgeFrameOverhead = 64 << 10
	// forkCLIBridgeMaxReads bounds the whoami, list and describe requests
	// in flight.
	forkCLIBridgeMaxReads = 4
	// forkCLIBridgeMaxCancels bounds the cancel requests in flight.
	forkCLIBridgeMaxCancels = 4
	// forkCLIBridgeMaxCalls bounds the call requests of one stream.
	forkCLIBridgeMaxCalls = 4096
	// forkCLIBridgeMaxTombstones bounds the request IDs canceled before
	// their call arrived.
	forkCLIBridgeMaxTombstones = 256
	// forkCLIBridgeCancelWait bounds how long a cancel waits for its call.
	forkCLIBridgeCancelWait = 5 * time.Second
)

var (
	// errForkCLIBridgeUnsupported is a start the agent cannot bridge. The
	// caller may start the process without a bridge.
	errForkCLIBridgeUnsupported = xerrors.New("the workspace agent cannot bridge processes")
	// errForkCLIBridgeOutdated is the 404 of an agent without the bridged
	// route.
	errForkCLIBridgeOutdated = xerrors.Errorf("the workspace agent is too old: %w", errForkCLIBridgeUnsupported)
	// errForkCLIBridgePlatform is the 501 of an agent whose platform cannot
	// bridge.
	errForkCLIBridgePlatform = xerrors.Errorf("the workspace agent's platform does not support it: %w", errForkCLIBridgeUnsupported)
	// errForkCLIBridgeVersion is the typed version_mismatch answer of an
	// agent that speaks another bridge version. The agent sends it before
	// it claims the tool call ID, so a start without the bridge is safe.
	errForkCLIBridgeVersion = xerrors.Errorf("the workspace agent speaks another bridge version: %w", errForkCLIBridgeUnsupported)
	// errForkCLIBridgeBusy is a start the agent refused for load. The bash
	// call fails with it and may be retried. It never falls back to a
	// process without a bridge.
	errForkCLIBridgeBusy = forkclitool.NewError(forkclitool.ErrorBusy, "the workspace agent has too many bridged processes; retry the bash call")
	// errForkCLIBridgeCallTimeout cancels a call that ran past
	// Limits.CallTimeoutMS.
	errForkCLIBridgeCallTimeout = xerrors.New("the call ran past the call timeout")
	// errForkCLIBridgeCanceled cancels a call the script canceled.
	errForkCLIBridgeCanceled = xerrors.New("the script canceled the call")
	// errForkCLIBridgeJournal is a start whose journal scope cannot journal
	// the bash call. Nothing started, and a retry fails the same way.
	errForkCLIBridgeJournal = xerrors.New("the script's tool calls cannot be journaled")
)

// forkCLIBridgeRequest starts one bridged bash process.
type forkCLIBridgeRequest struct {
	Conn workspacesdk.ForkBridgedConn
	// Dispatcher runs the calls. Its Scope.ProcessID is the bash call's
	// tool call ID, which the agent uses as the process ID.
	Dispatcher *forkCLIDispatcher
	Process    workspacesdk.StartProcessRequest
	// TTL is how long the script may call tools: the lifetime of the bash
	// call. It is the grant expiry. Each call is also bounded by
	// Limits.CallTimeoutMS.
	TTL    time.Duration
	Limits forkclitool.Limits
	// FullResults sends call results with their attachments. A workspace
	// agent from before attachments decodes results strictly, so without
	// it the bridge sends each attachment as a notice instead.
	FullResults bool
	// Journal claims each call of the script in the nested call journal.
	// It must name the bash call of the grant. Without it the calls run
	// unjournaled.
	Journal *forkCLIJournalScope
}

// forkCLIBridgeReport is what the calls of a bridged process left for the
// turn.
type forkCLIBridgeReport struct {
	// HookResults are the hook results of every call in the order the calls
	// ended.
	HookResults []*chathooks.Result
	Usage       forkCLIScopeUsage
	// Err is the first error that failed the turn.
	Err error
	// Attachments are the files that the calls stored, in the order the
	// calls ended.
	Attachments  []forkclitool.Attachment
	touchedPaths []string
}

type forkCLIBridgeCall struct {
	cancel context.CancelCauseFunc
	done   chan struct{}
	status forkclitool.CallStatus
}

// forkCLIBridge serves the tool calls of one bridged bash process over the
// stream that started it. The agent sends the requests of the process's
// `coder tool` connections, and every call runs through one coordinator
// under the grant minted for the bash call. The stream grants nothing by
// itself: each call is checked against that grant and the current catalog.
type forkCLIBridge struct {
	ws         *websocket.Conn
	dispatcher *forkCLIDispatcher
	clock      quartz.Clock
	grant      forkclitool.Grant
	limits     forkclitool.Limits
	full       bool
	processID  string
	bridged    bool
	replayed   bool
	shell      string

	ctx    context.Context
	cancel context.CancelFunc
	coord  *forkCLICoordinator
	ttl    *quartz.Timer
	done   chan struct{}
	closed sync.Once
	wg     sync.WaitGroup

	mu          sync.Mutex
	frames      map[uint64]bool
	inCalls     int
	inReads     int
	inCancels   int
	callCount   int
	calls       map[uuid.UUID]*forkCLIBridgeCall
	tombstones  map[uuid.UUID]bool
	tombOrder   []uuid.UUID
	hookResults []*chathooks.Result
	touched     []string
	attachments []forkclitool.Attachment
	files       forkCLIFileSlots
}

// startForkCLIBridge starts the bash process on the agent and, when the
// agent bridged it, serves its tool calls until Close. A start the agent
// cannot bridge returns errForkCLIBridgeUnsupported, and only then may the
// caller start the process another way. Any other error means the process
// may or may not have started. A replayed or unbridged start returns a
// bridge that serves nothing. startCtx bounds the dial and the handshake,
// and the bridge serves under ctx.
func startForkCLIBridge(ctx, startCtx context.Context, req forkCLIBridgeRequest) (*forkCLIBridge, error) {
	d := req.Dispatcher
	toolCallID, err := uuid.Parse(d.Scope.ProcessID)
	if err != nil || toolCallID.String() != d.Scope.ProcessID {
		return nil, xerrors.New("the bash call has no tool call ID")
	}
	clock := d.Clock
	if clock == nil {
		clock = quartz.NewReal()
	}
	grant, err := d.mintGrant(d.now().Add(req.TTL))
	if err != nil {
		return nil, xerrors.Errorf("mint grant: %w", err)
	}
	start := forkclitool.BridgedStart{
		Version:      forkclitool.BridgedVersion,
		ToolCallID:   toolCallID,
		BindingID:    uuid.New(),
		Process:      forkclitool.ProcessRequest(req.Process),
		TTLMS:        req.TTL.Milliseconds(),
		Limits:       req.Limits,
		Capabilities: slices.Clone(forkCLIBridgeCapabilities),
	}
	if err := start.Validate(); err != nil {
		return nil, xerrors.Errorf("invalid start: %w", err)
	}
	wantDigest, err := forkclitool.HexLaunchDigest(forkclitool.BridgedLaunch(start, d.Scope.ChatID))
	if err != nil {
		return nil, xerrors.Errorf("launch digest: %w", err)
	}
	payload, err := json.Marshal(start)
	if err != nil {
		return nil, xerrors.Errorf("encode start: %w", err)
	}
	if len(payload) > forkclitool.MaxBridgedStartBytes {
		return nil, xerrors.Errorf("the start exceeds %d bytes", forkclitool.MaxBridgedStartBytes)
	}
	// The coordinator is built before the dial, so a journal scope that
	// cannot journal this bash call starts nothing.
	// The post tool use hooks of a call that ran outlive the bash call and
	// end only with ctx, the script's context.
	serveCtx, cancelServe := context.WithCancel(context.WithValue(ctx, forkCLIHookScopeKey{}, ctx))
	serving := false
	defer func() {
		if !serving {
			cancelServe()
		}
	}()
	coord := newForkCLICoordinator(serveCtx, d, grant, req.Limits.MaxConcurrentCalls)
	if req.Journal != nil {
		coord, err = newForkCLIJournaledCoordinator(serveCtx, d, grant, req.Limits.MaxConcurrentCalls, req.Journal)
		if err != nil {
			return nil, xerrors.Errorf("%v: %w", err, errForkCLIBridgeJournal)
		}
	}

	ws, err := req.Conn.ForkDialBridgedProcess(startCtx)
	if err != nil {
		var sdkErr *codersdk.Error
		if errors.As(err, &sdkErr) {
			switch sdkErr.StatusCode() {
			case http.StatusNotFound:
				return nil, xerrors.Errorf("dial bridged process: %v: %w", err, errForkCLIBridgeOutdated)
			case http.StatusNotImplemented:
				return nil, xerrors.Errorf("dial bridged process: %v: %w", err, errForkCLIBridgePlatform)
			case http.StatusServiceUnavailable:
				return nil, errForkCLIBridgeBusy
			}
		}
		return nil, xerrors.Errorf("dial bridged process: %w", err)
	}
	started, err := forkCLIBridgeHandshake(startCtx, ws, payload)
	if err != nil {
		_ = ws.Close(websocket.StatusProtocolError, "no start")
		return nil, err
	}
	if started.Error != nil {
		_ = ws.Close(websocket.StatusNormalClosure, "")
		return nil, xerrors.Errorf("the agent refused the start: %w", started.Error)
	}
	var violation string
	switch {
	case started.ProcessID != toolCallID.String():
		violation = "the agent started another process"
	case started.Replayed && (started.Bridged || started.LaunchDigest != ""):
		violation = "a replayed process cannot be bridged"
	case !started.Replayed && started.LaunchDigest != wantDigest:
		violation = "the agent started another launch"
	}
	if violation != "" {
		_ = ws.Close(websocket.StatusPolicyViolation, "invalid started")
		return nil, xerrors.New(violation)
	}

	b := &forkCLIBridge{
		ws:         ws,
		dispatcher: d,
		clock:      clock,
		grant:      grant,
		limits:     req.Limits,
		full:       req.FullResults,
		processID:  started.ProcessID,
		bridged:    started.Bridged,
		replayed:   started.Replayed,
		shell:      started.Shell,
		done:       make(chan struct{}),
		frames:     make(map[uint64]bool),
		calls:      make(map[uuid.UUID]*forkCLIBridgeCall),
		tombstones: make(map[uuid.UUID]bool),
	}
	if !started.Bridged {
		b.closed.Do(func() {
			_ = ws.Close(websocket.StatusNormalClosure, "")
			close(b.done)
		})
		return b, nil
	}
	ws.SetReadLimit(req.Limits.MaxRequestBytes + forkCLIBridgeFrameOverhead)
	serving = true
	b.ctx, b.cancel = serveCtx, cancelServe
	b.coord = coord
	b.ttl = clock.AfterFunc(clock.Until(grant.ExpiresAt), func() {
		b.closeWith(websocket.StatusNormalClosure, "the bash call ended")
	}, "forkcli", "bridge", "ttl")
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		b.read()
	}()
	return b, nil
}

// forkCLIBridgeHandshake writes the start and reads the agent's answer.
// An agent that cannot read the start refuses it before it starts
// anything: it answers with a version_mismatch error in its own version,
// or, as every agent of BridgedVersion does for a start it cannot parse,
// closes the stream with a policy violation. Both are refusals and are not
// tried again with the same start. Only the typed version_mismatch is a
// forkCLIBridgeVersionError, so only it may fall back to a start without
// the bridge. The policy violation is a *forkCLIBridgeUnreadError, so the
// caller may try a start with fewer features.
func forkCLIBridgeHandshake(ctx context.Context, ws *websocket.Conn, payload []byte) (forkclitool.BridgedStarted, error) {
	var started forkclitool.BridgedStarted
	writeCtx, cancel := context.WithTimeout(ctx, forkCLIBridgeStartTimeout)
	err := ws.Write(writeCtx, websocket.MessageText, payload)
	cancel()
	if err != nil {
		return started, xerrors.Errorf("write start: %w", err)
	}
	ws.SetReadLimit(forkclitool.MaxBridgedStartBytes)
	readCtx, cancel := context.WithTimeout(ctx, forkCLIBridgeStartTimeout)
	typ, data, err := ws.Read(readCtx)
	cancel()
	if err != nil {
		var closeErr websocket.CloseError
		if errors.As(err, &closeErr) && closeErr.Code == websocket.StatusPolicyViolation {
			return started, &forkCLIBridgeUnreadError{refusal: forkCLIBridgeStartRefusal("it closed the stream: " + closeErr.Reason)}
		}
		return started, xerrors.Errorf("read started: %w", err)
	}
	if typ != websocket.MessageText {
		return started, xerrors.New("the started message is not text")
	}
	var head struct {
		Version string             `json:"version"`
		Error   *forkclitool.Error `json:"error"`
	}
	if json.Unmarshal(data, &head) == nil && head.Error != nil && head.Error.Code == forkclitool.ErrorVersionMismatch {
		return started, &forkCLIBridgeVersionError{refusal: forkCLIBridgeStartRefusal("it speaks " + strconv.Quote(head.Version) + ": " + head.Error.Message)}
	}
	if err := forkCLIBridgeDecode(data, &started); err != nil {
		return started, xerrors.Errorf("decode started: %w", err)
	}
	if started.Version != forkclitool.BridgedVersion {
		return started, xerrors.Errorf("started version %q is not %s", started.Version, forkclitool.BridgedVersion)
	}
	return started, nil
}

// forkCLIBridgeStartRefusal is the refusal of a start the agent could not
// read.
func forkCLIBridgeStartRefusal(detail string) *forkclitool.Error {
	return forkclitool.NewError(forkclitool.ErrorVersionMismatch,
		"the workspace agent refused the start of tool bridge "+forkclitool.BridgedVersion+
			" and started nothing ("+detail+"); the agent and this server speak different bridge versions")
}

// forkCLIBridgeUnreadError is the refusal of an agent that closed the stream
// on a start it could not parse, such as an agent from before #723 that
// does not know ProcessRequest.Shell. It unwraps to the refusal.
type forkCLIBridgeUnreadError struct {
	refusal *forkclitool.Error
}

func (e *forkCLIBridgeUnreadError) Error() string { return e.refusal.Error() }

func (e *forkCLIBridgeUnreadError) Unwrap() error { return e.refusal }

// forkCLIBridgeVersionError is the refusal of an agent that answered with a
// typed version_mismatch. It is both the refusal and errForkCLIBridgeVersion.
type forkCLIBridgeVersionError struct {
	refusal *forkclitool.Error
}

func (e *forkCLIBridgeVersionError) Error() string { return e.refusal.Error() }

func (e *forkCLIBridgeVersionError) Unwrap() []error {
	return []error{e.refusal, errForkCLIBridgeVersion}
}

// forkCLIBridgeDecode decodes one frame payload, refusing unknown keys and
// trailing data.
func forkCLIBridgeDecode(data []byte, v any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(v); err != nil {
		return err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return xerrors.New("trailing data")
	}
	return nil
}

// ProcessID is the agent process ID of the bash call.
func (b *forkCLIBridge) ProcessID() string { return b.processID }

// Bridged reports whether the process can call tools.
func (b *forkCLIBridge) Bridged() bool { return b.bridged }

// Replayed reports whether the process came from an earlier start of the
// same bash call.
func (b *forkCLIBridge) Replayed() bool { return b.replayed }

// Shell is the shell the agent reported for a start that named one, or "".
func (b *forkCLIBridge) Shell() string { return b.shell }

// Done is closed when the stream has closed.
func (b *forkCLIBridge) Done() <-chan struct{} { return b.done }

// Close ends tool access for the process, waits for every call it started
// and reports what they left. It is the one place that decides how long a
// script may call tools: access ends when the bash call's handler returns,
// even when the process keeps running. The process itself is not touched.
func (b *forkCLIBridge) Close() forkCLIBridgeReport {
	if b.coord == nil {
		return forkCLIBridgeReport{}
	}
	b.ttl.Stop()
	b.closeWith(websocket.StatusNormalClosure, "the bash call ended")
	b.wg.Wait()
	usage := b.coord.Close()
	b.mu.Lock()
	defer b.mu.Unlock()
	return forkCLIBridgeReport{
		HookResults:  slices.Clone(b.hookResults),
		Usage:        usage,
		Err:          b.coord.Err(),
		Attachments:  slices.Clone(b.attachments),
		touchedPaths: slices.Clone(b.touched),
	}
}

// closeWith ends the calls first, so none starts after the stream is gone,
// and then closes the stream.
func (b *forkCLIBridge) closeWith(code websocket.StatusCode, reason string) {
	b.closed.Do(func() {
		b.cancel()
		_ = b.ws.Close(code, reason)
		close(b.done)
	})
}

func (b *forkCLIBridge) read() {
	for {
		// Close unblocks the read. A canceled context would end the
		// stream without a close handshake.
		typ, data, err := b.ws.Read(context.Background())
		if err != nil {
			b.closeWith(websocket.StatusGoingAway, "the stream ended")
			return
		}
		if typ != websocket.MessageText {
			b.closeWith(websocket.StatusPolicyViolation, "frames are text")
			return
		}
		frame, err := forkclitool.UnmarshalFrame(data)
		if err != nil || !frame.Request() {
			b.closeWith(websocket.StatusPolicyViolation, "invalid frame")
			return
		}
		if !b.serve(frame) {
			b.closeWith(websocket.StatusPolicyViolation, "duplicate frame ID")
			return
		}
	}
}

// serve answers one request. Requests are admitted in the order the agent
// sent them, so a cancel always finds a call sent before it. It reports
// false for a frame ID that is still in flight.
func (b *forkCLIBridge) serve(frame forkclitool.Frame) bool {
	refuse := func(code forkclitool.ErrorCode, message string) bool {
		b.respond(frame.ID, nil, forkclitool.NewError(code, message))
		return true
	}
	var (
		version string
		run     func() (any, *forkclitool.Error)
		// admit, when set, runs with b.mu held and returns either run or
		// an immediate answer.
		admit   func() (func() (any, *forkclitool.Error), any, *forkclitool.Error)
		counter *int
		limit   int
	)
	switch frame.Method {
	case forkclitool.MethodHello:
		return refuse(forkclitool.ErrorUsage, "the relay answers hello")
	case forkclitool.MethodWhoami:
		var req forkclitool.WhoamiRequest
		if forkCLIBridgeDecode(frame.Params, &req) != nil {
			return refuse(forkclitool.ErrorUsage, "invalid request")
		}
		version, run, counter, limit = req.Version, b.whoami, &b.inReads, forkCLIBridgeMaxReads
	case forkclitool.MethodList:
		var req forkclitool.ListRequest
		if forkCLIBridgeDecode(frame.Params, &req) != nil {
			return refuse(forkclitool.ErrorUsage, "invalid request")
		}
		version, run, counter, limit = req.Version, b.list, &b.inReads, forkCLIBridgeMaxReads
	case forkclitool.MethodDescribe:
		var req forkclitool.DescribeRequest
		if forkCLIBridgeDecode(frame.Params, &req) != nil {
			return refuse(forkclitool.ErrorUsage, "invalid request")
		}
		version, counter, limit = req.Version, &b.inReads, forkCLIBridgeMaxReads
		run = func() (any, *forkclitool.Error) { return b.describe(req.Name) }
	case forkclitool.MethodCall:
		var req forkclitool.CallRequest
		if forkCLIBridgeDecode(frame.Params, &req) != nil || len(req.Input) == 0 {
			return refuse(forkclitool.ErrorUsage, "invalid request")
		}
		version, counter, limit = req.Version, &b.inCalls, b.limits.MaxConcurrentCalls
		req, secretRefused := forkCLISecretCall(b.ctx, req)
		admit = func() (func() (any, *forkclitool.Error), any, *forkclitool.Error) {
			if secretRefused != nil {
				return nil, *secretRefused, nil
			}
			return b.admitCall(req)
		}
	case forkclitool.MethodCancel:
		var req forkclitool.CancelRequest
		if forkCLIBridgeDecode(frame.Params, &req) != nil {
			return refuse(forkclitool.ErrorUsage, "invalid request")
		}
		version, counter, limit = req.Version, &b.inCancels, forkCLIBridgeMaxCancels
		admit = func() (func() (any, *forkclitool.Error), any, *forkclitool.Error) { return b.admitCancel(req) }
	default:
		return refuse(forkclitool.ErrorUsage, "unknown method")
	}
	if version != forkclitool.Version {
		return refuse(forkclitool.ErrorVersionMismatch, "the bridge needs "+forkclitool.Version)
	}

	b.mu.Lock()
	if b.frames[frame.ID] {
		b.mu.Unlock()
		return false
	}
	if *counter >= limit {
		b.mu.Unlock()
		return refuse(forkclitool.ErrorBusy, "too many requests of this script are in flight")
	}
	if admit != nil {
		var (
			immediate any
			refusal   *forkclitool.Error
		)
		run, immediate, refusal = admit()
		if run == nil {
			b.mu.Unlock()
			b.respond(frame.ID, immediate, refusal)
			return true
		}
	}
	b.frames[frame.ID] = true
	*counter++
	b.wg.Add(1)
	b.mu.Unlock()

	go func() {
		defer b.wg.Done()
		result, refusal := run()
		b.mu.Lock()
		delete(b.frames, frame.ID)
		*counter--
		b.mu.Unlock()
		b.respond(frame.ID, result, refusal)
	}()
	return true
}

// admitCall registers a call. It runs with b.mu held. It returns either the
// call to run or an immediate answer.
func (b *forkCLIBridge) admitCall(req forkclitool.CallRequest) (func() (any, *forkclitool.Error), any, *forkclitool.Error) {
	if b.callCount >= forkCLIBridgeMaxCalls {
		return nil, nil, forkclitool.NewError(forkclitool.ErrorGrantExpired, "the bash call has reached its call limit")
	}
	// A request ID in use keeps its call, so a cancel always reaches the
	// call that runs.
	if req.RequestID != uuid.Nil && b.calls[req.RequestID] != nil {
		return nil, forkclitool.CallResult{
			Version:   forkclitool.Version,
			RequestID: req.RequestID,
			ToolID:    req.ToolID,
			Status:    forkclitool.CallError,
			Error:     forkclitool.NewError(forkclitool.ErrorInvalidInput, "the request ID was already used"),
		}, nil
	}
	b.callCount++
	inv := forkCLIInvocation{RequestID: req.RequestID, ToolID: req.ToolID, Input: req.Input, NoAttach: req.NoAttach, Files: &b.files}
	if b.tombstones[req.RequestID] {
		return nil, forkclitool.CallResult{
			Version:   forkclitool.Version,
			RequestID: req.RequestID,
			ToolID:    req.ToolID,
			Status:    forkclitool.CallCanceled,
			Error:     forkclitool.NewError(forkclitool.ErrorCanceled, "the call was canceled before it started"),
		}, nil
	}
	ctx, cancel := context.WithCancelCause(b.ctx)
	var call *forkCLIBridgeCall
	if req.RequestID != uuid.Nil {
		call = &forkCLIBridgeCall{cancel: cancel, done: make(chan struct{})}
		b.calls[req.RequestID] = call
	}
	return func() (any, *forkclitool.Error) {
		defer cancel(nil)
		timeout := time.Duration(b.limits.CallTimeoutMS) * time.Millisecond
		timer := b.clock.AfterFunc(timeout, func() { cancel(errForkCLIBridgeCallTimeout) }, "forkcli", "bridge", "call")
		out := b.coord.Call(ctx, inv)
		timer.Stop()
		if errors.Is(context.Cause(ctx), errForkCLIBridgeCallTimeout) {
			switch out.Result.Status {
			case forkclitool.CallCanceled:
				out.Result.Error = forkclitool.NewError(forkclitool.ErrorTimeout, "the call timed out before it started")
			case forkclitool.CallUncertain:
				out.Result.Error = forkclitool.NewError(forkclitool.ErrorTimeout, "the call timed out after it started; its effects may already have happened")
			}
		}
		attachments := out.Result.Attachments
		if !b.full {
			out.Result = forkCLISummarizedResult(out.Result)
		}
		if encoded, err := json.Marshal(out.Result); err != nil || int64(len(encoded)) > b.limits.MaxResultBytes {
			out.Result = forkclitool.CallResult{
				Version:   forkclitool.Version,
				RequestID: inv.RequestID,
				ToolID:    inv.ToolID,
				Status:    forkclitool.CallUncertain,
				Error:     forkclitool.NewError(forkclitool.ErrorUncertain, "the call ran, and its result exceeds the result limit"),
			}
		}
		// The outcome counts for the turn even when the response cannot be
		// written.
		b.mu.Lock()
		b.hookResults = append(b.hookResults, out.HookResults...)
		b.touched = append(b.touched, out.touchedPaths...)
		b.attachments = append(b.attachments, attachments...)
		if call != nil {
			call.status = out.Result.Status
			close(call.done)
		}
		b.mu.Unlock()
		return out.Result, nil
	}, nil, nil
}

// forkCLISummarizedResult is the form of result that a bridge without
// full results sends. The journal keeps the full result and a replay
// builds this form again, so the form follows the bridge and not the run
// that stored the result. Each attachment becomes a notice that names the
// file, and the status stays the same.
func forkCLISummarizedResult(result forkclitool.CallResult) forkclitool.CallResult {
	if len(result.Attachments) == 0 {
		return result
	}
	notices := slices.Clone(result.Notices)
	for _, attachment := range result.Attachments {
		notices = append(notices, attachment.Summary())
	}
	result.Notices = notices
	result.Attachments = nil
	return result
}

// admitCancel cancels a call. It runs with b.mu held. A request ID that
// has no call yet is remembered, so its call never runs.
func (b *forkCLIBridge) admitCancel(req forkclitool.CancelRequest) (func() (any, *forkclitool.Error), any, *forkclitool.Error) {
	switch {
	case req.RequestID == uuid.Nil,
		!slices.Contains([]forkclitool.CancelReason{forkclitool.CancelSignal, forkclitool.CancelTurnInterrupt, forkclitool.CancelTimeout, forkclitool.CancelGrantRevoked}, req.Reason):
		return nil, nil, forkclitool.NewError(forkclitool.ErrorUsage, "invalid cancel request")
	}
	result := forkclitool.CancelResult{Version: forkclitool.Version, RequestID: req.RequestID, Status: forkclitool.CallCanceled}
	call := b.calls[req.RequestID]
	if call == nil {
		if !b.tombstones[req.RequestID] {
			if len(b.tombOrder) >= forkCLIBridgeMaxTombstones {
				delete(b.tombstones, b.tombOrder[0])
				b.tombOrder = b.tombOrder[1:]
			}
			b.tombstones[req.RequestID] = true
			b.tombOrder = append(b.tombOrder, req.RequestID)
		}
		return nil, result, nil
	}
	return func() (any, *forkclitool.Error) {
		call.cancel(errForkCLIBridgeCanceled)
		timer := b.clock.NewTimer(forkCLIBridgeCancelWait, "forkcli", "bridge", "cancel")
		defer timer.Stop()
		select {
		case <-call.done:
		case <-timer.C:
		case <-b.ctx.Done():
		}
		b.mu.Lock()
		defer b.mu.Unlock()
		select {
		case <-call.done:
			result.Status = call.status
		default:
			result.Status = forkclitool.CallUncertain
		}
		return result, nil
	}, nil, nil
}

// readSnapshot checks the grant and the catalog for a read request.
func (b *forkCLIBridge) readSnapshot() (*forkCLISnapshot, *forkclitool.Error) {
	if refusal := b.dispatcher.checkGrant(b.grant); refusal != nil {
		return nil, refusal
	}
	snap, err := b.dispatcher.snapshot()
	if err != nil {
		b.dispatcher.Logger.Warn(b.ctx, "read script tool catalog", slog.Error(err))
		return nil, forkclitool.NewError(forkclitool.ErrorInternal, "the tool catalog could not be read")
	}
	if snap.digest != b.grant.PolicyDigest {
		return nil, forkclitool.NewError(forkclitool.ErrorGrantExpired, "the tools or policy of the chat changed since the grant was issued")
	}
	return snap, nil
}

func (b *forkCLIBridge) whoami() (any, *forkclitool.Error) {
	if _, refusal := b.readSnapshot(); refusal != nil {
		return nil, refusal
	}
	return forkclitool.Whoami{
		Version:      forkclitool.Version,
		Grant:        b.grant,
		Capabilities: slices.Clone(forkCLIBridgeCapabilities),
	}, nil
}

// listed returns the entries a script sees: those it may call and those it
// must run as the only foreground command.
func forkCLIBridgeListed(snap *forkCLISnapshot) []forkclitool.ToolSummary {
	var tools []forkclitool.ToolSummary
	for i, entry := range snap.catalog.Entries {
		refusal := snap.refusals[i]
		route, control := snap.controlRoute(i)
		disposition := forkclitool.Disposition(entry.Disposition)
		switch {
		case refusal == nil:
		case refusal.Code == forkclitool.ErrorStandalone:
			disposition = forkclitool.DispositionStandaloneCLI
		case control && route == forkCLIControlClient:
			// A script may not call a dynamic tool, but its client runs
			// one standalone call, so the model must be able to find it.
			disposition = forkclitool.DispositionStandaloneCLI
		default:
			continue
		}
		summary, _, _ := strings.Cut(entry.Tool.Info().Description, "\n")
		tools = append(tools, forkclitool.ToolSummary{
			ID:          entry.ID,
			Name:        entry.Name,
			Source:      forkclitool.Source(entry.Source),
			Disposition: disposition,
			Summary:     summary,
			Deferred:    entry.Deferred,
		})
	}
	slices.SortFunc(tools, func(a, b forkclitool.ToolSummary) int {
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return tools
}

func (b *forkCLIBridge) list() (any, *forkclitool.Error) {
	snap, refusal := b.readSnapshot()
	if refusal != nil {
		return nil, refusal
	}
	return forkCLIListResult(snap), nil
}

// forkCLIListResult answers list from the snapshot.
func forkCLIListResult(snap *forkCLISnapshot) forkclitool.ListResult {
	tools := forkCLIBridgeListed(snap)
	if tools == nil {
		tools = []forkclitool.ToolSummary{}
	}
	return forkclitool.ListResult{Version: forkclitool.Version, Tools: tools}
}

func (b *forkCLIBridge) describe(name string) (any, *forkclitool.Error) {
	snap, refusal := b.readSnapshot()
	if refusal != nil {
		return nil, refusal
	}
	result, refusal := forkCLIDescribeResult(snap, name)
	if refusal != nil {
		return nil, refusal
	}
	return result, nil
}

// forkCLIDescribeResult answers describe from the snapshot.
func forkCLIDescribeResult(snap *forkCLISnapshot, name string) (forkclitool.DescribeResult, *forkclitool.Error) {
	for _, summary := range forkCLIBridgeListed(snap) {
		if summary.Name != name {
			continue
		}
		for _, entry := range snap.catalog.Entries {
			if entry.ID != summary.ID {
				continue
			}
			schema, err := forkCLIInputSchema(entry.Tool)
			if err != nil {
				return forkclitool.DescribeResult{}, forkclitool.NewError(forkclitool.ErrorInternal, "the input schema could not be read")
			}
			return forkclitool.DescribeResult{
				Version:     forkclitool.Version,
				Tool:        summary,
				Description: entry.Tool.Info().Description,
				InputSchema: schema,
			}, nil
		}
	}
	return forkclitool.DescribeResult{}, forkclitool.NewError(forkclitool.ErrorUnknownTool, "no tool named "+name+" is available in this chat")
}

// respond writes the response to frame id. A response that cannot be
// written ends the stream.
func (b *forkCLIBridge) respond(id uint64, result any, refusal *forkclitool.Error) {
	frame := forkclitool.Frame{Version: forkclitool.Version, ID: id, Error: refusal}
	if refusal == nil {
		encoded, err := json.Marshal(result)
		switch {
		case err != nil:
			frame.Error = forkclitool.NewError(forkclitool.ErrorInternal, "the result could not be encoded")
		case int64(len(encoded)) > b.limits.MaxResultBytes:
			frame.Error = forkclitool.NewError(forkclitool.ErrorTooLarge, "the result exceeds the result limit")
		default:
			frame.Result = encoded
		}
	}
	line, err := forkclitool.MarshalFrame(frame)
	if err != nil {
		b.closeWith(websocket.StatusInternalError, "invalid response")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), forkCLIBridgeWriteTimeout)
	defer cancel()
	if err := b.ws.Write(ctx, websocket.MessageText, line); err != nil {
		b.closeWith(websocket.StatusInternalError, "the response could not be written")
	}
}
