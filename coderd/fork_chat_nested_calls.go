package coderd

// This file is fork code: it serves the nested call journal of the coder
// tool CLI. registerForkChatRoutes mounts these handlers.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/httpapi"
	"github.com/coder/coder/v2/coderd/httpmw"
	"github.com/coder/coder/v2/coderd/x/chatd/forkclijournal"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/websocket"
)

const (
	chatNestedCallsDefaultLimit = 50
	// chatNestedCallsWatchBatch bounds the events one read of a watch sends.
	chatNestedCallsWatchBatch = 100
	// chatNestedCallsWatchPoll is how often a watch reads new events. The
	// journal publishes no change events, so a watch polls.
	chatNestedCallsWatchPoll = time.Second
)

// chatNestedCallsPage is the decoded NextPage of a snapshot. It carries the
// cursor of the first page, so every page of one snapshot answers with it.
type chatNestedCallsPage struct {
	Cursor    int64     `json:"c"`
	CreatedAt time.Time `json:"t"`
	RequestID uuid.UUID `json:"r"`
}

func encodeChatNestedCallsPage(p chatNestedCallsPage) string {
	raw, _ := json.Marshal(p)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeChatNestedCallsPage(s string) (chatNestedCallsPage, error) {
	var p chatNestedCallsPage
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return p, err
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return p, err
	}
	if p.Cursor < 0 || p.RequestID == uuid.Nil {
		return p, xerrors.New("invalid page")
	}
	return p, nil
}

func (api *API) chatNestedCallJournal() *forkclijournal.Journal {
	return forkclijournal.New(api.Database, api.Clock, 0)
}

// @Summary List the nested calls of a chat
// @ID list-the-nested-calls-of-a-chat
// @Security CoderSessionToken
// @Produce json
// @Tags Chats
// @Param chat path string true "Chat ID" format(uuid)
// @Param page query string false "Next page of the page before"
// @Param limit query int false "Page size, 1 to 200"
// @Success 200 {object} codersdk.ChatNestedCallSnapshot
// @Router /api/v2/chats/fork/{chat}/nested-calls [get]
// @x-apidocgen {"skip": true}
// @Description Returns a page of the calls that commands of the chat made
// @Description through the coder tool CLI, with the cursor to watch after.
func (api *API) listChatNestedCalls(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	chat := httpmw.ChatParam(r)

	limit := chatNestedCallsDefaultLimit
	if s := r.URL.Query().Get("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > forkclijournal.MaxSnapshotLimit {
			httpapi.Write(ctx, rw, http.StatusBadRequest, codersdk.Response{
				Message: "Invalid limit.",
				Detail:  "The limit must be a number from 1 to " + strconv.Itoa(forkclijournal.MaxSnapshotLimit) + ".",
			})
			return
		}
		limit = n
	}
	var after forkclijournal.Page
	var first *chatNestedCallsPage
	if s := r.URL.Query().Get("page"); s != "" {
		p, err := decodeChatNestedCallsPage(s)
		if err != nil {
			httpapi.Write(ctx, rw, http.StatusBadRequest, codersdk.Response{
				Message: "Invalid page.",
				Detail:  err.Error(),
			})
			return
		}
		after = forkclijournal.Page{CreatedAt: p.CreatedAt, RequestID: p.RequestID}
		first = &p
	}

	//nolint:gosec // limit is at most forkclijournal.MaxSnapshotLimit.
	cursor, calls, next, err := api.chatNestedCallJournal().Snapshot(ctx, chat.ID, after, int32(limit))
	if err != nil {
		httpapi.Write(ctx, rw, http.StatusInternalServerError, codersdk.Response{
			Message: "Failed to read the nested calls of the chat.",
			Detail:  err.Error(),
		})
		return
	}
	if first != nil {
		cursor = first.Cursor
	}
	out := codersdk.ChatNestedCallSnapshot{Cursor: cursor, Calls: make([]codersdk.ChatNestedCall, 0, len(calls))}
	for _, c := range calls {
		out.Calls = append(out.Calls, codersdk.ChatNestedCall{
			Key:          c.Key,
			ToolID:       c.ToolID,
			RewrittenBy:  c.RewrittenBy,
			State:        c.State,
			Seq:          c.Seq,
			Associations: c.Associations,
			Input:        c.Input,
			Result:       c.Result,
			UserResult:   c.UserResult,
			Deliveries:   c.Deliveries,
			CreatedAt:    c.CreatedAt,
			FinishedAt:   c.FinishedAt,
		})
	}
	if next != nil {
		out.NextPage = encodeChatNestedCallsPage(chatNestedCallsPage{Cursor: cursor, CreatedAt: next.CreatedAt, RequestID: next.RequestID})
	}
	httpapi.Write(ctx, rw, http.StatusOK, out)
}

// @Summary Watch the nested calls of a chat
// @ID watch-the-nested-calls-of-a-chat
// @Security CoderSessionToken
// @Produce json
// @Tags Chats
// @Param chat path string true "Chat ID" format(uuid)
// @Param after query int true "Cursor to stream events after"
// @Success 200 {object} codersdk.ChatNestedCallEvent
// @Router /api/v2/chats/fork/{chat}/nested-calls/watch [get]
// @x-apidocgen {"skip": true}
// @Description Streams the nested call events of the chat after a cursor
// @Description over a websocket, in order.
func (api *API) watchChatNestedCalls(rw http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	chat := httpmw.ChatParam(r)
	logger := api.Logger.Named("chat_nested_calls_watcher")

	after, err := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	if err != nil || after < 0 {
		httpapi.Write(ctx, rw, http.StatusBadRequest, codersdk.Response{
			Message: "Invalid after.",
			Detail:  "The after cursor must be a number from 0.",
		})
		return
	}
	journal := api.chatNestedCallJournal()
	// Read before accepting, so a failed read answers as an HTTP error.
	events, next, err := journal.Events(ctx, chat.ID, after, chatNestedCallsWatchBatch)
	if err != nil {
		httpapi.Write(ctx, rw, http.StatusInternalServerError, codersdk.Response{
			Message: "Failed to read the nested call events of the chat.",
			Detail:  err.Error(),
		})
		return
	}

	conn, err := websocket.Accept(rw, r, nil)
	if err != nil {
		httpapi.Write(ctx, rw, http.StatusInternalServerError, codersdk.Response{
			Message: "Failed to open the nested call stream.",
			Detail:  err.Error(),
		})
		return
	}
	_ = conn.CloseRead(context.Background())

	ctx, wsNetConn := codersdk.WebsocketNetConn(ctx, conn, websocket.MessageText)
	defer wsNetConn.Close()
	ctx = api.wsWatcher.Watch(ctx, logger, conn)

	encoder := json.NewEncoder(wsNetConn)
	poll := api.Clock.NewTicker(chatNestedCallsWatchPoll, "chat_nested_calls_watch")
	defer poll.Stop()
	for {
		for _, e := range events {
			if err := encoder.Encode(codersdk.ChatNestedCallEvent{Cursor: e.Cursor, Event: e.Event}); err != nil {
				logger.Debug(ctx, "send nested call event", slog.Error(err))
				return
			}
		}
		// A full batch may have more events behind it, so read again
		// without waiting.
		if len(events) < chatNestedCallsWatchBatch {
			select {
			case <-ctx.Done():
				return
			case <-api.ctx.Done():
				return
			case <-poll.C:
			}
		}
		events, next, err = journal.Events(ctx, chat.ID, next, chatNestedCallsWatchBatch)
		if err != nil {
			// The client watches again after the last cursor it handled,
			// so ending the stream loses no event.
			if ctx.Err() == nil {
				logger.Warn(ctx, "read nested call events", slog.F("chat_id", chat.ID), slog.Error(err))
			}
			return
		}
	}
}
