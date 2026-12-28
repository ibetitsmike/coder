package chatd

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/sqlc-dev/pqtype"
	"github.com/stretchr/testify/require"

	"cdr.dev/slog/v3/sloggers/slogtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/rbac"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/forkclijournal"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/quartz"
)

const nestedHistoryLeftOutNotice = "Left out: this output can hold an earlier transcript."

// nestedHistoryFixture stores the outer Bash messages and the nested journal
// rows that the history readers use. Each subtest selects a fresh chat.
type nestedHistoryFixture struct {
	t                *testing.T
	db               database.Store
	fdb              forkdb.Store
	server           *Server
	transcriptServer *Server
	user             database.User
	org              database.Organization
	model            database.ChatModelConfig
	chat             database.Chat
	clock            *quartz.Mock
}

func newNestedHistoryFixture(t *testing.T) *nestedHistoryFixture {
	t.Helper()
	db, ps := dbtestutil.NewDB(t)
	clock := quartz.NewMock(t).WithLogger(quartz.NoOpLogger)
	authzDB := dbauthz.New(db, rbac.NewStrictCachingAuthorizer(prometheus.NewRegistry()), slogtest.Make(t, nil), nil)
	server := newInternalTestServer(t, authzDB, ps,
		withInternalTestServerClock(clock),
		withInternalTestServerExperiments(codersdk.Experiments{codersdk.ExperimentForkChatTodos, codersdk.ExperimentForkTokenBudget}))
	transcriptServer := newInternalTestServer(t, authzDB, ps,
		withInternalTestServerClock(clock),
		withInternalTestServerExperiments(codersdk.Experiments{codersdk.ExperimentForkChatTodos}))
	user, org, model := seedInternalChatDeps(t, db)
	fdb, err := forkdb.From(db)
	require.NoError(t, err)
	f := &nestedHistoryFixture{
		t: t, db: db, fdb: fdb, server: server, transcriptServer: transcriptServer,
		user: user, org: org, model: model, clock: clock,
	}
	f.newChat()
	return f
}

func (f *nestedHistoryFixture) newChat() {
	f.t.Helper()
	f.chat = dbgen.Chat(f.t, f.db, database.Chat{
		OrganizationID: f.org.ID, OwnerID: f.user.ID, LastModelConfigID: f.model.ID,
	})
}

func (f *nestedHistoryFixture) message(role database.ChatMessageRole, parts ...codersdk.ChatMessagePart) database.ChatMessage {
	f.t.Helper()
	content, err := chatprompt.MarshalParts(parts)
	require.NoError(f.t, err)
	row := dbgen.ChatMessage(f.t, f.db, database.ChatMessage{
		ChatID: f.chat.ID, Role: role, Visibility: database.ChatMessageVisibilityBoth,
		Content: content, ContentVersion: chatprompt.CurrentContentVersion,
		CreatedBy:     uuid.NullUUID{UUID: f.user.ID, Valid: true},
		ModelConfigID: uuid.NullUUID{UUID: f.model.ID, Valid: true},
	})
	f.clock.Advance(time.Second)
	return row
}

func (f *nestedHistoryFixture) bash(callID, command string) database.ChatMessage {
	f.t.Helper()
	return f.message(database.ChatMessageRoleAssistant,
		codersdk.ChatMessageText("Bash script "+callID),
		codersdk.ChatMessageToolCall(callID, forkCLIBashToolName, json.RawMessage(fmt.Sprintf(`{"command":%q}`, command))),
	)
}

func (f *nestedHistoryFixture) result(callID, toolName, output string) database.ChatMessage {
	f.t.Helper()
	return f.message(database.ChatMessageRoleTool,
		codersdk.ChatMessageToolResult(callID, toolName, json.RawMessage(output), false, false),
	)
}

// nested records one nested call of assistant's Bash call. An empty state
// leaves the journal row absent, which is also a supported old-chat case.
func (f *nestedHistoryFixture) nested(assistant database.ChatMessage, callID, toolName, state, status string) {
	f.t.Helper()
	if state == "" {
		return
	}
	requestID := uuid.New()
	result := pqtype.NullRawMessage{}
	if status != "" {
		raw, err := json.Marshal(map[string]string{"status": status})
		require.NoError(f.t, err)
		result = pqtype.NullRawMessage{RawMessage: raw, Valid: true}
	}
	now := f.clock.Now()
	finishedAt := sql.NullTime{}
	if state != "started" && state != "associated" {
		finishedAt = sql.NullTime{Time: now, Valid: true}
	}
	_, err := f.fdb.InsertChatNestedCall(chatdTestContext(f.t), forkdb.InsertChatNestedCallParams{
		RequestID: requestID, ChatID: f.chat.ID, OrganizationID: f.chat.OrganizationID,
		AssistantMessageID: assistant.ID, ProviderCallID: callID, ActorID: f.user.ID,
		ToolID:      forkCLIControlPauseToolID(toolName),
		InputDigest: forkclijournal.InputDigest(requestID, json.RawMessage(`{}`)),
		Input:       pqtype.NullRawMessage{RawMessage: json.RawMessage(`{}`), Valid: true},
		Result:      result, State: state, Now: now, FinishedAt: finishedAt,
	})
	require.NoError(f.t, err)
}

func (f *nestedHistoryFixture) transcript(args readChatTranscriptArgs, server *Server) (string, chatTranscriptResult) {
	f.t.Helper()
	if server == nil {
		server = f.server
	}
	tools, err := server.appendForkTools(chatdTestContext(f.t), nil, f.chat, f.chat.LastModelConfigID)
	require.NoError(f.t, err)
	raw := runChatTodoTool(chatdTestContext(f.t), f.t, tools, readChatTranscriptToolName, args, false)
	var page chatTranscriptResult
	require.NoError(f.t, json.Unmarshal([]byte(raw), &page))
	return raw, page
}

func (f *nestedHistoryFixture) history(args chatHistoryArgs, wantError bool) string {
	f.t.Helper()
	tools, err := f.server.appendForkTools(chatdTestContext(f.t), nil, f.chat, f.chat.LastModelConfigID)
	require.NoError(f.t, err)
	return runChatTodoTool(chatdTestContext(f.t), f.t, tools, chatHistoryToolName, args, wantError)
}

func (f *nestedHistoryFixture) items() chatHistoryItemsResult {
	f.t.Helper()
	var result chatHistoryItemsResult
	require.NoError(f.t, json.Unmarshal([]byte(f.history(chatHistoryArgs{Action: "list_items", Window: "w:1", Limit: maxHistoryItems}, false)), &result))
	return result
}

func (f *nestedHistoryFixture) search(query string, beforeID int64) chatHistorySearchResult {
	f.t.Helper()
	var result chatHistorySearchResult
	require.NoError(f.t, json.Unmarshal([]byte(f.history(chatHistoryArgs{Action: "search", Query: query, BeforeID: beforeID}, false)), &result))
	return result
}

func (f *nestedHistoryFixture) read(id int64) (string, chatHistoryMessageResult) {
	f.t.Helper()
	raw := f.history(chatHistoryArgs{Action: "read_item", ID: id}, false)
	var result chatHistoryMessageResult
	require.NoError(f.t, json.Unmarshal([]byte(raw), &result))
	return raw, result
}

func historyItemIDs(items chatHistoryItemsResult) []int64 {
	ids := make([]int64, 0, len(items.Items))
	for _, item := range items.Items {
		ids = append(ids, item.ID)
	}
	return ids
}

func TestChatHistoryNestedTranscriptResults(t *testing.T) {
	t.Parallel()

	t.Run("DirectAndNestedCalls", func(t *testing.T) {
		t.Parallel()
		f := newNestedHistoryFixture(t)
		old := f.message(database.ChatMessageRoleUser, codersdk.ChatMessageText("old context"))
		directRead := f.message(database.ChatMessageRoleAssistant,
			codersdk.ChatMessageToolCall("direct-read", readChatTranscriptToolName, json.RawMessage(`{"limit":1}`)))
		directReadResult := f.result("direct-read", readChatTranscriptToolName, `{"output":"direct-read-secret"}`)
		directHistory := f.message(database.ChatMessageRoleAssistant,
			codersdk.ChatMessageToolCall("direct-history", chatHistoryToolName, json.RawMessage(`{"action":"list_windows"}`)))
		directHistoryResult := f.result("direct-history", chatHistoryToolName, `{"output":"direct-history-secret"}`)

		bashRead := f.bash("bash-read", "coder tool call read_chat_transcript && printf done")
		bashReadResult := f.result("bash-read", forkCLIBashToolName, `{"output":"nested-read-secret"}`)
		f.nested(bashRead, "bash-read", readChatTranscriptToolName, "completed", "completed")
		bashHistory := f.bash("bash-history", "coder tool call chat_history")
		bashHistoryResult := f.result("bash-history", forkCLIBashToolName, `{"output":"nested-history-secret"}`)
		f.nested(bashHistory, "bash-history", chatHistoryToolName, "completed", "completed")
		multi := f.bash("multi", "coder tool call read_chat_transcript; coder tool call chat_history")
		multiResult := f.result("multi", forkCLIBashToolName, `{"output":"multi-secret"}`)
		f.nested(multi, "multi", readChatTranscriptToolName, "completed", "completed")
		f.nested(multi, "multi", chatHistoryToolName, "completed", "completed")
		current := f.message(database.ChatMessageRoleUser, codersdk.ChatMessageText("current context"))

		raw, page := f.transcript(readChatTranscriptArgs{}, nil)
		for _, secret := range []string{"direct-read-secret", "direct-history-secret", "nested-read-secret", "nested-history-secret", "multi-secret"} {
			require.NotContains(t, raw, secret)
		}
		require.Contains(t, raw, "Bash script bash-read")
		require.Contains(t, raw, "coder tool call read_chat_transcript")
		require.Contains(t, raw, nestedHistoryLeftOutNotice)
		require.Equal(t, []int64{old.ID, bashRead.ID, bashReadResult.ID, bashHistory.ID, bashHistoryResult.ID, multi.ID, multiResult.ID, current.ID}, transcriptIDs(page))
		for _, id := range []int64{directRead.ID, directReadResult.ID, directHistory.ID, directHistoryResult.ID} {
			require.NotContains(t, transcriptIDs(page), id)
		}

		var windows chatHistoryWindowsResult
		require.NoError(t, json.Unmarshal([]byte(f.history(chatHistoryArgs{Action: "list_windows"}, false)), &windows))
		items := f.items()
		expected := []int64{old.ID, bashRead.ID, bashReadResult.ID, bashHistory.ID, bashHistoryResult.ID, multi.ID, multiResult.ID, current.ID}
		require.Equal(t, expected, historyItemIDs(items))
		require.Len(t, windows.Windows, 1)
		require.Equal(t, len(expected), windows.Windows[0].Messages)
		for _, item := range items.Items {
			require.NotContains(t, item.Preview, "secret")
		}
		for _, id := range []int64{bashReadResult.ID, bashHistoryResult.ID, multiResult.ID} {
			readRaw, read := f.read(id)
			require.NotContains(t, readRaw, "secret")
			require.Len(t, read.Parts, 1)
			require.JSONEq(t, `"`+nestedHistoryLeftOutNotice+`"`, string(read.Parts[0].Result))
		}
		_, read := f.read(bashReadResult.ID)
		require.Equal(t, "bash-read", read.Parts[0].ToolCallID)
		require.Equal(t, forkCLIBashToolName, read.Parts[0].ToolName)
		_, read = f.read(bashRead.ID)
		require.Len(t, read.Parts, 2)
		var args struct {
			Command string `json:"command"`
		}
		require.NoError(t, json.Unmarshal(read.Parts[1].Args, &args))
		require.Equal(t, "coder tool call read_chat_transcript && printf done", args.Command)

		for _, query := range []string{"direct-read-secret", "direct-history-secret", "nested-read-secret", "nested-history-secret", "multi-secret"} {
			require.Empty(t, f.search(query, 0).Matches, query)
		}
		found := f.search("read_chat_transcript", 0)
		require.ElementsMatch(t, []int64{bashRead.ID, multi.ID}, matchIDs(found))
	})

	t.Run("ReusedCallIDAndMissingResult", func(t *testing.T) {
		t.Parallel()
		f := newNestedHistoryFixture(t)
		first := f.bash("shared", "coder tool call read_chat_transcript")
		firstResult := f.result("shared", forkCLIBashToolName, `{"output":"first-shared-secret"}`)
		f.nested(first, "shared", readChatTranscriptToolName, "completed", "completed")
		second := f.bash("shared", "coder tool call read_chat_transcript")
		secondResult := f.result("shared", forkCLIBashToolName, `{"output":"second-shared-secret"}`)
		f.nested(second, "shared", readChatTranscriptToolName, "completed", "completed")

		// This call has a successful journal row but no result before the next
		// assistant row. It must not claim the later result with the same ID.
		missing := f.bash("shared", "coder tool call read_chat_transcript")
		f.nested(missing, "shared", readChatTranscriptToolName, "completed", "completed")
		f.bash("shared", "printf later")
		laterResult := f.result("shared", forkCLIBashToolName, `{"output":"later-visible"}`)
		f.bash("trailing", "printf trailing")

		raw, _ := f.transcript(readChatTranscriptArgs{}, nil)
		require.NotContains(t, raw, "first-shared-secret")
		require.NotContains(t, raw, "second-shared-secret")
		require.Contains(t, raw, "later-visible")
		items := f.items()
		require.Contains(t, historyItemIDs(items), laterResult.ID)
		for _, item := range items.Items {
			if item.ID == laterResult.ID {
				require.Contains(t, item.Preview, "later-visible")
			}
		}
		require.Contains(t, historyItemIDs(items), firstResult.ID)
		require.Contains(t, historyItemIDs(items), secondResult.ID)
	})

	t.Run("DeletedCallDoesNotClaimNewResult", func(t *testing.T) {
		t.Parallel()
		f := newNestedHistoryFixture(t)
		old := f.bash("reused-after-edit", "coder tool call read_chat_transcript")
		oldResult := f.result("reused-after-edit", forkCLIBashToolName, `{"output":"deleted-transcript-secret"}`)
		f.nested(old, "reused-after-edit", readChatTranscriptToolName, "completed", "completed")

		// An edit or truncate deletes the old call and result after its point.
		require.NoError(t, f.db.SoftDeleteChatMessagesAfterID(chatdTestContext(t), database.SoftDeleteChatMessagesAfterIDParams{
			ChatID: f.chat.ID, AfterID: old.ID - 1,
		}))
		require.NotZero(t, oldResult.ID)
		current := f.bash("reused-after-edit", "printf replacement")
		currentResult := f.result("reused-after-edit", forkCLIBashToolName, `{"output":"replacement-visible"}`)

		raw, page := f.transcript(readChatTranscriptArgs{}, nil)
		require.NotContains(t, raw, "deleted-transcript-secret")
		require.Contains(t, raw, "replacement-visible")
		require.Equal(t, []int64{current.ID, currentResult.ID}, transcriptIDs(page))
		require.Empty(t, f.search("deleted-transcript-secret", 0).Matches)
		require.Len(t, f.search("replacement-visible", 0).Matches, 1)
	})

	t.Run("JournalStates", func(t *testing.T) {
		t.Parallel()
		f := newNestedHistoryFixture(t)
		cases := []struct {
			name, state, status string
			omit                bool
		}{
			{name: "Completed", state: "completed", status: "completed", omit: true},
			{name: "Failed", state: "completed", status: "error"},
			{name: "Refused", state: "denied", status: "denied"},
			{name: "Canceled", state: "canceled", status: "canceled"},
			{name: "Uncertain", state: "uncertain", status: "uncertain"},
			{name: "Started", state: "started"},
			{name: "Associated", state: "associated"},
			{name: "Missing"},
		}
		secrets := make(map[string]string, len(cases))
		resultIDs := make(map[string]int64, len(cases))
		for i, tc := range cases {
			callID := fmt.Sprintf("state-%d", i)
			assistant := f.bash(callID, "coder tool call read_chat_transcript")
			secret := "state-secret-" + tc.name
			secrets[tc.name] = secret
			resultIDs[tc.name] = f.result(callID, forkCLIBashToolName, fmt.Sprintf(`{"output":%q}`, secret)).ID
			f.nested(assistant, callID, readChatTranscriptToolName, tc.state, tc.status)
		}

		raw, _ := f.transcript(readChatTranscriptArgs{}, nil)
		items := f.items()
		for _, tc := range cases {
			secret := secrets[tc.name]
			if tc.omit {
				require.NotContains(t, raw, secret, tc.name)
				require.Empty(t, f.search(secret, 0).Matches, tc.name)
			} else {
				require.Contains(t, raw, secret, tc.name)
				require.Len(t, f.search(secret, 0).Matches, 1, tc.name)
			}
			for _, item := range items.Items {
				if item.ID != resultIDs[tc.name] {
					continue
				}
				if tc.omit {
					require.NotContains(t, item.Preview, secret, tc.name)
					require.Contains(t, item.Preview, nestedHistoryLeftOutNotice, tc.name)
				} else {
					require.Contains(t, item.Preview, secret, tc.name)
				}
			}
		}
	})

	t.Run("SearchPagesBeforeOmittedRows", func(t *testing.T) {
		t.Parallel()
		f := newNestedHistoryFixture(t)
		var visible []int64
		for i := range 25 {
			visible = append(visible, f.message(database.ChatMessageRoleUser,
				codersdk.ChatMessageText(fmt.Sprintf("page-marker-%02d", i))).ID)
			callID := fmt.Sprintf("page-%02d", i)
			assistant := f.bash(callID, "coder tool call read_chat_transcript")
			f.result(callID, forkCLIBashToolName, fmt.Sprintf(`{"output":"page-secret-%02d page-marker-%02d"}`, i, i))
			f.nested(assistant, callID, readChatTranscriptToolName, "completed", "completed")
		}
		first := f.search("page-marker", 0)
		require.Len(t, first.Matches, maxHistoryMatches)
		require.True(t, first.HasMore)
		require.NotZero(t, first.NextBeforeID)
		second := f.search("page-marker", first.NextBeforeID)
		require.Len(t, second.Matches, 5)
		require.False(t, second.HasMore)
		require.Zero(t, second.NextBeforeID)
		require.ElementsMatch(t, visible, append(matchIDs(first), matchIDs(second)...))
	})

	t.Run("HistoryKeepsItsExperimentCondition", func(t *testing.T) {
		t.Parallel()
		f := newNestedHistoryFixture(t)
		assistant := f.bash("history-only", "coder tool call chat_history")
		f.result("history-only", forkCLIBashToolName, `{"output":"history-only-secret"}`)
		f.nested(assistant, "history-only", chatHistoryToolName, "completed", "completed")

		raw, _ := f.transcript(readChatTranscriptArgs{}, f.transcriptServer)
		require.Contains(t, raw, "history-only-secret")
		raw, _ = f.transcript(readChatTranscriptArgs{}, nil)
		require.NotContains(t, raw, "history-only-secret")
		require.Contains(t, raw, nestedHistoryLeftOutNotice)
	})
}

func transcriptIDs(page chatTranscriptResult) []int64 {
	ids := make([]int64, 0, len(page.Messages))
	for _, message := range page.Messages {
		ids = append(ids, message.ID)
	}
	return ids
}

func matchIDs(result chatHistorySearchResult) []int64 {
	ids := make([]int64, 0, len(result.Matches))
	for _, match := range result.Matches {
		ids = append(ids, match.ID)
	}
	return ids
}
