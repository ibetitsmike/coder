package chatd

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	agentproto "github.com/coder/coder/v2/agent/proto"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/forkclijournal"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/quartz"
)

const (
	forkCLITouchedGoRule  = "Go files use tabs."
	forkCLITouchedMDRule  = "Markdown wraps at 80 columns."
	forkCLITouchedTxtRule = "Text files are scratch notes."

	forkCLITouchedReadme = "/home/coder/proj/README.md"
	forkCLITouchedMain   = "/home/coder/proj/main.go"
	forkCLITouchedNotes  = "/home/coder/proj/notes.txt"
)

// forkCLITouchedPathsStore counts the server's reads of the paths nested
// calls touched and can fail them.
type forkCLITouchedPathsStore struct {
	database.Store
	reads *atomic.Int32
	fail  *atomic.Bool
}

func (s forkCLITouchedPathsStore) ForkUnwrap() database.Store { return s.Store }

func (s forkCLITouchedPathsStore) ForkWrap(inner forkdb.Store) forkdb.Store {
	return forkCLITouchedPathsForkStore{Store: inner, reads: s.reads, fail: s.fail}
}

type forkCLITouchedPathsForkStore struct {
	forkdb.Store
	reads *atomic.Int32
	fail  *atomic.Bool
}

func (s forkCLITouchedPathsForkStore) ListChatNestedCallTouchedPaths(ctx context.Context, arg forkdb.ListChatNestedCallTouchedPathsParams) ([][]string, error) {
	s.reads.Add(1)
	if s.fail.Load() {
		return nil, xerrors.New("database is gone")
	}
	return s.Store.ListChatNestedCallTouchedPaths(ctx, arg)
}

type forkCLITouchedPaths struct {
	b     *forkCLIParityBase
	sqlDB *sql.DB
	reads *atomic.Int32
	fail  *atomic.Bool
	chat  database.Chat
}

// newForkCLITouchedPaths returns a server whose store counts the reads of
// nested call touched paths, and a chat whose agent has a rule for each of
// *.go, *.md and *.txt.
func newForkCLITouchedPaths(t *testing.T) *forkCLITouchedPaths {
	t.Helper()
	db, ps, sqlDB := dbtestutil.NewDBWithSQLDB(t)
	tp := &forkCLITouchedPaths{sqlDB: sqlDB, reads: &atomic.Int32{}, fail: &atomic.Bool{}}
	store := forkCLITouchedPathsStore{Store: db, reads: tp.reads, fail: tp.fail}
	server := newInternalTestServer(t, store, ps, withInternalTestServerTransportFactory(&aibridgeTestFactory{}))
	user, org, model := seedInternalChatDeps(t, db)
	tp.b = &forkCLIParityBase{server: server, db: db, user: user, org: org, model: model, conn: &forkCLIParityConn{}}
	server.agentConnFn = func(context.Context, uuid.UUID) (workspacesdk.AgentConn, func(), error) {
		return tp.b.conn, func() {}, nil
	}
	tp.chat = tp.b.rootChatWith(t, database.NullChatPlanMode{}, func(agent database.WorkspaceAgent) {
		for name, rule := range map[string]struct {
			content string
			glob    string
		}{
			"go":  {forkCLITouchedGoRule, "*.go"},
			"md":  {forkCLITouchedMDRule, "*.md"},
			"txt": {forkCLITouchedTxtRule, "*.txt"},
		} {
			source := "/home/coder/proj/.cursor/rules/" + name + ".mdc"
			seedAgentContext(chatdTestContext(t), t, db, agent.ID, source, []byte(source),
				database.WorkspaceAgentContextBodyKindInstructionFile,
				mustMarshalContextBody(t, &agentproto.InstructionFileBody{Content: []byte(rule.content), Globs: []string{rule.glob}}))
		}
	})
	return tp
}

// message inserts a chat message with parts.
func (tp *forkCLITouchedPaths) message(t *testing.T, seed database.ChatMessage, parts ...codersdk.ChatMessagePart) database.ChatMessage {
	t.Helper()
	content, err := chatprompt.MarshalParts(parts)
	require.NoError(t, err)
	seed.ChatID = tp.chat.ID
	seed.Content = content
	seed.ContentVersion = chatprompt.ContentVersionV1
	return dbgen.ChatMessage(t, tp.b.db, seed)
}

// bashMessage inserts the assistant message of a model bash call whose
// provider call ID is the one the journal fixture scopes to.
func (tp *forkCLITouchedPaths) bashMessage(t *testing.T) database.ChatMessage {
	t.Helper()
	return tp.message(t, database.ChatMessage{Role: database.ChatMessageRoleAssistant}, codersdk.ChatMessagePart{
		Type:       codersdk.ChatMessagePartTypeToolCall,
		ToolCallID: "call_bash",
		ToolName:   forkCLIBashToolName,
		Args:       json.RawMessage(`{"command":"./script.sh"}`),
	})
}

// journal returns a journal fixture for the bash call of msg.
func (tp *forkCLITouchedPaths) journal(t *testing.T, msg database.ChatMessage) forkCLIJournalFixture {
	t.Helper()
	clock := quartz.NewMock(t)
	return forkCLIJournalFixture{
		db:          tp.b.db,
		clock:       clock,
		journal:     forkclijournal.New(tp.b.db, clock, forkCLIJournalLease),
		chat:        tp.chat,
		msg:         msg,
		agentID:     uuid.New(),
		workspaceID: uuid.New(),
	}
}

// rewrite runs one nested read_file call of the bash call of scope that a
// hook rewrites from original to override.
func (*forkCLITouchedPaths) rewrite(t *testing.T, f forkCLIJournalFixture, scope *forkCLIJournalScope, original, override string) (forkCLIInvocation, forkCLIFakeTool, forkCLIOutcome) {
	t.Helper()
	hooks, _ := newForkCLIHookTrigger(t, func(forkCLIHookEvent) (int, string) {
		return http.StatusOK, forkCLIAllowOverride(`{"path":"` + override + `"}`)
	})
	tool := newForkCLIPathTool("read_file")
	d := newForkCLITestDispatcher(t, hooks, tool)
	c := f.coordinator(t, d, scope)
	inv := forkCLITestCall("read_file", `{"path":"`+original+`"}`)
	return inv, tool, c.Call(chatdTestContext(t), inv)
}

func (tp *forkCLITouchedPaths) promptRows(t *testing.T) []database.ChatMessage {
	t.Helper()
	rows, err := tp.b.db.GetChatMessagesForPromptByChatID(chatdTestContext(t), tp.chat.ID)
	require.NoError(t, err)
	return rows
}

// systemPrompt builds the next turn's environment and returns its system
// prompt.
func (tp *forkCLITouchedPaths) systemPrompt(t *testing.T) string {
	t.Helper()
	env, err := tp.b.server.buildTurnEnvironment(chatdTestContext(t), generationPrepareInput{Chat: tp.chat, PromptRows: tp.promptRows(t)})
	require.NoError(t, err)
	t.Cleanup(env.Close)
	return systemPromptText(t, env.Prompt)
}

func TestForkCLIBashCalls(t *testing.T) {
	t.Parallel()
	row := func(id int64, role database.ChatMessageRole, parts ...codersdk.ChatMessagePart) database.ChatMessage {
		content, err := chatprompt.MarshalParts(parts)
		require.NoError(t, err)
		return database.ChatMessage{ID: id, Role: role, Content: content, ContentVersion: chatprompt.ContentVersionV1}
	}
	call := func(name, id string) codersdk.ChatMessagePart {
		return codersdk.ChatMessagePart{Type: codersdk.ChatMessagePartTypeToolCall, ToolName: name, ToolCallID: id, Args: json.RawMessage(`{}`)}
	}
	executed := call(forkCLIBashToolName, "call_provider")
	executed.ProviderExecuted = true

	messageIDs, callIDs := forkCLIBashCalls([]database.ChatMessage{
		row(1, database.ChatMessageRoleUser, call(forkCLIBashToolName, "call_user")),
		row(2, database.ChatMessageRoleAssistant, codersdk.ChatMessageText(forkCLIBashToolName)),
		row(3, database.ChatMessageRoleAssistant, call("read_file", "call_read")),
		row(4, database.ChatMessageRoleAssistant, call(forkCLIBashToolName, "call_a"), executed, call(forkCLIBashToolName, ""), call(forkCLIBashToolName, "call_b")),
		row(4, database.ChatMessageRoleAssistant, call(forkCLIBashToolName, "call_a")),
		row(5, database.ChatMessageRoleAssistant, call(forkCLIBashToolName, "call_a")),
		{ID: 6, Role: database.ChatMessageRoleAssistant},
	})
	require.Equal(t, []int64{4, 4, 5}, messageIDs)
	require.Equal(t, []string{"call_a", "call_b", "call_a"}, callIDs)
}

// TestForkCLITouchedPathsNextTurn proves the next turn attaches the rules
// of the paths that the nested calls of a bash call in its prompt recorded.
func TestForkCLITouchedPathsNextTurn(t *testing.T) {
	t.Parallel()

	t.Run("NoBashCall", func(t *testing.T) {
		t.Parallel()
		tp := newForkCLITouchedPaths(t)
		tp.message(t, database.ChatMessage{Role: database.ChatMessageRoleAssistant}, codersdk.ChatMessagePart{
			Type:       codersdk.ChatMessagePartTypeToolCall,
			ToolCallID: "call_read",
			ToolName:   "read_file",
			Args:       json.RawMessage(`{"path":"` + forkCLITouchedMain + `"}`),
		})
		require.Contains(t, tp.systemPrompt(t), forkCLITouchedGoRule, "a model file call still attaches its rule")
		require.Zero(t, tp.reads.Load(), "a prompt without a bash call reads no journal")
	})

	t.Run("ReadError", func(t *testing.T) {
		t.Parallel()
		tp := newForkCLITouchedPaths(t)
		tp.bashMessage(t)
		tp.fail.Store(true)
		_, err := tp.b.server.buildTurnEnvironment(chatdTestContext(t), generationPrepareInput{Chat: tp.chat, PromptRows: tp.promptRows(t)})
		require.ErrorContains(t, err, "database is gone", "the step fails rather than drop the rules")
		require.EqualValues(t, 1, tp.reads.Load())
	})

	t.Run("Lifecycle", func(t *testing.T) {
		t.Parallel()
		ctx := chatdTestContext(t)
		tp := newForkCLITouchedPaths(t)
		msg := tp.bashMessage(t)
		require.NotContains(t, tp.systemPrompt(t), forkCLITouchedGoRule)

		f := tp.journal(t, msg)
		inv, tool, out := tp.rewrite(t, f, f.scope(t), forkCLITouchedReadme, forkCLITouchedMain)
		require.NoError(t, out.Err)
		require.Equal(t, forkclitool.CallCompleted, out.Result.Status)
		require.Equal(t, []string{`{"path":"` + forkCLITouchedMain + `"}`}, tool.calls())

		prompt := tp.systemPrompt(t)
		require.Contains(t, prompt, forkCLITouchedGoRule, "the rule of the path the call ran with attaches")
		require.NotContains(t, prompt, forkCLITouchedMDRule, "the rule of the path the hook replaced does not")

		// A retry of the bash call replays the nested call and records no
		// second path.
		d := newForkCLITestDispatcher(t, nil, newForkCLIPathTool("read_file"))
		replay := f.coordinator(t, d, f.scope(t)).Call(ctx, inv)
		require.NoError(t, replay.Err)
		require.Equal(t, out.Result, replay.Result)
		got, err := tp.b.server.forkCLINestedTouchedPaths(ctx, tp.chat.ID, tp.promptRows(t))
		require.NoError(t, err)
		require.Equal(t, []string{forkCLITouchedMain}, got)

		f.purge(ctx, t, inv.RequestID)
		require.Contains(t, tp.systemPrompt(t), forkCLITouchedGoRule, "the purge keeps the touched paths")

		setDeleted := func(deleted bool) {
			_, err := tp.sqlDB.ExecContext(ctx, "UPDATE chat_messages SET deleted = $1 WHERE id = $2", deleted, msg.ID)
			require.NoError(t, err)
		}
		setDeleted(true)
		require.NotContains(t, tp.systemPrompt(t), forkCLITouchedGoRule, "an edit that drops the bash call drops its rule")
		setDeleted(false)
		require.Contains(t, tp.systemPrompt(t), forkCLITouchedGoRule, "a restore brings the rule back")

		tp.message(t, database.ChatMessage{
			Role:       database.ChatMessageRoleUser,
			Visibility: database.ChatMessageVisibilityModel,
			Compressed: true,
		}, codersdk.ChatMessageText("summary of the earlier turns"))
		require.NotContains(t, tp.systemPrompt(t), forkCLITouchedGoRule, "compaction drops the bash call and its rule")
	})

	// The admission commits and its reply is lost, so the call never runs.
	// The journal keeps the path it would have touched, and the next turn
	// still attaches that path's rule.
	t.Run("NeverRan", func(t *testing.T) {
		t.Parallel()
		tp := newForkCLITouchedPaths(t)
		f := tp.journal(t, tp.bashMessage(t))
		scope, _ := f.admissionScope(t, func(ctx context.Context, tx forkdb.Store, arg forkdb.RecordChatNestedCallAdmissionParams) (forkdb.RecordChatNestedCallAdmissionRow, error) {
			if _, err := tx.RecordChatNestedCallAdmission(ctx, arg); err != nil {
				return forkdb.RecordChatNestedCallAdmissionRow{}, err
			}
			return forkdb.RecordChatNestedCallAdmissionRow{}, xerrors.New("connection reset")
		})
		_, tool, out := tp.rewrite(t, f, scope, forkCLITouchedReadme, forkCLITouchedNotes)
		requireForkCLIError(t, out, forkclitool.CallError, forkclitool.ErrorInternal)
		require.Empty(t, tool.calls(), "the call does not run")

		prompt := tp.systemPrompt(t)
		require.Contains(t, prompt, forkCLITouchedTxtRule)
		require.NotContains(t, prompt, forkCLITouchedMDRule)
	})
}
