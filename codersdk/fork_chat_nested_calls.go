package codersdk

// This file is fork code: it holds the nested call journal types and client
// methods of the coder tool CLI, so upstream's chats.go stays untouched.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// ChatNestedCall is one call that a command of the chat made through the
// coder tool CLI, with its stored payloads. The payloads are bounded and
// redacted before storage.
type ChatNestedCall struct {
	Key          forkclitool.JournalKey    `json:"key"`
	ToolID       string                    `json:"tool_id"`
	RewrittenBy  string                    `json:"rewritten_by,omitempty"`
	State        forkclitool.EventState    `json:"state"`
	Seq          int64                     `json:"seq"`
	Associations []forkclitool.Association `json:"associations"`
	// Input is empty after the retention purge cleared it.
	Input json.RawMessage `json:"input,omitempty"`
	// Result is empty while the call is open. After the retention purge it
	// keeps only the status and the error code.
	Result *forkclitool.CallResult `json:"result,omitempty"`
	// UserResult is the part of the tool's result that only the user sees.
	// The model and the CLI never get it.
	UserResult json.RawMessage `json:"user_result,omitempty"`
	Deliveries int             `json:"deliveries"`
	CreatedAt  time.Time       `json:"created_at" format:"date-time"`
	FinishedAt *time.Time      `json:"finished_at,omitempty" format:"date-time"`
}

// ChatNestedCallSnapshot is one page of the nested calls of a chat, in the
// order of their assistant messages and then in start order.
type ChatNestedCallSnapshot struct {
	// Cursor is the position to watch events after. Every page of one
	// snapshot carries the cursor of its first page, and a page shows each
	// call at that cursor or after it, so a watch after Cursor misses no
	// change of a call.
	Cursor int64            `json:"cursor"`
	Calls  []ChatNestedCall `json:"calls"`
	// NextPage reads the next page. It is empty on the last page.
	NextPage string `json:"next_page,omitempty"`
}

// ChatNestedCallsRequest selects a page of nested calls. The zero value
// reads the first page of the whole chat at the default size.
type ChatNestedCallsRequest struct {
	// Page is the NextPage of the page before. It keeps the message bounds
	// of the first page, so a request with Page sets neither of them.
	Page string
	// MinMessageID starts at the calls of that assistant message. Zero
	// starts at the oldest call.
	MinMessageID int64
	// BeforeMessageID ends before the calls of that assistant message. Zero
	// reads to the newest call.
	BeforeMessageID int64
	// Limit is the page size, from 1 to 200. Zero uses the default of 50.
	Limit int
}

// ChatNestedCalls returns a page of the nested calls of a chat.
func (c *Client) ChatNestedCalls(ctx context.Context, chatID uuid.UUID, req ChatNestedCallsRequest) (ChatNestedCallSnapshot, error) {
	query := url.Values{}
	if req.Page != "" {
		query.Set("page", req.Page)
	}
	if req.MinMessageID != 0 {
		query.Set("min_message_id", strconv.FormatInt(req.MinMessageID, 10))
	}
	if req.BeforeMessageID != 0 {
		query.Set("before_message_id", strconv.FormatInt(req.BeforeMessageID, 10))
	}
	if req.Limit != 0 {
		query.Set("limit", strconv.Itoa(req.Limit))
	}
	path := fmt.Sprintf("/api/v2/chats/fork/%s/nested-calls", chatID)
	if len(query) > 0 {
		path += "?" + query.Encode()
	}
	return requestJSON[ChatNestedCallSnapshot](ctx, c, http.MethodGet, path, http.StatusOK, nil)
}

// WatchChatNestedCalls streams the nested call events of a chat after a
// cursor, in order. Pass the Cursor of a snapshot first. A client that
// loses the stream watches again after the Cursor of the last event it
// handled, so it misses no event and sees none twice. Callers must close the
// returned io.Closer to release the websocket connection when done.
func (c *Client) WatchChatNestedCalls(ctx context.Context, chatID uuid.UUID, after int64) (<-chan ChatNestedCallEvent, io.Closer, error) {
	conn, err := c.Dial(
		ctx,
		fmt.Sprintf("/api/v2/chats/fork/%s/nested-calls/watch?after=%d", chatID, after),
		&websocket.DialOptions{CompressionMode: websocket.CompressionDisabled},
	)
	if err != nil {
		return nil, nil, err
	}
	conn.SetReadLimit(1 << 20) // 1MiB

	streamCtx, streamCancel := context.WithCancel(ctx)
	events := make(chan ChatNestedCallEvent, 32)

	go func() {
		defer close(events)
		defer streamCancel()
		defer func() {
			_ = conn.Close(websocket.StatusNormalClosure, "")
		}()

		for {
			var event ChatNestedCallEvent
			if err := wsjson.Read(streamCtx, conn, &event); err != nil {
				return
			}
			select {
			case <-streamCtx.Done():
				return
			case events <- event:
			}
		}
	}()

	return events, closeFunc(func() error {
		streamCancel()
		return nil
	}), nil
}

// ChatNestedCallEvent is one event of the nested call stream. Cursor is its
// position among the events of the chat.
type ChatNestedCallEvent struct {
	Cursor int64             `json:"cursor"`
	Event  forkclitool.Event `json:"event"`
	// Call is the call as it is stored when the event is sent, the same view
	// as in a snapshot. Its Seq is that of the event or later. When several
	// events of one call are sent together, only the last one carries it.
	Call *ChatNestedCall `json:"call,omitempty"`
}
