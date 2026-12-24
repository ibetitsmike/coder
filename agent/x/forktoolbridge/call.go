package forktoolbridge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/coder/coder/v2/codersdk/x/forkclitool"
)

const (
	// maxCancelRequests bounds cancel requests in flight on one connection.
	// Cancels have their own slots, so calls in flight never make a cancel
	// busy. One more cancel is busy, so the reader never waits.
	maxCancelRequests = 4
	// maxCalls bounds the calls one Server starts, so the request IDs it
	// remembers stay bounded.
	maxCalls = 4096
	// retainedResults is how many finished calls keep their outcome for a
	// resend. A resend of an older call is uncertain.
	retainedResults = 16
)

type call struct {
	key    callKey
	req    forkclitool.CallRequest
	done   chan struct{}
	result forkclitool.CallResult
	cerr   *forkclitool.Error
}

// callKey identifies the request a RequestID was first sent with.
type callKey struct {
	toolID   string
	noAttach bool
	input    [sha256.Size]byte
}

// forgotten stands in for a finished call whose outcome was dropped.
var forgotten = func() *call {
	cl := &call{done: make(chan struct{}), cerr: forkclitool.NewError(forkclitool.ErrorUncertain, "the call already ran, and its outcome is no longer held")}
	close(cl.done)
	return cl
}()

var cancelReasons = []forkclitool.CancelReason{
	forkclitool.CancelSignal, forkclitool.CancelTurnInterrupt,
	forkclitool.CancelTimeout, forkclitool.CancelGrantRevoked,
}

func (c *conn) handleCancel(params json.RawMessage) (any, *forkclitool.Error) {
	var req forkclitool.CancelRequest
	if cerr := decodeRequest(params, &req); cerr != nil {
		return nil, cerr
	}
	if req.RequestID == uuid.Nil || !slices.Contains(cancelReasons, req.Reason) {
		return nil, forkclitool.NewError(forkclitool.ErrorUsage, "invalid cancel request")
	}
	return readResult(c.s.cfg.Upstream.Cancel(c.ctx, req))
}

func (c *conn) handleCall(params json.RawMessage) (any, *forkclitool.Error) {
	var req forkclitool.CallRequest
	if cerr := decodeRequest(params, &req); cerr != nil {
		return nil, cerr
	}
	if req.RequestID == uuid.Nil || !json.Valid(req.Input) {
		return nil, forkclitool.NewError(forkclitool.ErrorUsage, "invalid call request")
	}
	if _, err := forkclitool.ParseToolID(req.ToolID); err != nil {
		return nil, forkclitool.NewError(forkclitool.ErrorUnknownTool, "invalid tool id")
	}
	var compact bytes.Buffer
	_ = json.Compact(&compact, req.Input)
	req.Input = compact.Bytes()
	cl, cerr := c.s.startCall(req)
	if cerr != nil {
		return nil, cerr
	}
	// forward returns once the Server context ends, so this wait is bounded.
	// A closed connection stops waiting, and the call goes on for a resend.
	select {
	case <-cl.done:
	case <-c.ctx.Done():
		if c.s.ctx.Err() == nil {
			return nil, forkclitool.NewError(forkclitool.ErrorUncertain, "the connection closed before the call ended")
		}
		<-cl.done
	}
	if cl.cerr != nil {
		return nil, cl.cerr
	}
	return cl.result, nil
}

// startCall forwards req, or returns the call already started under its
// RequestID when the request is identical. The same RequestID with another
// request is rejected and never forwarded.
func (s *Server) startCall(req forkclitool.CallRequest) (*call, *forkclitool.Error) {
	key := callKey{toolID: req.ToolID, noAttach: req.NoAttach, input: sha256.Sum256(req.Input)}
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing, ok := s.calls[req.RequestID]; ok {
		if existing != forgotten && existing.key != key {
			return nil, forkclitool.NewError(forkclitool.ErrorInvalidInput, "the request ID belongs to another request")
		}
		return existing, nil
	}
	if s.closed {
		return nil, forkclitool.NewError(forkclitool.ErrorGrantExpired, "the binding has ended")
	}
	if len(s.calls) >= maxCalls {
		return nil, forkclitool.NewError(forkclitool.ErrorGrantExpired, "the binding has reached its call limit")
	}
	if s.inFlight >= s.cfg.Limits.MaxConcurrentCalls {
		return nil, forkclitool.NewError(forkclitool.ErrorBusy, "too many calls in flight")
	}
	cl := &call{key: key, req: req, done: make(chan struct{})}
	s.calls[req.RequestID] = cl
	s.inFlight++
	s.wg.Add(1)
	go s.forward(cl)
	return cl, nil
}

// forward runs a call on the Server's context, so a closed connection does
// not cancel it. A retryable error means the call did not run, so its
// RequestID is forgotten and a resend forwards it again.
func (s *Server) forward(cl *call) {
	defer s.wg.Done()
	ctx, cancel := context.WithCancel(s.ctx)
	timeout := s.cfg.Clock.AfterFunc(time.Duration(s.cfg.Limits.CallTimeoutMS)*time.Millisecond, cancel, "forktoolbridge", "call")
	result, err := s.cfg.Upstream.Call(ctx, cl.req)
	timeout.Stop()
	cancel()
	if err != nil {
		if !errors.As(err, &cl.cerr) {
			cl.cerr = forkclitool.NewError(forkclitool.ErrorUncertain, "the call may have run, and its outcome is unknown")
		}
	} else if raw, err := json.Marshal(result); err != nil || int64(len(raw)) > s.cfg.Limits.MaxResultBytes {
		// A result that cannot be sent is not kept for a resend.
		cl.cerr = forkclitool.NewError(forkclitool.ErrorUncertain, "the call ran, and its result exceeds the result limit")
	} else {
		cl.result = result
	}
	id := cl.req.RequestID
	cl.req = forkclitool.CallRequest{}

	s.mu.Lock()
	s.inFlight--
	if cl.cerr != nil && cl.cerr.Code.Retryable() {
		if s.calls[id] == cl {
			delete(s.calls, id)
		}
	} else {
		s.finished = append(s.finished, id)
		if len(s.finished) > retainedResults {
			s.calls[s.finished[0]] = forgotten
			s.finished = s.finished[1:]
		}
	}
	s.mu.Unlock()
	close(cl.done)
}
