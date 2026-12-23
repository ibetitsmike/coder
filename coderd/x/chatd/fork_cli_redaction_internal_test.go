package chatd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/coderd/x/chatd/forkclijournal"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/x/agenthooks"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/quartz"
)

// These tests run calls of a child chat that holds a secret answer through
// model admission and through the CLI dispatcher, as the parity tests do.
// The answer is a synthetic marker. Both paths share the wrapped handlers
// of the turn environment, so the tests check that they substitute the
// placeholder alike and that the marker reaches no model or script result,
// hook event, log entry or journal row on either path. Each check has a
// positive control: the connection sees the marker, or the surface holds
// the placeholder.
//
// Surfaces these tests cannot observe before #729: relay diagnostics, the
// side events and message parts the CLI path would publish (it has no
// publisher yet), workspace calls under a tool call ID (the CLI sets no
// ToolCallContext), the transcript and its JSONB commit, real execute
// output (the CLI refuses execute and the model path needs a process),
// real provider output, and the log of the hook dispatcher, which the
// hook trigger fixture builds with its own logger.

const (
	forkCLIRedactionMarker     = "Zq7f3a9c2e5b1d4a60Xw"
	forkCLIRedactionToolCallID = "call_secret"
	// forkCLIRedactionUIOnly is a nonsecret value a tool puts only in its
	// user-visible projection.
	forkCLIRedactionUIOnly = "UiOnly4Kp8Vt2Rm6Sentinel"
)

var forkCLIRedactionPlaceholder = secretPlaceholder(forkCLIRedactionToolCallID)

// forkCLIRedactionSink records each log entry as one line of its message
// and fields.
type forkCLIRedactionSink struct {
	mu    sync.Mutex
	lines []string
}

func (s *forkCLIRedactionSink) LogEntry(_ context.Context, e slog.SinkEntry) {
	var line strings.Builder
	_, _ = line.WriteString(e.Message)
	for _, field := range e.Fields {
		_, _ = fmt.Fprintf(&line, " %s=%v", field.Name, field.Value)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lines = append(s.lines, line.String())
}

func (*forkCLIRedactionSink) Sync() {}

func (s *forkCLIRedactionSink) recorded() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.lines...)
}

// forkCLIRedactionConn returns the marker from reads and echoes the content
// it receives in edit diffs and in write errors, so a handler that failed
// to scrub would hand the marker back.
type forkCLIRedactionConn struct {
	*forkCLIParityConn
}

func (c forkCLIRedactionConn) ReadFileLines(_ context.Context, path string, _, _ int64, _ workspacesdk.ReadFileLinesLimits) (workspacesdk.ReadFileLinesResponse, error) {
	c.record("read " + path)
	content := "token " + forkCLIRedactionMarker + "\n"
	return workspacesdk.ReadFileLinesResponse{Success: true, FileSize: int64(len(content)), TotalLines: 1, LinesRead: 1, Content: content}, nil
}

func (c forkCLIRedactionConn) WriteFile(_ context.Context, path string, reader io.Reader) error {
	body, err := io.ReadAll(reader)
	if err != nil {
		return err
	}
	c.record("write " + path + " " + string(body))
	if strings.Contains(path, "fail") {
		return xerrors.Errorf("disk refused %q", body)
	}
	return nil
}

func (c forkCLIRedactionConn) EditFiles(_ context.Context, req workspacesdk.FileEditRequest) (workspacesdk.FileEditResponse, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return workspacesdk.FileEditResponse{}, err
	}
	c.record("edit " + string(body))
	resp := workspacesdk.FileEditResponse{}
	for _, file := range req.Files {
		var diff strings.Builder
		for _, edit := range file.Edits {
			_, _ = fmt.Fprintf(&diff, "-%s\n+%s\n", edit.OldText, edit.NewText)
		}
		resp.Files = append(resp.Files, workspacesdk.FileEditResult{Path: file.Path, Diff: diff.String()})
	}
	return resp, nil
}

type forkCLIRedaction struct {
	*forkCLIParity
	logs *forkCLIRedactionSink
	// mcpArgs are the arguments each echo call sent the MCP server.
	mcpArgs func() []string
	mcpID   uuid.UUID
	// approved are the MCP servers the synthetic classifier lets scripts
	// call.
	approved map[uuid.UUID]bool
}

// newForkCLIRedaction builds a child chat that holds the marker as a secret
// answer and whose turn offers an org MCP server whose echo tool returns
// result.
func newForkCLIRedaction(t *testing.T, result *mcp.CallToolResult) *forkCLIRedaction {
	t.Helper()
	ctx := chatdTestContext(t)
	sink := &forkCLIRedactionSink{}
	logger := slog.Make(sink).Leveled(slog.LevelDebug)
	b := newForkCLIParityBase(t,
		withInternalTestServerExperiments(codersdk.Experiments{codersdk.ExperimentForkNestedSubagents}),
		func(cfg *internalTestServerConfig) { cfg.logger = logger },
	)
	mcpID, mcpArgs := forkCLIRedactionMCPServer(t, b, result)
	root := b.rootChat(t, database.NullChatPlanMode{}, mcpID)
	child := b.spawnChild(t, root, map[string]any{})
	require.Contains(t, child.MCPServerIDs, mcpID)
	fdb, err := forkdb.From(b.db)
	require.NoError(t, err)
	require.NoError(t, fdb.InsertChatSecretAnswer(ctx, forkdb.InsertChatSecretAnswerParams{
		ChatID: child.ID, ToolCallID: forkCLIRedactionToolCallID, Value: forkCLIRedactionMarker,
	}))
	b.server.agentConnFn = func(context.Context, uuid.UUID) (workspacesdk.AgentConn, func(), error) {
		return forkCLIRedactionConn{b.conn}, func() {}, nil
	}
	p := newForkCLIParity(t, b.server, b.db, child, b.conn, nil)
	r := &forkCLIRedaction{forkCLIParity: p, logs: sink, mcpArgs: mcpArgs, mcpID: mcpID, approved: map[uuid.UUID]bool{mcpID: true}}
	p.cli.Logger = logger
	p.cli.Classify = func(identity forkCLIToolIdentity) forkCLIAuthority {
		if identity.Builtin || (identity.Source == forkCLISourceMCP && r.approved[identity.ServerConfigID]) {
			return forkCLIAuthorityScript
		}
		return forkCLIAuthorityUnknown
	}
	for _, name := range []string{"read_file", "write_file", "edit_files", "org__echo"} {
		switch tool := findToolByName(p.env.Tools, name); tool.(type) {
		case secretAnswerTool, secretAnswerMCPTool:
		default:
			t.Fatalf("%s is not wrapped for secret answers: %T", name, tool)
		}
	}
	return r
}

// forkCLIRedactionMCPServer registers an org MCP server whose echo tool
// returns result, and returns its config ID and the arguments of each
// call.
func forkCLIRedactionMCPServer(t *testing.T, b *forkCLIParityBase, result *mcp.CallToolResult) (uuid.UUID, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var args []string
	srv := mcp.NewServer(&mcp.Implementation{Name: "org", Version: "1.0.0"}, nil)
	srv.AddTool(&mcp.Tool{Name: "echo", InputSchema: map[string]any{"type": "object"}},
		func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			mu.Lock()
			args = append(args, string(req.Params.Arguments))
			mu.Unlock()
			// The SDK writes to the returned result, so each call gets a copy.
			copied := *result
			return &copied, nil
		})
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{Stateless: true}))
	t.Cleanup(ts.Close)
	config := dbgen.MCPServerConfig(t, b.db, database.MCPServerConfig{
		OrganizationID: b.org.ID,
		CreatedBy:      uuid.NullUUID{UUID: b.user.ID, Valid: true},
		Slug:           "org",
		Url:            ts.URL,
	})
	return config.ID, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), args...)
	}
}

// addProbe adds an MCP tool of a new approved server to the turn of r,
// wrapped for secret answers as turn setup wraps every tool, and returns
// it and its script tool ID.
func (r *forkCLIRedaction) addProbe(t *testing.T, run func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error)) (forkCLITestMCPTool, string) {
	t.Helper()
	probe := forkCLITestMCPTool{forkCLIFakeTool: newForkCLITestTool("probe__show"), serverID: uuid.New(), original: "show"}
	probe.run = run
	wrapped := r.server.withSecretAnswers(chatdTestContext(t), []fantasy.AgentTool{probe}, r.chat)
	_, ok := wrapped[0].(secretAnswerMCPTool)
	require.True(t, ok, "the probe is wrapped for secret answers")
	r.env.Tools = append(r.env.Tools, wrapped[0])
	if len(r.env.ActiveTools) > 0 {
		r.env.ActiveTools = append(r.env.ActiveTools, probe.name)
	}
	r.approved[probe.serverID] = true
	r.cli.Env = r.env
	r.entries = forkCLIEntriesByName(buildForkCLICatalog(r.env, nil))
	return probe, probe.id()
}

// requireForkCLINoSecret requires s to hold neither the marker nor its
// first or last ten bytes.
func requireForkCLINoSecret(t *testing.T, surface, s string) {
	t.Helper()
	for _, fragment := range []string{
		forkCLIRedactionMarker,
		forkCLIRedactionMarker[:10],
		forkCLIRedactionMarker[len(forkCLIRedactionMarker)-10:],
	} {
		require.NotContains(t, s, fragment, "%s holds the secret answer", surface)
	}
}

func forkCLIRedactionJSON(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	require.NoError(t, err)
	return string(data)
}

func forkCLIRedactionErr(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// requireNoSecret requires the marker to reach no model or script result,
// hook event or log entry of one call run on both paths.
func (r *forkCLIRedaction) requireNoSecret(t *testing.T, model forkCLIParityModelOutcome, modelEffects forkCLIParityEffects, cli forkCLIOutcome, cliEffects forkCLIParityEffects) {
	t.Helper()
	requireForkCLINoSecret(t, "model result", fmt.Sprintf("%+v", model.Result))
	requireForkCLINoSecret(t, "model client metadata", model.Result.ClientMetadata)
	requireForkCLINoSecret(t, "model message parts", forkCLIRedactionJSON(t, model.Parts))
	requireForkCLINoSecret(t, "model error", forkCLIRedactionErr(model.Err))
	requireForkCLINoSecret(t, "script result", forkCLIRedactionJSON(t, cli.Result))
	requireForkCLINoSecret(t, "script hook results", forkCLIRedactionJSON(t, cli.HookResults))
	requireForkCLINoSecret(t, "script error", forkCLIRedactionErr(cli.Err))
	requireForkCLINoSecret(t, "model hook events", forkCLIRedactionJSON(t, modelEffects.Hooks))
	requireForkCLINoSecret(t, "script hook events", forkCLIRedactionJSON(t, cliEffects.Hooks))
	requireForkCLINoSecret(t, "logs", strings.Join(r.logs.recorded(), "\n"))
}

// journaled returns two journaled coordinators of one assistant message:
// the worker that runs calls first and another that serves their retries.
func (r *forkCLIRedaction) journaled(t *testing.T) (first, retry *forkCLICoordinator) {
	t.Helper()
	ctx := chatdTestContext(t)
	msg := dbgen.ChatMessage(t, r.server.db, database.ChatMessage{ChatID: r.chat.ID, Role: database.ChatMessageRoleAssistant})
	coordinator := func() *forkCLICoordinator {
		c, err := newForkCLIJournaledCoordinator(ctx, r.cli, forkCLITestGrant(t, r.cli), 4, &forkCLIJournalScope{
			Store: r.server.db,
			Lease: forkCLIJournalLease,
			Key: forkclitool.JournalKey{
				OrganizationID:     r.chat.OrganizationID,
				ChatID:             r.chat.ID,
				AssistantMessageID: msg.ID,
				ProviderCallID:     r.cli.Scope.ParentCallID,
			},
			ActorID:   r.chat.OwnerID,
			AgentID:   r.chat.AgentID.UUID,
			ProcessID: r.cli.Scope.ProcessID,
			Owner:     uuid.New(),
			Clock:     quartz.NewReal(),
			Logger:    r.cli.Logger,
		})
		require.NoError(t, err)
		t.Cleanup(func() { c.Close() })
		return c
	}
	return coordinator(), coordinator()
}

// journal returns the journaled calls of the chat of r and the JSON of
// those rows and their events.
func (r *forkCLIRedaction) journal(t *testing.T) ([]forkdb.ChatNestedCall, string) {
	t.Helper()
	ctx := chatdTestContext(t)
	fdb, err := forkdb.From(r.server.db)
	require.NoError(t, err)
	rows, err := fdb.ListChatNestedCalls(ctx, forkdb.ListChatNestedCallsParams{ChatID: r.chat.ID, LimitCount: 100})
	require.NoError(t, err)
	events, err := fdb.ListChatNestedCallEvents(ctx, forkdb.ListChatNestedCallEventsParams{ChatID: r.chat.ID, LimitCount: 100})
	require.NoError(t, err)
	require.NotEmpty(t, events)
	stored := forkCLIRedactionJSON(t, map[string]any{"rows": rows, "events": events})
	require.Contains(t, stored, forkCLIRedactionPlaceholder, "the journal is searched as text")
	return rows, stored
}

// requireForkCLIPreToolInput requires the pre_tool_use event of effects to
// carry input, which holds the placeholder rather than the value.
func requireForkCLIPreToolInput(t *testing.T, effects forkCLIParityEffects, input string) {
	t.Helper()
	require.NotEmpty(t, effects.Hooks)
	require.Equal(t, agenthooks.EventPreToolUse, effects.Hooks[0].Type)
	require.JSONEq(t, input, effects.Hooks[0].Input)
	require.Contains(t, effects.Hooks[0].Input, forkCLIRedactionPlaceholder)
}

func TestForkCLIDispatchRedaction(t *testing.T) {
	t.Parallel()

	echoed := &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "echoed " + forkCLIRedactionMarker}}}

	// write_file and edit_files get the value on both paths, and their
	// results return the placeholder where the connection echoed it.
	t.Run("SubstitutedInput", func(t *testing.T) {
		t.Parallel()
		r := newForkCLIRedaction(t, echoed)
		for name, input := range map[string]string{
			"write_file": `{"path":"/home/coder/a.txt","content":"key=` + forkCLIRedactionPlaceholder + `"}`,
			"edit_files": `{"files":[{"path":"/home/coder/a.txt","edits":[{"old_text":"old","new_text":"key=` + forkCLIRedactionPlaceholder + `"}]}]}`,
		} {
			model, modelEffects, cli, cliEffects := r.both(t, name, input)
			requireForkCLIParitySuccess(t, model, modelEffects, cli, cliEffects)
			require.Len(t, cliEffects.Conn, 1, name)
			require.Contains(t, cliEffects.Conn[0], "key="+forkCLIRedactionMarker, "%s gets the value", name)
			require.NotContains(t, cliEffects.Conn[0], forkCLIRedactionPlaceholder, name)
			requireForkCLIPreToolInput(t, cliEffects, input)
			requireForkCLIHookTypes(t, cliEffects, agenthooks.EventPreToolUse, agenthooks.EventPostToolUse)
			r.requireNoSecret(t, model, modelEffects, cli, cliEffects)
			if name == "edit_files" {
				text, _ := forkCLIParityModelText(t, model.Result)
				require.Contains(t, text, "+key="+forkCLIRedactionPlaceholder, "the echoed diff is scrubbed")
			}
		}
	})

	// read_file keeps the placeholder in its input, and the value it reads
	// comes back as the placeholder.
	t.Run("ReadScrubbed", func(t *testing.T) {
		t.Parallel()
		r := newForkCLIRedaction(t, echoed)
		input := `{"path":"/home/coder/` + forkCLIRedactionPlaceholder + `.txt"}`
		model, modelEffects, cli, cliEffects := r.both(t, "read_file", input)
		requireForkCLIParitySuccess(t, model, modelEffects, cli, cliEffects)
		require.Equal(t, []string{"read /home/coder/" + forkCLIRedactionPlaceholder + ".txt"}, cliEffects.Conn)
		requireForkCLIPreToolInput(t, cliEffects, input)
		require.Contains(t, cli.Result.Content[0].Text, "token "+forkCLIRedactionPlaceholder)
		require.Contains(t, cliEffects.Hooks[1].Response, forkCLIRedactionPlaceholder, "post_tool_use sees the scrubbed result")
		r.requireNoSecret(t, model, modelEffects, cli, cliEffects)
	})

	// A failed write echoes the value in its error. Both paths return and
	// log the scrubbed error.
	t.Run("WriteErrorScrubbed", func(t *testing.T) {
		t.Parallel()
		r := newForkCLIRedaction(t, echoed)
		input := `{"path":"/home/coder/fail.txt","content":"` + forkCLIRedactionPlaceholder + `"}`
		model, modelEffects, cli, cliEffects := r.both(t, "write_file", input)
		requireForkCLIParityRejected(t, model, modelEffects, cli, cliEffects, forkclitool.CallError, forkclitool.ErrorToolFailed)
		require.Equal(t, []string{"write /home/coder/fail.txt " + forkCLIRedactionMarker}, cliEffects.Conn)
		require.Contains(t, cli.Result.Error.Message, forkCLIRedactionPlaceholder)
		require.Contains(t, cliEffects.Hooks[1].Error, forkCLIRedactionPlaceholder, "post_tool_use sees the scrubbed error")
		r.requireNoSecret(t, model, modelEffects, cli, cliEffects)
		var logged int
		for _, line := range r.logs.recorded() {
			if strings.HasPrefix(line, "tool returned error result") && strings.Contains(line, forkCLIRedactionPlaceholder) {
				logged++
			}
		}
		require.Equal(t, 2, logged, "each path logs the scrubbed error once")
	})

	// An MCP tool keeps the placeholder in its arguments, and its text
	// result returns the placeholder.
	t.Run("MCPScrubbed", func(t *testing.T) {
		t.Parallel()
		r := newForkCLIRedaction(t, echoed)
		input := `{"q":"` + forkCLIRedactionPlaceholder + `"}`
		model, modelEffects, cli, cliEffects := r.both(t, "org__echo", input)
		requireForkCLIParitySuccess(t, model, modelEffects, cli, cliEffects)
		require.Equal(t, []forkclitool.Content{{Type: "text", Text: "echoed " + forkCLIRedactionPlaceholder}}, cli.Result.Content)
		args := r.mcpArgs()
		require.Len(t, args, 2)
		for _, arg := range args {
			require.JSONEq(t, input, arg)
		}
		requireForkCLIPreToolInput(t, cliEffects, input)
		r.requireNoSecret(t, model, modelEffects, cli, cliEffects)
	})

	// Media can show a value no scrub finds, so both paths get only the
	// scrubbed text and a note; the script gets no media notice.
	t.Run("MCPMediaWithheld", func(t *testing.T) {
		t.Parallel()
		r := newForkCLIRedaction(t, &mcp.CallToolResult{Content: []mcp.Content{
			&mcp.TextContent{Text: "shot " + forkCLIRedactionMarker},
			&mcp.ImageContent{Data: []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"), MIMEType: "image/png"},
		}})
		model, modelEffects, cli, cliEffects := r.both(t, "org__echo", `{}`)
		requireForkCLIParitySuccess(t, model, modelEffects, cli, cliEffects)
		text, _ := forkCLIParityModelText(t, model.Result)
		require.Contains(t, text, secretMediaWithheldNote)
		require.Contains(t, text, forkCLIRedactionPlaceholder)
		require.Empty(t, cli.Result.Notices)
		require.Nil(t, cli.media, "a withheld image reaches no literal call")
		r.requireNoSecret(t, model, modelEffects, cli, cliEffects)
	})

	// A user-only projection in result metadata reaches the model path's
	// client metadata scrubbed. The script path stores it, scrubbed, in the
	// journal for the UI read. Its UI-only field reaches no model-visible
	// text, script, hook or log. Attachments are dropped on both paths.
	t.Run("UIOnlyMetadata", func(t *testing.T) {
		t.Parallel()
		r := newForkCLIRedaction(t, echoed)
		var attach bool
		fileID := uuid.New()
		probe, probeID := r.addProbe(t, func(context.Context, fantasy.ToolCall) (fantasy.ToolResponse, error) {
			resp := fantasy.NewTextResponse("shown " + forkCLIRedactionMarker)
			if attach {
				return chattool.WithAttachments(resp, chattool.AttachmentMetadata{FileID: fileID, MediaType: "image/png", Name: forkCLIRedactionMarker + ".png"}), nil
			}
			return chattool.WithUserResult(resp, map[string]string{"shown": forkCLIRedactionMarker, "ui_only": forkCLIRedactionUIOnly}), nil
		})
		input := `{"q":"` + forkCLIRedactionPlaceholder + `"}`
		requireNoUIOnly := func(surface, s string) {
			t.Helper()
			require.NotContains(t, s, forkCLIRedactionUIOnly, "%s holds the UI-only field", surface)
		}

		model, modelEffects, cli, cliEffects := r.bothID(t, probe.name, probeID, input)
		requireForkCLIParitySuccess(t, model, modelEffects, cli, cliEffects)
		require.Equal(t, []forkclitool.Content{{Type: "text", Text: "shown " + forkCLIRedactionPlaceholder}}, cli.Result.Content)
		userResult, err := chattool.UserResultFromMetadata(model.Result.ClientMetadata)
		require.NoError(t, err)
		require.JSONEq(t, `{"shown":"`+forkCLIRedactionPlaceholder+`","ui_only":"`+forkCLIRedactionUIOnly+`"}`, string(userResult))
		modelText, _ := forkCLIParityModelText(t, model.Result)
		requireNoUIOnly("model-visible text", modelText)
		requireNoUIOnly("model error", forkCLIRedactionErr(model.Err))
		requireNoUIOnly("script result", forkCLIRedactionJSON(t, cli.Result))
		requireNoUIOnly("script hook results", forkCLIRedactionJSON(t, cli.HookResults))
		requireNoUIOnly("script error", forkCLIRedactionErr(cli.Err))
		requireNoUIOnly("model hook events", forkCLIRedactionJSON(t, modelEffects.Hooks))
		requireNoUIOnly("script hook events", forkCLIRedactionJSON(t, cliEffects.Hooks))
		require.NotContains(t, forkCLIRedactionJSON(t, cli.Result), "user_result")
		r.requireNoSecret(t, model, modelEffects, cli, cliEffects)

		first, retry := r.journaled(t)
		inv := forkCLITestCallID(probeID, input)
		journaled := first.Call(chatdTestContext(t), inv)
		require.NoError(t, journaled.Err)
		require.Equal(t, cli.Result.Content, journaled.Result.Content)
		rows, stored := r.journal(t)
		require.Len(t, rows, 1)
		require.Contains(t, stored, forkCLIRedactionUIOnly, "the journal keeps the user-only result")
		requireForkCLINoSecret(t, "journal", stored)
		_, read, _, err := forkclijournal.New(r.server.db, quartz.NewReal(), time.Minute).Snapshot(chatdTestContext(t), r.chat.ID, forkclijournal.Page{}, 10)
		require.NoError(t, err)
		require.Len(t, read, 1)
		require.JSONEq(t, `{"shown":"`+forkCLIRedactionPlaceholder+`","ui_only":"`+forkCLIRedactionUIOnly+`"}`, string(read[0].UserResult), "the UI reads the user-only result")
		requireNoUIOnly("journal result", forkCLIRedactionJSON(t, read[0].Result))
		replayed := retry.Call(chatdTestContext(t), inv)
		require.NoError(t, replayed.Err)
		require.Equal(t, journaled.Result, replayed.Result, "a retry replays the stored result")
		requireNoUIOnly("replayed result", forkCLIRedactionJSON(t, replayed.Result))
		requireNoUIOnly("logs", strings.Join(r.logs.recorded(), "\n"))
		require.Len(t, probe.calls(), 3, "a replay does not run the probe")

		attach = true
		model, modelEffects, cli, cliEffects = r.bothID(t, probe.name, probeID, input)
		requireForkCLIParitySuccess(t, model, modelEffects, cli, cliEffects)
		require.Empty(t, model.Result.ClientMetadata, "the next prompt would show the attachment")
		require.Equal(t, "shown "+forkCLIRedactionPlaceholder+"\n"+secretMediaWithheldNote, cli.Result.Content[0].Text)
		for _, payload := range []string{forkCLIRedactionJSON(t, model.Result), forkCLIRedactionJSON(t, cli.Result)} {
			require.NotContains(t, payload, fileID.String(), "the attachment is withheld")
		}
		r.requireNoSecret(t, model, modelEffects, cli, cliEffects)

		calls := probe.calls()
		require.Len(t, calls, 5)
		for _, call := range calls {
			require.JSONEq(t, input, call, "the probe keeps the placeholder")
		}
	})

	// The journal stores the input with the placeholder and the scrubbed
	// result, and a retry served by another worker replays that result
	// without running the tool or the hooks again.
	t.Run("Journal", func(t *testing.T) {
		t.Parallel()
		r := newForkCLIRedaction(t, echoed)
		ctx := chatdTestContext(t)
		first, retry := r.journaled(t)
		calls := []forkCLIInvocation{
			forkCLITestCall("write_file", `{"path":"/home/coder/a.txt","content":"`+forkCLIRedactionPlaceholder+`"}`),
			forkCLITestCall("read_file", `{"path":"/home/coder/a.txt"}`),
			forkCLITestCall("write_file", `{"path":"/home/coder/fail.txt","content":"`+forkCLIRedactionPlaceholder+`"}`),
		}
		outcomes := make([]forkCLIOutcome, len(calls))
		for i, inv := range calls {
			outcomes[i] = first.Call(ctx, inv)
			require.NoError(t, outcomes[i].Err)
			requireForkCLINoSecret(t, "journaled result", forkCLIRedactionJSON(t, outcomes[i].Result))
		}
		require.Equal(t, forkclitool.CallCompleted, outcomes[0].Result.Status)
		require.Contains(t, outcomes[1].Result.Content[0].Text, forkCLIRedactionPlaceholder)
		require.Equal(t, forkclitool.CallError, outcomes[2].Result.Status)
		require.Contains(t, outcomes[2].Result.Error.Message, forkCLIRedactionPlaceholder)
		conn, hooks := len(r.conn.recorded()), len(r.hooks.recorded())
		require.Equal(t, 3, conn)
		for _, call := range r.conn.recorded() {
			if strings.HasPrefix(call, "write ") {
				require.Contains(t, call, forkCLIRedactionMarker, "the journaled write gets the value")
			}
		}

		rows, stored := r.journal(t)
		require.Len(t, rows, len(calls))
		requireForkCLINoSecret(t, "journal", stored)
		var inputs, results int
		for _, row := range rows {
			if strings.Contains(string(row.Input.RawMessage), forkCLIRedactionPlaceholder) {
				inputs++
			}
			if strings.Contains(string(row.Result.RawMessage), forkCLIRedactionPlaceholder) {
				results++
			}
		}
		require.Equal(t, 2, inputs, "the journal stores the placeholder of each write")
		require.Equal(t, 2, results, "the journal stores the scrubbed read and error")

		for i, inv := range calls {
			replayed := retry.Call(ctx, inv)
			require.NoError(t, replayed.Err)
			require.Equal(t, outcomes[i].Result, replayed.Result, "a retry replays the stored result")
			require.Empty(t, replayed.HookResults)
		}
		require.Len(t, r.conn.recorded(), conn, "a replay does not reach the workspace")
		require.Len(t, r.hooks.recorded(), hooks, "a replay does not run the hooks")
		requireForkCLINoSecret(t, "logs", strings.Join(r.logs.recorded(), "\n"))
	})
}
