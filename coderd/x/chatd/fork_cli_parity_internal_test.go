package chatd

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"cdr.dev/slog/v3/sloggers/slogtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/x/chatd/chaterror"
	"github.com/coder/coder/v2/coderd/x/chatd/chathooks"
	"github.com/coder/coder/v2/coderd/x/chatd/chatloop"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/coderd/x/chatd/mcpclient"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/x/agenthooks"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/quartz"
	"github.com/coder/safedial"
)

// These tests run one call through model admission and through the CLI
// dispatcher on the same server-built turn environment, so both paths use
// the same wrapped handlers, hook trigger and workspace connection. They
// compare what each path did: the handler inputs the connection saw, the
// MCP invocations, the hook events and the result. Where the CLI is meant
// to be narrower, the test asserts the narrower outcome.
//
// Integration boundaries left to #729: grant and relay scope, relay
// diagnostics, the full generation and commit path with JSONB persistence,
// and transcript checks. runModel mirrors the execution options of
// generation.go rather than calling it, so it does not prove those options
// stay in sync.

const (
	forkCLIParityHome        = "/home/coder"
	forkCLIParityModelCallID = "call_model_1"
)

// forkCLIParityConn is a workspace connection that records each file call.
type forkCLIParityConn struct {
	workspacesdk.AgentConn

	mu    sync.Mutex
	calls []string
}

func (c *forkCLIParityConn) record(call string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, call)
}

func (c *forkCLIParityConn) recorded() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.calls...)
}

func (*forkCLIParityConn) SetExtraHeaders(http.Header) {}

func (*forkCLIParityConn) LS(context.Context, string, workspacesdk.LSRequest) (workspacesdk.LSResponse, error) {
	return workspacesdk.LSResponse{AbsolutePathString: forkCLIParityHome}, nil
}

func (c *forkCLIParityConn) ResolvePath(_ context.Context, path string) (string, error) {
	c.record("resolve " + path)
	return path, nil
}

func (c *forkCLIParityConn) ReadFileLines(_ context.Context, path string, _, _ int64, _ workspacesdk.ReadFileLinesLimits) (workspacesdk.ReadFileLinesResponse, error) {
	c.record("read " + path)
	return workspacesdk.ReadFileLinesResponse{Success: true, FileSize: 9, TotalLines: 1, LinesRead: 1, Content: "contents\n"}, nil
}

func (c *forkCLIParityConn) WriteFile(_ context.Context, path string, reader io.Reader) error {
	body, err := io.ReadAll(reader)
	if err != nil {
		return err
	}
	c.record("write " + path + " " + string(body))
	return nil
}

func (c *forkCLIParityConn) EditFiles(_ context.Context, req workspacesdk.FileEditRequest) (workspacesdk.FileEditResponse, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return workspacesdk.FileEditResponse{}, err
	}
	c.record("edit " + string(body))
	resp := workspacesdk.FileEditResponse{}
	for _, file := range req.Files {
		resp.Files = append(resp.Files, workspacesdk.FileEditResult{Path: file.Path, Diff: "--- a\n+++ b\n-old\n+new\n"})
	}
	return resp, nil
}

type forkCLIParityBase struct {
	server *Server
	db     database.Store
	user   database.User
	org    database.Organization
	model  database.ChatModelConfig
	conn   *forkCLIParityConn
}

func newForkCLIParityBase(t *testing.T, opts ...internalTestServerOpt) *forkCLIParityBase {
	t.Helper()
	db, ps := dbtestutil.NewDB(t)
	server := newInternalTestServer(t, db, ps, append([]internalTestServerOpt{withInternalTestServerTransportFactory(&aibridgeTestFactory{})}, opts...)...)
	server.mcpHTTPClient = mcpclient.NewHTTPClient(nil, safedial.WithAllowedPrefixes(netip.MustParsePrefix("127.0.0.0/8")))
	user, org, model := seedInternalChatDeps(t, db)
	b := &forkCLIParityBase{server: server, db: db, user: user, org: org, model: model, conn: &forkCLIParityConn{}}
	server.agentConnFn = func(context.Context, uuid.UUID) (workspacesdk.AgentConn, func(), error) {
		return b.conn, func() {}, nil
	}
	return b
}

// mcpServer registers an MCP server config in org whose echo tool returns
// result, and returns the config ID and the count of echo invocations.
func (b *forkCLIParityBase) mcpServer(t *testing.T, orgID uuid.UUID, slug string, allowInPlanMode bool, result *mcp.CallToolResult) (uuid.UUID, *atomic.Int32) {
	t.Helper()
	calls := &atomic.Int32{}
	srv := mcp.NewServer(&mcp.Implementation{Name: slug, Version: "1.0.0"}, nil)
	srv.AddTool(&mcp.Tool{Name: "echo", InputSchema: map[string]any{"type": "object"}},
		func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			calls.Add(1)
			// The SDK writes to the returned result, so each call gets a copy.
			copied := *result
			return &copied, nil
		})
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{Stateless: true}))
	t.Cleanup(ts.Close)
	config := dbgen.MCPServerConfig(t, b.db, database.MCPServerConfig{
		OrganizationID:  orgID,
		CreatedBy:       uuid.NullUUID{UUID: b.user.ID, Valid: true},
		Slug:            slug,
		Url:             ts.URL,
		AllowInPlanMode: allowInPlanMode,
	})
	return config.ID, calls
}

func (b *forkCLIParityBase) rootChat(t *testing.T, planMode database.NullChatPlanMode, mcpServerIDs ...uuid.UUID) database.Chat {
	t.Helper()
	return b.rootChatWith(t, planMode, nil, mcpServerIDs...)
}

// rootChatWith runs seed on the new workspace agent before the chat is
// created, so the chat pins what seed stores for the agent.
func (b *forkCLIParityBase) rootChatWith(t *testing.T, planMode database.NullChatPlanMode, seed func(database.WorkspaceAgent), mcpServerIDs ...uuid.UUID) database.Chat {
	t.Helper()
	ctx := chatdTestContext(t)
	workspace, build, agent := seedWorkspaceBinding(t, b.db, b.user.ID)
	if seed != nil {
		seed(agent)
	}
	opts := CreateOptions{
		OrganizationID:     b.org.ID,
		OwnerID:            b.user.ID,
		WorkspaceID:        uuid.NullUUID{UUID: workspace.ID, Valid: true},
		BuildID:            uuid.NullUUID{UUID: build.ID, Valid: true},
		AgentID:            uuid.NullUUID{UUID: agent.ID, Valid: true},
		Title:              "parity",
		ModelConfigID:      b.model.ID,
		InitialUserContent: []codersdk.ChatMessagePart{codersdk.ChatMessageText("hello")},
		MCPServerIDs:       mcpServerIDs,
		PlanMode:           planMode,
	}
	chat, err := b.server.CreateChat(ctx, opts)
	require.NoError(t, err)
	chat, err = b.db.GetChatByID(ctx, chat.ID)
	require.NoError(t, err)
	require.Equal(t, planMode, chat.PlanMode)
	return chat
}

type forkCLIParity struct {
	server *Server
	chat   database.Chat
	env    turnEnvironment
	conn   *forkCLIParityConn
	hooks  *forkCLIHookConsumer
	cli    *forkCLIDispatcher
	// entries is the CLI catalog of env by model-facing name.
	entries map[string]forkCLICatalogEntry
}

// newForkCLIParity installs a recording hook trigger on server and builds
// the turn environment of chat. Both paths of the fixture use that one
// environment. The CLI dispatcher classifies only builtins as script tools.
func newForkCLIParity(t *testing.T, server *Server, db database.Store, chat database.Chat, conn *forkCLIParityConn, respond func(forkCLIHookEvent) (int, string)) *forkCLIParity {
	t.Helper()
	ctx := chatdTestContext(t)
	trigger, consumer := newForkCLIHookTrigger(t, respond)
	server.hooks = trigger
	messages, err := db.GetChatMessagesByChatID(ctx, database.GetChatMessagesByChatIDParams{ChatID: chat.ID})
	require.NoError(t, err)
	env, err := server.buildTurnEnvironment(ctx, generationPrepareInput{Chat: chat, Messages: messages})
	require.NoError(t, err)
	t.Cleanup(env.Close)
	return &forkCLIParity{
		server: server,
		chat:   chat,
		env:    env,
		conn:   conn,
		hooks:  consumer,
		cli: &forkCLIDispatcher{
			Env: env,
			Scope: forkCLIGrantScope{
				ActorID:        chat.OwnerID,
				OrganizationID: chat.OrganizationID,
				ChatID:         chat.ID,
				AgentID:        chat.AgentID.UUID,
				WorkspaceID:    chat.WorkspaceID.UUID,
				ProcessID:      "proc-parity",
				ParentCallID:   "call_bash_parity",
			},
			Hooks:    server.hooks,
			HookChat: chathooks.ChatFor(chat, nil),
			Classify: forkCLIBuiltinOnly,
			// ToolCallContext is unset: the CLI path does not yet give
			// workspace calls a tool call ID. That is a #729 gap.
			Stages:  server.stages,
			Logger:  slogtest.Make(t, &slogtest.Options{IgnoreErrors: true}),
			Metrics: server.metrics,
		},
		entries: forkCLIEntriesByName(buildForkCLICatalog(env, nil)),
	}
}

type forkCLIParityModelOutcome struct {
	// Result is the tool result the step would commit for the call.
	Result fantasy.ToolResultContent
	// Parts are the message parts execution published.
	Parts []codersdk.ChatMessagePart
	// Err fails the turn: an admission error discards the step.
	Err error
}

// runModel runs one model-emitted call as generation.go does: admission
// with admitStepToolCalls and ApplyAdmittedToolCalls, then the
// executeLocalTools sequence for the calls admission left unanswered. It
// mirrors the ExecuteLocalToolsOptions of executeLocalTools without a
// billing recorder, and it skips the JSONB commit between admission and
// execution, so it proves neither that those options stay in sync nor the
// full generation and commit path.
func (p *forkCLIParity) runModel(t *testing.T, name, input string) forkCLIParityModelOutcome {
	t.Helper()
	results, outcome := p.runModelCalls(t, fantasy.ToolCallContent{ToolCallID: forkCLIParityModelCallID, ToolName: name, Input: input})
	outcome.Result = results[forkCLIParityModelCallID]
	return outcome
}

// runModelCalls runs calls as one model step, as runModel does, and returns
// the result of each call by ID. The outcome's Result is unset.
func (p *forkCLIParity) runModelCalls(t *testing.T, calls ...fantasy.ToolCallContent) (map[string]fantasy.ToolResultContent, forkCLIParityModelOutcome) {
	t.Helper()
	ctx := chatdTestContext(t)
	starter := &taskStarter{server: p.server, opts: chatWorkerOptions{
		Logger: p.cli.Logger,
		Clock:  quartz.NewReal(),
	}}
	startInput := chatWorkerTaskStartInput{ChatID: p.chat.ID}
	content := make([]fantasy.Content, 0, len(calls))
	for _, call := range calls {
		content = append(content, call)
	}
	preflight, err := starter.admitStepToolCalls(ctx, startInput, p.env, content)
	if err != nil {
		return nil, forkCLIParityModelOutcome{Err: err}
	}
	content = chathooks.ApplyAdmittedToolCalls(content, preflight)
	pending := chathooks.PendingToolCalls(content)
	unanswered := withoutResolvedToolCalls(content, pending)

	var outcome forkCLIParityModelOutcome
	var mu sync.Mutex
	var executed []fantasy.Content
	if len(unanswered) > 0 {
		allowed, _, denied := partitionInvalidToolCalls(p.env, unanswered)
		provider, modelName := "", ""
		if p.env.Model.Valid() {
			provider, modelName = p.env.Model.Provider(), p.env.Model.ModelID()
		}
		if len(allowed) > 0 {
			toolCallIDs := chattool.ToolCallIDs(p.chat.ID, 1, unanswered)
			step, err := chatloop.ExecuteLocalTools(ctx, chatloop.ExecuteLocalToolsOptions{
				Tools:              p.env.Tools,
				ActiveTools:        p.env.ActiveTools,
				AllowInactiveTools: p.env.AllowInactiveTools,
				ProviderTools:      p.env.ProviderTools,
				ToolCalls:          allowed,
				ObservedToolCalls:  pending,
				ExclusiveToolNames: p.env.ExclusiveToolNames,
				BuiltinToolNames:   p.env.BuiltinToolNames,
				ModelProvider:      provider,
				ModelName:          modelName,
				ContextLimit:       p.env.ContextLimitFallback,
				UnbilledToolNames:  unbilledSubagentToolNames,
				ToolCallContext: func(ctx context.Context, tc fantasy.ToolCallContent) context.Context {
					if id, ok := toolCallIDs[tc.ToolCallID]; ok {
						return workspacesdk.WithToolCallID(ctx, id)
					}
					return ctx
				},
				Stages:     p.server.stages,
				StageModel: p.env.StageModel,
				PublishMessagePart: func(_ codersdk.ChatMessageRole, part codersdk.ChatMessagePart) {
					mu.Lock()
					defer mu.Unlock()
					outcome.Parts = append(outcome.Parts, part)
				},
				Logger:  starter.opts.Logger,
				Metrics: p.server.metrics,
				Clock:   starter.opts.Clock,
			})
			require.NoError(t, err)
			executed = step.Content
			if hookErr := chathooks.DispatchFailureFromResults(executed); hookErr != nil {
				outcome.Err = chathooks.GenerationDispatchError(agenthooks.EventUserPromptSubmit, hookErr)
			}
		}
		_, postErr := p.server.hooks.PostToolUseResults(ctx, chathooks.ChatFor(p.env.Chat, nil), executed)
		if postErr != nil && outcome.Err == nil {
			outcome.Err = chathooks.GenerationDispatchError(agenthooks.EventPostToolUse, postErr)
		}
		for _, result := range denied {
			executed = append(executed, result)
		}
		chathooks.RestoreToolCallOrder(executed, unanswered)
	}
	results := map[string]fantasy.ToolResultContent{}
	for _, block := range append(content, executed...) {
		if result, ok := asToolResultContent(block); ok {
			results[result.ToolCallID] = result
		}
	}
	return results, outcome
}

// runCLI dispatches one script call under a grant minted for it.
func (p *forkCLIParity) runCLI(t *testing.T, toolID, input string) (forkCLIOutcome, uuid.UUID) {
	t.Helper()
	inv := forkCLITestCallID(toolID, input)
	return p.cli.Dispatch(chatdTestContext(t), forkCLITestGrant(t, p.cli), inv), inv.RequestID
}

type forkCLIParityEffects struct {
	Conn  []string
	Hooks []forkCLIHookEvent
}

// effects returns what run did to the connection and the hooks. Each hook
// event must name toolUseID and the chat owner; the ID is then cleared so
// the two paths compare equal.
func (p *forkCLIParity) effects(t *testing.T, toolUseID func() string, run func()) forkCLIParityEffects {
	t.Helper()
	conn, hooks := len(p.conn.recorded()), len(p.hooks.recorded())
	run()
	out := forkCLIParityEffects{
		Conn:  append([]string(nil), p.conn.recorded()[conn:]...),
		Hooks: append([]forkCLIHookEvent(nil), p.hooks.recorded()[hooks:]...),
	}
	for i := range out.Hooks {
		require.Equal(t, toolUseID(), out.Hooks[i].ToolUseID)
		require.Equal(t, p.chat.OwnerID, out.Hooks[i].OwnerID)
		out.Hooks[i].ToolUseID = ""
	}
	return out
}

// both runs the call on each path and returns the outcomes and effects.
func (p *forkCLIParity) both(t *testing.T, name, input string) (forkCLIParityModelOutcome, forkCLIParityEffects, forkCLIOutcome, forkCLIParityEffects) {
	t.Helper()
	entry, ok := p.entries[name]
	require.True(t, ok, "CLI catalog lacks %s", name)
	return p.bothID(t, name, entry.ID, input)
}

func (p *forkCLIParity) bothID(t *testing.T, name, toolID, input string) (forkCLIParityModelOutcome, forkCLIParityEffects, forkCLIOutcome, forkCLIParityEffects) {
	t.Helper()
	var model forkCLIParityModelOutcome
	modelEffects := p.effects(t, func() string { return forkCLIParityModelCallID }, func() {
		model = p.runModel(t, name, input)
	})
	var cli forkCLIOutcome
	var requestID uuid.UUID
	cliEffects := p.effects(t, func() string { return requestID.String() }, func() {
		cli, requestID = p.runCLI(t, toolID, input)
	})
	return model, modelEffects, cli, cliEffects
}

// forkCLIParityModelText returns the text of a model result and whether it
// is an error result.
func forkCLIParityModelText(t *testing.T, result fantasy.ToolResultContent) (string, bool) {
	t.Helper()
	switch output := result.Result.(type) {
	case fantasy.ToolResultOutputContentText:
		return output.Text, false
	case fantasy.ToolResultOutputContentError:
		return forkCLIResultText(output), true
	default:
		t.Fatalf("unexpected model result %T", result.Result)
		return "", false
	}
}

// requireForkCLIParitySuccess requires both paths to complete with the same
// text, connection calls and hook events.
func requireForkCLIParitySuccess(t *testing.T, model forkCLIParityModelOutcome, modelEffects forkCLIParityEffects, cli forkCLIOutcome, cliEffects forkCLIParityEffects) {
	t.Helper()
	require.NoError(t, model.Err)
	require.NoError(t, cli.Err)
	text, isErr := forkCLIParityModelText(t, model.Result)
	require.False(t, isErr, text)
	require.Equal(t, forkclitool.CallCompleted, cli.Result.Status, cli.Result.Error)
	require.Equal(t, []forkclitool.Content{{Type: "text", Text: text}}, cli.Result.Content)
	require.Equal(t, modelEffects, cliEffects)
}

// requireForkCLIParityRejected requires both paths to reject the call with
// the same text, and to keep it from the connection and the hooks. An input
// that does not match the schema has a text of its own on the CLI path.
func requireForkCLIParityRejected(t *testing.T, model forkCLIParityModelOutcome, modelEffects forkCLIParityEffects, cli forkCLIOutcome, cliEffects forkCLIParityEffects, status forkclitool.CallStatus, code forkclitool.ErrorCode) {
	t.Helper()
	require.NoError(t, model.Err)
	require.NoError(t, cli.Err)
	text, isErr := forkCLIParityModelText(t, model.Result)
	require.True(t, isErr, text)
	requireForkCLIError(t, cli, status, code)
	if !strings.Contains(cli.Result.Error.Message, " input does not match its schema: ") {
		require.Equal(t, text, cli.Result.Error.Message)
	}
	require.Equal(t, modelEffects, cliEffects)
}

func TestForkCLIDispatchParityBuiltins(t *testing.T) {
	t.Parallel()

	newParity := func(t *testing.T, respond func(forkCLIHookEvent) (int, string)) *forkCLIParity {
		t.Helper()
		b := newForkCLIParityBase(t)
		chat := b.rootChat(t, database.NullChatPlanMode{})
		return newForkCLIParity(t, b.server, b.db, chat, b.conn, respond)
	}
	override := func(body string) func(forkCLIHookEvent) (int, string) {
		return func(forkCLIHookEvent) (int, string) {
			return http.StatusOK, `{"permission":{"decision":"allow","input_override":` + body + `}}`
		}
	}

	t.Run("ReadFile", func(t *testing.T) {
		t.Parallel()
		p := newParity(t, nil)
		model, modelEffects, cli, cliEffects := p.both(t, "read_file", `{"path":"/home/coder/a.txt"}`)
		requireForkCLIParitySuccess(t, model, modelEffects, cli, cliEffects)
		require.Equal(t, []string{"read /home/coder/a.txt"}, cliEffects.Conn)
		requireForkCLIHookTypes(t, cliEffects, agenthooks.EventPreToolUse, agenthooks.EventPostToolUse)
		// The model path publishes the result part; the CLI path has no
		// publisher. That is a #729 gap.
		require.NotEmpty(t, model.Parts)
	})

	t.Run("EditFilesDiff", func(t *testing.T) {
		t.Parallel()
		p := newParity(t, nil)
		model, modelEffects, cli, cliEffects := p.both(t, "edit_files",
			`{"files":[{"path":"/home/coder/a.txt","edits":[{"old_text":"old","new_text":"new"}]}]}`)
		requireForkCLIParitySuccess(t, model, modelEffects, cli, cliEffects)
		require.Len(t, cliEffects.Conn, 1)
		require.Contains(t, cli.Result.Content[0].Text, "+new")
	})

	t.Run("InputOverride", func(t *testing.T) {
		t.Parallel()
		p := newParity(t, override(`{"path":"/home/coder/override.txt"}`))
		model, modelEffects, cli, cliEffects := p.both(t, "read_file", `{"path":"/home/coder/a.txt"}`)
		requireForkCLIParitySuccess(t, model, modelEffects, cli, cliEffects)
		require.Equal(t, []string{"read /home/coder/override.txt"}, cliEffects.Conn)
	})

	t.Run("InvalidInput", func(t *testing.T) {
		t.Parallel()
		p := newParity(t, nil)
		for _, input := range []string{`{"path":`, `{"path":"/a","path":"/b"}`, `{"path":7}`} {
			model, modelEffects, cli, cliEffects := p.both(t, "read_file", input)
			requireForkCLIParityRejected(t, model, modelEffects, cli, cliEffects, forkclitool.CallError, forkclitool.ErrorInvalidInput)
			require.Empty(t, cliEffects.Conn, input)
			require.Empty(t, cliEffects.Hooks, input)
		}
	})

	t.Run("HookDeny", func(t *testing.T) {
		t.Parallel()
		p := newParity(t, func(forkCLIHookEvent) (int, string) {
			return http.StatusOK, `{"permission":{"decision":"deny","reason":"no reads"}}`
		})
		model, modelEffects, cli, cliEffects := p.both(t, "read_file", `{"path":"/home/coder/a.txt"}`)
		requireForkCLIParityRejected(t, model, modelEffects, cli, cliEffects, forkclitool.CallDenied, forkclitool.ErrorDenied)
		require.Empty(t, cliEffects.Conn)
		requireForkCLIHookTypes(t, cliEffects, agenthooks.EventPreToolUse)
	})

	// An override that fails the tool schema fails the turn on both paths
	// before the handler runs, as a hook dispatch failure. A duplicate key
	// fails earlier, when the hook response is decoded. The script sees only
	// the scrubbed turn failure, not the cause.
	for name, tc := range map[string]struct{ body, err string }{
		"InvalidOverride":      {`{"path":7}`, "hook input override for tool read_file"},
		"DuplicateKeyOverride": {`{"path":"/a","path":"/b"}`, `decode lifecycle hook response: duplicate key "path"`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newParity(t, override(tc.body))
			model, modelEffects, cli, cliEffects := p.both(t, "read_file", `{"path":"/home/coder/a.txt"}`)
			require.Error(t, model.Err)
			require.Equal(t, codersdk.ChatErrorKindHookDispatchFailed, chaterror.Classify(model.Err).Kind)
			requireForkCLIError(t, cli, forkclitool.CallError, forkclitool.ErrorTurnFailed)
			require.Error(t, cli.Err)
			require.ErrorContains(t, model.Err, tc.err)
			require.ErrorContains(t, cli.Err, tc.err)
			require.Equal(t, codersdk.ChatErrorKindHookDispatchFailed, chaterror.Classify(cli.Err).Kind)
			require.Equal(t, forkCLITurnFailedMessage, cli.Result.Error.Message)
			require.NotContains(t, cli.Result.Error.Message, tc.err)
			require.Equal(t, modelEffects, cliEffects)
			require.Empty(t, cliEffects.Conn)
			requireForkCLIHookTypes(t, cliEffects, agenthooks.EventPreToolUse)
		})
	}

	// The model is offered the shell and spawn_agent; a script is refused
	// both before hooks or the connection see the call.
	t.Run("RefusedBuiltins", func(t *testing.T) {
		t.Parallel()
		p := newParity(t, nil)
		for name, code := range map[string]forkclitool.ErrorCode{
			"execute":     forkclitool.ErrorUnavailable,
			"spawn_agent": forkclitool.ErrorStandalone,
		} {
			require.True(t, p.env.BuiltinToolNames[name], name)
			require.Contains(t, toolNames(p.env.Tools), name)
			var cli forkCLIOutcome
			effects := p.effects(t, func() string { return "" }, func() {
				cli, _ = p.runCLI(t, p.entries[name].ID, `{}`)
			})
			requireForkCLIError(t, cli, forkclitool.CallError, code)
			require.Equal(t, forkCLIParityEffects{}, effects, name)
		}
	})
}

func requireForkCLIHookTypes(t *testing.T, effects forkCLIParityEffects, want ...agenthooks.EventType) {
	t.Helper()
	got := make([]agenthooks.EventType, 0, len(effects.Hooks))
	for _, event := range effects.Hooks {
		got = append(got, event.Type)
	}
	require.Equal(t, want, got)
}

func TestForkCLIDispatchParityMCP(t *testing.T) {
	t.Parallel()

	text := &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "echoed"}}}
	image := &mcp.CallToolResult{Content: []mcp.Content{&mcp.ImageContent{Data: []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"), MIMEType: "image/png"}}}
	newParity := func(t *testing.T, result *mcp.CallToolResult) (*forkCLIParity, uuid.UUID, *atomic.Int32) {
		t.Helper()
		b := newForkCLIParityBase(t)
		id, calls := b.mcpServer(t, b.org.ID, "org", false, result)
		chat := b.rootChat(t, database.NullChatPlanMode{}, id)
		return newForkCLIParity(t, b.server, b.db, chat, b.conn, nil), id, calls
	}
	// approve is a synthetic classifier for one org server. No trusted MCP
	// class exists yet, so production denies every MCP tool.
	approve := func(serverID uuid.UUID) func(forkCLIToolIdentity) forkCLIAuthority {
		return func(identity forkCLIToolIdentity) forkCLIAuthority {
			if identity.Builtin || (identity.Source == forkCLISourceMCP && identity.ServerConfigID == serverID) {
				return forkCLIAuthorityScript
			}
			return forkCLIAuthorityUnknown
		}
	}

	t.Run("UnclassifiedDenied", func(t *testing.T) {
		t.Parallel()
		p, _, calls := newParity(t, text)
		model, modelEffects, cli, cliEffects := p.both(t, "org__echo", `{}`)
		text, isErr := forkCLIParityModelText(t, model.Result)
		require.False(t, isErr, text)
		require.Equal(t, "echoed", text)
		requireForkCLIHookTypes(t, modelEffects, agenthooks.EventPreToolUse, agenthooks.EventPostToolUse)
		requireForkCLIError(t, cli, forkclitool.CallError, forkclitool.ErrorUnavailable)
		require.Empty(t, cliEffects.Hooks)
		require.EqualValues(t, 1, calls.Load(), "only the model path reaches the server")
	})

	t.Run("SyntheticApproval", func(t *testing.T) {
		t.Parallel()
		p, id, calls := newParity(t, text)
		p.cli.Classify = approve(id)
		model, modelEffects, cli, cliEffects := p.both(t, "org__echo", `{"q":1}`)
		requireForkCLIParitySuccess(t, model, modelEffects, cli, cliEffects)
		requireForkCLIHookTypes(t, cliEffects, agenthooks.EventPreToolUse, agenthooks.EventPostToolUse)
		require.EqualValues(t, 2, calls.Load())
	})

	// Neither path validates MCP input, so a duplicate key reaches the
	// server on both. How JSONB persistence normalizes it is a #729 check.
	t.Run("DuplicateKeyInput", func(t *testing.T) {
		t.Parallel()
		p, id, calls := newParity(t, text)
		p.cli.Classify = approve(id)
		model, modelEffects, cli, cliEffects := p.both(t, "org__echo", `{"q":1,"q":2}`)
		requireForkCLIParitySuccess(t, model, modelEffects, cli, cliEffects)
		require.EqualValues(t, 2, calls.Load())
	})

	// A script receives a notice instead of the media the model receives.
	t.Run("MediaProjection", func(t *testing.T) {
		t.Parallel()
		p, id, calls := newParity(t, image)
		p.cli.Classify = approve(id)
		model, modelEffects, cli, cliEffects := p.both(t, "org__echo", `{}`)
		require.NoError(t, model.Err)
		media, ok := model.Result.Result.(fantasy.ToolResultOutputContentMedia)
		require.True(t, ok, "model result %T", model.Result.Result)
		require.Equal(t, "image/png", media.MediaType)
		require.NoError(t, cli.Err)
		require.Equal(t, forkclitool.CallCompleted, cli.Result.Status)
		require.Empty(t, cli.Result.Content)
		require.Equal(t, []string{"the tool returned image/png media, which scripts do not receive. Run the tool as a whole bash call to see it."}, cli.Result.Notices)
		require.NotNil(t, cli.media, "a literal call needs the image")
		require.Equal(t, modelEffects, cliEffects)
		require.EqualValues(t, 2, calls.Load())
	})

	// A config of another organization never reaches the turn. The model
	// path still dispatches hooks for the unknown name; the CLI refuses
	// the ID before hooks.
	t.Run("ForeignOrganization", func(t *testing.T) {
		t.Parallel()
		b := newForkCLIParityBase(t)
		other := dbgen.Organization(t, b.db, database.Organization{})
		id, calls := b.mcpServer(t, other.ID, "foreign", false, text)
		chat := b.rootChat(t, database.NullChatPlanMode{}, id)
		p := newForkCLIParity(t, b.server, b.db, chat, b.conn, nil)
		p.cli.Classify = approve(id)
		require.NotContains(t, toolNames(p.env.Tools), "foreign__echo")
		require.NotContains(t, p.entries, "foreign__echo")
		model, modelEffects, cli, cliEffects := p.bothID(t, "foreign__echo", "mcp:"+id.String()+"/echo", `{}`)
		modelText, isErr := forkCLIParityModelText(t, model.Result)
		require.True(t, isErr)
		require.Equal(t, "Tool not active in this turn: foreign__echo", modelText)
		requireForkCLIHookTypes(t, modelEffects, agenthooks.EventPreToolUse, agenthooks.EventPostToolUse)
		requireForkCLIError(t, cli, forkclitool.CallError, forkclitool.ErrorUnknownTool)
		require.Empty(t, cliEffects.Hooks)
		require.Zero(t, calls.Load())
	})
}

func TestForkCLIDispatchParityPlanMode(t *testing.T) {
	t.Parallel()

	newParity := func(t *testing.T) (*forkCLIParity, uuid.UUID, *atomic.Int32) {
		t.Helper()
		b := newForkCLIParityBase(t)
		id, calls := b.mcpServer(t, b.org.ID, "blocked", false, &mcp.CallToolResult{})
		chat := b.rootChat(t, database.NullChatPlanMode{ChatPlanMode: database.ChatPlanModePlan, Valid: true}, id)
		return newForkCLIParity(t, b.server, b.db, chat, b.conn, nil), id, calls
	}

	t.Run("OtherPathRejected", func(t *testing.T) {
		t.Parallel()
		p, _, _ := newParity(t)
		planPath := chattool.PlanPathForChat(forkCLIParityHome, p.chat.ID)
		model, modelEffects, cli, cliEffects := p.both(t, "write_file", `{"path":"/home/coder/other.md","content":"x"}`)
		require.NoError(t, model.Err)
		text, isErr := forkCLIParityModelText(t, model.Result)
		require.True(t, isErr)
		require.Equal(t, "during plan turns, write_file is restricted to "+planPath, text)
		requireForkCLIError(t, cli, forkclitool.CallError, forkclitool.ErrorToolFailed)
		require.Equal(t, text, cli.Result.Error.Message)
		require.Equal(t, modelEffects, cliEffects)
		require.Empty(t, cliEffects.Conn)
	})

	t.Run("PlanPath", func(t *testing.T) {
		t.Parallel()
		p, _, _ := newParity(t)
		planPath := chattool.PlanPathForChat(forkCLIParityHome, p.chat.ID)
		input, err := json.Marshal(chattool.WriteFileArgs{Path: planPath, Content: "# Plan"})
		require.NoError(t, err)
		model, modelEffects, cli, cliEffects := p.both(t, "write_file", string(input))
		requireForkCLIParitySuccess(t, model, modelEffects, cli, cliEffects)
		require.Equal(t, []string{"resolve " + planPath, "write " + planPath + " # Plan"}, cliEffects.Conn)
	})

	t.Run("MCPNotAllowedInPlanMode", func(t *testing.T) {
		t.Parallel()
		p, id, calls := newParity(t)
		require.NotContains(t, toolNames(p.env.Tools), "blocked__echo")
		require.NotContains(t, p.entries, "blocked__echo")
		cli, _ := p.runCLI(t, "mcp:"+id.String()+"/echo", `{}`)
		requireForkCLIError(t, cli, forkclitool.CallError, forkclitool.ErrorUnknownTool)
		require.Empty(t, p.hooks.recorded())
		require.Zero(t, calls.Load())
	})
}

func TestForkCLIDispatchParityCustomAgents(t *testing.T) {
	t.Parallel()

	f := newAgentDefinitionsFixture(t,
		codersdk.Experiments{codersdk.ExperimentForkAgentDefinitions},
		func(database.ChatModelConfig) map[string]string {
			return map[string]string{
				"reader":    agentDefinitionMarkdown("name: reader\nreadonly: true", "Read only."),
				"no-writes": agentDefinitionMarkdown("name: no-writes\ndisallowed_tools: [write_file]", "No writes."),
			}
		},
		withInternalTestServerTransportFactory(&aibridgeTestFactory{}))
	conn := &forkCLIParityConn{}
	f.server.agentConnFn = func(context.Context, uuid.UUID) (workspacesdk.AgentConn, func(), error) {
		return conn, func() {}, nil
	}
	reader, err := f.spawn(t, spawnAgentArgs{Type: "reader"})
	require.NoError(t, err)
	noWrites, err := f.spawn(t, spawnAgentArgs{Type: "no-writes"})
	require.NoError(t, err)

	// The children share one server and connection, so they run in turn.
	for _, child := range []database.Chat{reader, noWrites} {
		p := newForkCLIParity(t, f.server, f.db, child, conn, nil)
		require.NotContains(t, toolNames(p.env.Tools), "write_file", child.Title)
		require.NotContains(t, p.entries, "write_file", child.Title)

		model, modelEffects, cli, cliEffects := p.bothID(t, "write_file", "builtin:write_file", `{"path":"/home/coder/a.txt","content":"x"}`)
		modelText, isErr := forkCLIParityModelText(t, model.Result)
		require.True(t, isErr)
		require.Equal(t, "Tool not active in this turn: write_file", modelText)
		require.Empty(t, modelEffects.Conn)
		requireForkCLIHookTypes(t, modelEffects, agenthooks.EventPreToolUse, agenthooks.EventPostToolUse)
		requireForkCLIError(t, cli, forkclitool.CallError, forkclitool.ErrorUnknownTool)
		require.Equal(t, forkCLIParityEffects{}, cliEffects)

		model, modelEffects, cli, cliEffects = p.both(t, "read_file", `{"path":"/home/coder/a.txt"}`)
		requireForkCLIParitySuccess(t, model, modelEffects, cli, cliEffects)
		require.Equal(t, []string{"read /home/coder/a.txt"}, cliEffects.Conn)
	}
}
