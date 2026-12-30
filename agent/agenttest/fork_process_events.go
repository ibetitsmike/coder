package agenttest

// This file is fork code: it fakes the Agent API RPC that reports the
// process events of chats. Upstream does not have it.

import (
	"context"

	"google.golang.org/protobuf/types/known/timestamppb"

	agentproto "github.com/coder/coder/v2/agent/proto"
)

type forkFakeAgentAPI struct {
	processEvents    []*agentproto.ReportChatProcessEventsRequest
	processEventsErr func(*agentproto.ReportChatProcessEventsRequest) error
	processEventsFn  func(context.Context, *agentproto.ReportChatProcessEventsRequest) (*agentproto.ReportChatProcessEventsResponse, error)
}

// ReportChatProcessEvents records req and acks it at the current time. With
// an error func set, it returns what the func returns for req. With a
// handler set, the handler answers req instead of the ack.
func (f *FakeAgentAPI) ReportChatProcessEvents(ctx context.Context, req *agentproto.ReportChatProcessEventsRequest) (*agentproto.ReportChatProcessEventsResponse, error) {
	f.Lock()
	f.fork.processEvents = append(f.fork.processEvents, req)
	if f.fork.processEventsErr != nil {
		if err := f.fork.processEventsErr(req); err != nil {
			f.Unlock()
			return nil, err
		}
	}
	fn := f.fork.processEventsFn
	f.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &agentproto.ReportChatProcessEventsResponse{AckedAt: timestamppb.Now()}, nil
}

// ChatProcessEventReports returns every ReportChatProcessEvents request
// received so far, failed ones included.
func (f *FakeAgentAPI) ChatProcessEventReports() []*agentproto.ReportChatProcessEventsRequest {
	f.Lock()
	defer f.Unlock()
	out := make([]*agentproto.ReportChatProcessEventsRequest, len(f.fork.processEvents))
	copy(out, f.fork.processEvents)
	return out
}

// SetChatProcessEventsError makes ReportChatProcessEvents return what fn
// returns for each request. A nil fn acks every request.
func (f *FakeAgentAPI) SetChatProcessEventsError(fn func(*agentproto.ReportChatProcessEventsRequest) error) {
	f.Lock()
	defer f.Unlock()
	f.fork.processEventsErr = fn
}

// SetChatProcessEventsHandler makes fn answer every ReportChatProcessEvents
// request, outside the lock, so fn can hand the request to a real Agent API.
// A nil fn acks every request.
func (f *FakeAgentAPI) SetChatProcessEventsHandler(fn func(context.Context, *agentproto.ReportChatProcessEventsRequest) (*agentproto.ReportChatProcessEventsResponse, error)) {
	f.Lock()
	defer f.Unlock()
	f.fork.processEventsFn = fn
}

// SetChatProcessEventsHandler sets the handler of the fake Agent API. See
// FakeAgentAPI.SetChatProcessEventsHandler.
func (c *Client) SetChatProcessEventsHandler(fn func(context.Context, *agentproto.ReportChatProcessEventsRequest) (*agentproto.ReportChatProcessEventsResponse, error)) {
	c.fakeAgentAPI.SetChatProcessEventsHandler(fn)
}
