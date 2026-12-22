package agenttoolcall

// This file is fork code: it lets the bridged process route of the
// fork-cli-tools experiment claim a tool call without going through
// Middleware, because the tool call ID comes in the first websocket message
// and not in a header. Upstream does not have it.

import (
	"context"
	"net/http/httptest"
	"sync"

	"github.com/google/uuid"

	"github.com/coder/coder/v2/coderd/httpapi"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
)

// ClaimState tells what ForkClaim found.
type ClaimState int

const (
	// ClaimNew means the caller owns the tool call and must call
	// Claim.Finish once.
	ClaimNew ClaimState = iota
	// ClaimExisting means an earlier request owns the tool call. Claim.Wait
	// returns its response.
	ClaimExisting
	// ClaimCanceled means the tool call was canceled. The Claim is nil.
	ClaimCanceled
)

// Claim is one tool call entry claimed by ForkClaim.
type Claim struct {
	e    *entry
	once sync.Once
}

// ForkClaim claims tool call id of chat chatID the way Middleware does for
// a request with the tool call header. A request with that header for the
// same tool call then waits for the response that Finish saves, and a
// cancel waits for Finish before it stops the work.
func (t *Table) ForkClaim(chatID, id uuid.UUID) (*Claim, ClaimState) {
	k := key{chatID: chatID, id: id}
	t.mu.Lock()
	defer t.mu.Unlock()
	e, found := t.entries[k]
	if found {
		e.expiresAt = t.clock.Now().Add(forgetAfter)
		if e.canceled || e.done == nil {
			return nil, ClaimCanceled
		}
		return &Claim{e: e}, ClaimExisting
	}
	e = &entry{done: make(chan struct{})}
	t.add(k, e)
	return &Claim{e: e}, ClaimNew
}

// Finish saves status and the JSON of v as the response of the tool call
// and releases its waiters. Only the first call has an effect, so a caller
// can defer a 500 and call Finish again with the real response.
func (c *Claim) Finish(ctx context.Context, status int, v any) {
	c.once.Do(func() {
		rec := httptest.NewRecorder()
		httpapi.Write(ctx, rec, status, v)
		c.e.resp = savedResponse(rec)
		close(c.e.done)
	})
}

// Wait returns the saved response of the tool call once it is finished.
func (c *Claim) Wait(ctx context.Context) (workspacesdk.CancelToolCallResponse, error) {
	select {
	case <-c.e.done:
		return c.e.resp, nil
	case <-ctx.Done():
		return workspacesdk.CancelToolCallResponse{}, ctx.Err()
	}
}
