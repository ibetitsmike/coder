package coderd_test

// This file is fork code: acceptance tests for the nested call journal of
// fork issue #720 against the chat paths that ship today.

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/aibridgedtest"
	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/coderd/x/chatd/forkclijournal"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

// nestedProvider records every request the chat daemon sends to the model.
type nestedProvider struct {
	mu          sync.Mutex
	turns       []string
	compactions []string
	titles      []string
}

func (p *nestedProvider) handle(req *chattest.OpenAIRequest) chattest.OpenAIResponse {
	body := string(req.RawBody)
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case !req.Stream:
		p.titles = append(p.titles, body)
		return chattest.OpenAINonStreamingResponse(`{"title": "nested calls"}`)
	case strings.Contains(body, "You are performing a context compaction"):
		p.compactions = append(p.compactions, body)
		return chattest.OpenAIStreamingResponse(chattest.OpenAITextChunks("compaction summary")...)
	default:
		p.turns = append(p.turns, body)
		return chattest.OpenAIStreamingResponse(chattest.OpenAITextChunks("assistant answer")...)
	}
}

func (p *nestedProvider) counts() (turns, compactions int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.turns), len(p.compactions)
}

func (p *nestedProvider) lastTurn() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.turns[len(p.turns)-1]
}

func (p *nestedProvider) lastCompaction() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.compactions[len(p.compactions)-1]
}

func (p *nestedProvider) all() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append(append(append([]string{}, p.turns...), p.compactions...), p.titles...)
}

// TestForkChatNestedCallsAcceptance runs a chat through real turns,
// compaction, clear and edit while its outer bash call has a nested call
// journal. The model sees the flat tool calls and the outer bash call and
// never a nested call, no step makes an extra model call, the journal stays
// visible while its message is in the transcript, and no payload reaches a
// log.
func TestForkChatNestedCallsAcceptance(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitSuperLong)

	provider := &nestedProvider{}
	baseURL := chattest.NewOpenAI(t, provider.handle)
	db, ps := dbtestutil.NewDB(t)
	sink := testutil.NewFakeSink(t)
	logger := sink.Logger()
	client, _, api := newChatClientWithoutAIBridge(t, func(o *coderdtest.Options) {
		o.Database = db
		o.Pubsub = ps
		o.Logger = &logger
	})
	firstUser := coderdtest.CreateFirstUser(t, client.Client)
	model := createChatModelWithBaseURL(t, client, baseURL)
	aibridgedtest.StartTestAIBridgeDaemon(t.Context(), t, api, nil)

	chat, err := client.CreateChat(ctx, codersdk.CreateChatRequest{
		OrganizationID: firstUser.OrganizationID,
		Content:        []codersdk.ChatInputPart{{Type: codersdk.ChatInputPartTypeText, Text: "hello"}},
	})
	require.NoError(t, err)
	coderdtest.WaitForChatSettled(ctx, t, api, chat.ID)
	turns, compactions := provider.counts()
	require.Equal(t, 1, turns)
	require.Zero(t, compactions)

	// The history: a flat read_file call and an outer bash call, each with
	// its result.
	const (
		bashCommand = "coder tool call coder:list_templates --input '{}'"
		bashOutput  = "outer bash output 7f3a"
	)
	insert := func(role database.ChatMessageRole, parts ...codersdk.ChatMessagePart) database.ChatMessage {
		content, err := chatprompt.MarshalParts(parts)
		require.NoError(t, err)
		return dbgen.ChatMessage(t, db, database.ChatMessage{
			ChatID:        chat.ID,
			ModelConfigID: uuid.NullUUID{UUID: model.ID, Valid: true},
			Role:          role,
			Content:       content,
		})
	}
	insert(database.ChatMessageRoleAssistant, codersdk.ChatMessageToolCall("call_read", "read_file", json.RawMessage(`{"path":"main.go"}`)))
	insert(database.ChatMessageRoleTool, codersdk.ChatMessageToolResult("call_read", "read_file", json.RawMessage(`"package main"`), false, false))
	bashArgs, err := json.Marshal(map[string]string{"command": bashCommand})
	require.NoError(t, err)
	bashMsg := insert(database.ChatMessageRoleAssistant, codersdk.ChatMessageToolCall("call_bash", chattool.ExecuteToolName, bashArgs))
	bashResult, err := json.Marshal(map[string]any{"output": bashOutput, "exit_code": 0})
	require.NoError(t, err)
	insert(database.ChatMessageRoleTool, codersdk.ChatMessageToolResult("call_bash", chattool.ExecuteToolName, bashResult, false, false))
	insert(database.ChatMessageRoleAssistant, codersdk.ChatMessageText("the templates are listed"))

	// Synthetic payloads that must reach the journal and nothing else.
	const (
		sentinel = "fork-nested-sentinel"
		secret   = "nested-secret-value-91c2"
	)
	inputSentinel := sentinel + "-input-" + uuid.NewString()
	resultSentinel := sentinel + "-result-" + uuid.NewString()
	denySentinel := sentinel + "-deny-" + uuid.NewString()

	beforeChat, err := db.GetChatByID(ctx, chat.ID)
	require.NoError(t, err)
	beforeMessages, err := client.GetChatMessages(ctx, chat.ID, nil)
	require.NoError(t, err)

	journal := forkclijournal.New(db, quartz.NewReal(), time.Minute)
	start := func(toolID string, input string) forkclijournal.Start {
		return forkclijournal.Start{
			Key: forkclitool.JournalKey{
				OrganizationID:     chat.OrganizationID,
				ChatID:             chat.ID,
				AssistantMessageID: bashMsg.ID,
				ProviderCallID:     "call_bash",
				RequestID:          uuid.New(),
			},
			ActorID:   chat.OwnerID,
			ProcessID: "proc-bash",
			ToolID:    toolID,
			Input:     json.RawMessage(input),
			Owner:     uuid.New(),
		}
	}
	listed := start("coder:list_templates", fmt.Sprintf(`{"query":%q,"api_key":%q}`, inputSentinel, secret))
	claim, err := journal.Begin(ctx, listed)
	require.NoError(t, err)
	require.Equal(t, forkclijournal.Dispatch, claim.Decision)
	require.NoError(t, journal.Associate(ctx, listed.Key, claim.Fence, forkclitool.Association{Kind: "process", ID: "proc-nested"}))
	require.NoError(t, journal.Finish(ctx, listed.Key, claim.Fence, forkclitool.CallResult{
		Version: forkclitool.Version, RequestID: listed.Key.RequestID, ToolID: listed.ToolID,
		Status: forkclitool.CallCompleted, Content: []forkclitool.Content{{Type: "text", Text: resultSentinel}},
	}))
	_, err = journal.Deliver(ctx, listed.Key)
	require.NoError(t, err)
	denied := start("coder:create_workspace", fmt.Sprintf(`{"name":%q}`, inputSentinel))
	_, err = journal.Deny(ctx, denied, forkclitool.NewError(forkclitool.ErrorDenied, denySentinel))
	require.NoError(t, err)

	afterChat, err := db.GetChatByID(ctx, chat.ID)
	require.NoError(t, err)
	require.Equal(t, beforeChat.HistoryVersion, afterChat.HistoryVersion, "the journal does not change history_version")
	afterMessages, err := client.GetChatMessages(ctx, chat.ID, nil)
	require.NoError(t, err)
	require.Equal(t, beforeMessages.Messages, afterMessages.Messages, "the journal adds no chat message")

	requireCalls := func(want int) codersdk.ChatNestedCallSnapshot {
		t.Helper()
		snap, err := client.ChatNestedCalls(ctx, chat.ID, codersdk.ChatNestedCallsRequest{})
		require.NoError(t, err)
		require.Len(t, snap.Calls, want)
		return snap
	}
	snap := requireCalls(2)
	byID := map[uuid.UUID]codersdk.ChatNestedCall{}
	for _, c := range snap.Calls {
		byID[c.Key.RequestID] = c
	}
	got := byID[listed.Key.RequestID]
	require.Equal(t, forkclitool.EventCompleted, got.State)
	require.Contains(t, string(got.Input), inputSentinel, "the journal keeps the input")
	require.NotContains(t, string(got.Input), secret, "the journal redacts a secret by key name")
	require.NotNil(t, got.Result)
	require.Equal(t, resultSentinel, got.Result.Content[0].Text)
	require.Equal(t, 1, got.Deliveries)
	require.Equal(t, forkclitool.EventDenied, byID[denied.Key.RequestID].State)

	// requireModelSaw checks a request body against the flat history.
	requireModelSaw := func(body string, history bool) {
		t.Helper()
		require.NotContains(t, body, sentinel, "the model never sees a nested payload")
		require.NotContains(t, body, secret)
		require.NotContains(t, body, listed.Key.RequestID.String(), "the model never sees a nested call")
		require.NotContains(t, body, denied.Key.RequestID.String())
		require.NotContains(t, body, "coder:create_workspace")
		if !history {
			require.NotContains(t, body, bashOutput)
			return
		}
		require.Contains(t, body, "call_read")
		require.Contains(t, body, "main.go")
		require.Contains(t, body, "call_bash")
		require.Contains(t, body, "coder tool call coder:list_templates")
		require.Contains(t, body, bashOutput)
	}

	send := func(text string) {
		t.Helper()
		_, err := client.CreateChatMessage(ctx, chat.ID, codersdk.CreateChatMessageRequest{
			Content: []codersdk.ChatInputPart{{Type: codersdk.ChatInputPartTypeText, Text: text}},
		})
		require.NoError(t, err)
		coderdtest.WaitForChatSettled(ctx, t, api, chat.ID)
	}

	send("what did the command do")
	turns, compactions = provider.counts()
	require.Equal(t, 2, turns, "one turn makes one model call")
	require.Zero(t, compactions)
	requireModelSaw(provider.lastTurn(), true)

	_, err = client.CompactChat(ctx, chat.ID)
	require.NoError(t, err)
	settled := coderdtest.WaitForChatSettled(ctx, t, api, chat.ID)
	require.False(t, settled.LastError.Valid)
	turns, compactions = provider.counts()
	require.Equal(t, 2, turns)
	require.Equal(t, 1, compactions, "compaction makes one model call")
	requireModelSaw(provider.lastCompaction(), true)
	require.Equal(t, snap.Calls, requireCalls(2).Calls, "compaction keeps the journal")

	// After the compaction the model sees the summary, not the history.
	send("after the summary")
	turns, compactions = provider.counts()
	require.Equal(t, 3, turns)
	require.Equal(t, 1, compactions)
	requireModelSaw(provider.lastTurn(), false)

	_, err = client.ClearChat(ctx, chat.ID)
	require.NoError(t, err)
	coderdtest.WaitForChatSettled(ctx, t, api, chat.ID)
	turns, compactions = provider.counts()
	require.Equal(t, 3, turns, "clear makes no model call")
	require.Equal(t, 1, compactions)
	require.Equal(t, snap.Calls, requireCalls(2).Calls, "clear keeps the journal")

	send("start over")
	turns, _ = provider.counts()
	require.Equal(t, 4, turns)
	requireModelSaw(provider.lastTurn(), false)

	// The journal shows calls only while their message is in the
	// transcript. An edit of the first message removes the bash message.
	visible, err := client.GetChatMessages(ctx, chat.ID, nil)
	require.NoError(t, err)
	var firstUserID int64
	var bashVisible bool
	for _, m := range visible.Messages {
		if m.Role == codersdk.ChatMessageRoleUser && (firstUserID == 0 || m.ID < firstUserID) {
			firstUserID = m.ID
		}
		bashVisible = bashVisible || m.ID == bashMsg.ID
	}
	require.True(t, bashVisible, "compaction and clear keep the bash message in the transcript")
	_, err = client.EditChatMessage(ctx, chat.ID, firstUserID, codersdk.EditChatMessageRequest{
		Content: []codersdk.ChatInputPart{{Type: codersdk.ChatInputPartTypeText, Text: "hello again"}},
	})
	require.NoError(t, err)
	coderdtest.WaitForChatSettled(ctx, t, api, chat.ID)
	turns, compactions = provider.counts()
	require.Equal(t, 5, turns, "the edit runs one turn")
	require.Equal(t, 1, compactions)
	requireModelSaw(provider.lastTurn(), false)
	visible, err = client.GetChatMessages(ctx, chat.ID, nil)
	require.NoError(t, err)
	for _, m := range visible.Messages {
		require.NotEqual(t, bashMsg.ID, m.ID)
	}
	requireCalls(0)

	for _, body := range provider.all() {
		require.NotContains(t, body, sentinel)
		require.NotContains(t, body, secret)
	}
	entries := sink.Entries()
	require.NotEmpty(t, entries)
	var routeLogged bool
	for _, e := range entries {
		line := fmt.Sprintf("%s %+v", e.Message, e.Fields)
		routeLogged = routeLogged || strings.Contains(line, "/nested-calls")
		require.NotContains(t, line, sentinel, "no nested payload reaches a log")
		require.NotContains(t, line, secret)
	}
	require.True(t, routeLogged, "the sink holds the journal route's own logs")
}

// TestForkChatNestedCallsDeliveryOrder checks what a stream reader relies on
// to drop a duplicate or a reordered event: writers that race commit their
// events in chat_seq order with no gap, each call's seq grows by one through
// valid transitions, a retry, a repeated outcome and a stale writer add no
// event, a repeated delivery counts as a new attempt, and a watch resumed
// after a cursor sees each later event once.
func TestForkChatNestedCallsDeliveryOrder(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	f := newNestedCallsFixture(t)
	clock := quartz.NewMock(t)
	journal := forkclijournal.New(f.db, clock, time.Minute)

	events, closer, err := f.client.WatchChatNestedCalls(ctx, f.chat.ID, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = closer.Close() })

	// Racing writers, each with a call of its own.
	const racers = 8
	var wg sync.WaitGroup
	for range racers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s := forkclijournal.Start{
				Key: forkclitool.JournalKey{
					OrganizationID: f.chat.OrganizationID, ChatID: f.chat.ID,
					AssistantMessageID: f.msg.ID, ProviderCallID: "call_bash", RequestID: uuid.New(),
				},
				ActorID: f.chat.OwnerID, ProcessID: "proc-1", ToolID: "coder:list_templates",
				Input: json.RawMessage(`{"q":"x"}`), Owner: uuid.New(),
			}
			claim, err := f.journal.Begin(ctx, s)
			if !assert.NoError(t, err) {
				return
			}
			assert.NoError(t, f.journal.Finish(ctx, s.Key, claim.Fence, forkclitool.CallResult{
				Version: forkclitool.Version, RequestID: s.Key.RequestID, ToolID: s.ToolID,
				Status: forkclitool.CallCompleted, Content: []forkclitool.Content{{Type: "text", Text: "ok"}},
			}))
		}()
	}
	wg.Wait()

	seqs := map[uuid.UUID]int64{}
	states := map[uuid.UUID]forkclitool.EventState{}
	var cursor int64
	receive := func() codersdk.ChatNestedCallEvent {
		t.Helper()
		e := testutil.RequireReceive(ctx, t, events)
		require.Equal(t, cursor+1, e.Cursor, "events arrive in chat_seq order with no gap")
		cursor = e.Cursor
		key := e.Event.Key.RequestID
		require.Equal(t, seqs[key]+1, e.Event.Seq, "a call's seq grows by one")
		require.True(t, forkclitool.ValidTransition(states[key], e.Event.State), "%s after %q", e.Event.State, states[key])
		seqs[key], states[key] = e.Event.Seq, e.Event.State
		return e
	}
	for range 2 * racers {
		receive()
	}
	require.Len(t, seqs, racers)
	for _, state := range states {
		require.Equal(t, forkclitool.EventCompleted, state)
	}

	// A call taken over after its lease ran out: the old owner's late
	// write fails and adds no event.
	s := forkclijournal.Start{
		Key: forkclitool.JournalKey{
			OrganizationID: f.chat.OrganizationID, ChatID: f.chat.ID,
			AssistantMessageID: f.msg.ID, ProviderCallID: "call_bash", RequestID: uuid.New(),
		},
		ActorID: f.chat.OwnerID, ProcessID: "proc-1", ToolID: "coder:list_templates",
		Input: json.RawMessage(`{"q":"y"}`), ReplaySafe: true, Owner: uuid.New(),
	}
	first, err := journal.Begin(ctx, s)
	require.NoError(t, err)
	clock.Advance(2 * time.Minute)
	s.Owner = uuid.New()
	second, err := journal.Begin(ctx, s)
	require.NoError(t, err)
	require.Equal(t, forkclijournal.Dispatch, second.Decision)
	require.Greater(t, second.Fence, first.Fence)
	result := forkclitool.CallResult{
		Version: forkclitool.Version, RequestID: s.Key.RequestID, ToolID: s.ToolID,
		Status: forkclitool.CallCompleted, Content: []forkclitool.Content{{Type: "text", Text: "new owner"}},
	}
	stale := result
	stale.Content = []forkclitool.Content{{Type: "text", Text: "old owner"}}
	require.ErrorIs(t, journal.Finish(ctx, s.Key, first.Fence, stale), forkclijournal.ErrFenced)
	require.NoError(t, journal.Finish(ctx, s.Key, second.Fence, result))
	// The same outcome again is a writer's retry; another one conflicts.
	require.NoError(t, journal.Finish(ctx, s.Key, second.Fence, result))
	require.ErrorIs(t, journal.Finish(ctx, s.Key, second.Fence, stale), forkclijournal.ErrConflict)
	// A retry of the request replays the outcome.
	replay, err := journal.Begin(ctx, s)
	require.NoError(t, err)
	require.Equal(t, forkclijournal.Replay, replay.Decision)
	require.Equal(t, result, replay.Result)
	// Each hand-off of the outcome is a new attempt.
	for want := 1; want <= 2; want++ {
		attempt, err := journal.Deliver(ctx, s.Key)
		require.NoError(t, err)
		require.Equal(t, want, attempt)
	}

	require.Equal(t, forkclitool.EventStarted, receive().Event.State)
	require.Equal(t, forkclitool.EventCompleted, receive().Event.State)
	resumeAfter := cursor
	for want := 1; want <= 2; want++ {
		e := receive()
		require.Equal(t, forkclitool.EventDelivery, e.Event.State)
		require.Equal(t, want, e.Event.Attempt)
	}
	require.NoError(t, closer.Close())

	// The snapshot carries each call's last seq, so a reader that replays
	// the stream from an older cursor drops every event it already holds.
	snap, err := f.client.ChatNestedCalls(ctx, f.chat.ID, codersdk.ChatNestedCallsRequest{})
	require.NoError(t, err)
	require.Equal(t, cursor, snap.Cursor)
	require.Len(t, snap.Calls, racers+1)
	for _, c := range snap.Calls {
		require.Equal(t, seqs[c.Key.RequestID], c.Seq)
		// The snapshot keeps the outcome; a delivery is an event only.
		require.Equal(t, forkclitool.EventCompleted, c.State)
		if c.Key.RequestID == s.Key.RequestID {
			require.Equal(t, 2, c.Deliveries)
			require.Equal(t, "new owner", c.Result.Content[0].Text)
		}
	}

	// A watch resumed after a handled cursor sees each later event once,
	// then live events in order.
	resumed, resumedCloser, err := f.client.WatchChatNestedCalls(ctx, f.chat.ID, resumeAfter)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resumedCloser.Close() })
	for want := 1; want <= 2; want++ {
		e := testutil.RequireReceive(ctx, t, resumed)
		require.Equal(t, resumeAfter+int64(want), e.Cursor)
		require.Equal(t, want, e.Event.Attempt)
	}
	attempt, err := journal.Deliver(ctx, s.Key)
	require.NoError(t, err)
	e := testutil.RequireReceive(ctx, t, resumed)
	require.Equal(t, cursor+1, e.Cursor)
	require.Equal(t, attempt, e.Event.Attempt)
	require.Equal(t, int64(5), e.Event.Seq)
}
