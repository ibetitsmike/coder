package chatd

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3/sloggers/slogtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/dbfake"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/dbtime"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/rbac"
	"github.com/coder/coder/v2/coderd/webpush"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/x/agenthooks"
	"github.com/coder/coder/v2/testutil"
)

// forkCLIParkOptions configure one chat of newForkCLIParkFixture.
type forkCLIParkOptions struct {
	// steps are the streaming replies of the model in order. Once they run
	// out, the model answers "done".
	steps [][]chattest.AnthropicChunk
	// respond is the pre_tool_use hook response, nil for "{}".
	respond func(forkCLIHookEvent) (int, string)
	// authz runs the server on a dbauthz store, as production does.
	authz bool
	// noSource leaves the turn without the CLI runtime.
	noSource bool
	// other adds the tool "other" to the turn.
	other bool
	// wrap wraps the store of the server.
	wrap func(database.Store) database.Store
	// ready makes the workspace that conn binds ready: its latest start
	// build succeeded, so the server's shell state of the turn is ready.
	// Without it a bound chat's build is pending and its shell is
	// building.
	ready bool
	// stopped makes the workspace that conn binds stopped: a succeeded
	// stop build follows its start build.
	stopped bool
	// dialErr fails every dial of the bound agent with it, so conn is never
	// used.
	dialErr error
	// agent is the connection state of the bound agent's row. The shell
	// state ignores it, and conn decides the connection.
	agent forkCLIAgentStatus
	// agentOS is the operating_system of the bound agent's row, the seeded
	// value when empty.
	agentOS string
	// control runs the turn's server control actions with this journal
	// scope, and the turn's tools bind under forkCLIBuiltinOnly.
	control *forkCLIJournalScope
	// respondAll answers every hook event. It replaces respond.
	respondAll func(forkCLIHookEvent) (int, string)
	// admit is the turn's shell policy, nil for one that admits every call.
	admit func(forkCLIShellInput) error
	// wrapControl wraps the tools that the control dispatcher binds.
	wrapControl func(fantasy.AgentTool) fantasy.AgentTool
	// planMode creates the chat in plan mode.
	planMode bool
	// script gives the turn the script runtime, so a bash call that is no
	// literal call runs as a script through conn.
	script bool
	// mcp adds these MCP tools to the turn, and the turn classifies its
	// tools as production does.
	mcp []fantasy.AgentTool
	// deferMCP keeps the mcp tools inactive but callable, as
	// configureDeferredMCPToolSearch defers them before find_tools.
	deferMCP bool
	// workspaceMCP seeds a workspace MCP server of this name with one echo
	// tool on the bound agent, so the chat pins it, and the turn classifies
	// its tools as production does. The server's tools stay deferred, as in
	// production when find_tools never activated them.
	workspaceMCP string
	// projectID is the project of the chat, which setup seeds.
	projectID uuid.NullUUID
	// clientType is the chat's client type, the default when empty.
	clientType database.ChatClientType
	// webpush receives the server's web pushes.
	webpush webpush.Dispatcher
	// conn binds the chat to a workspace whose agent connection is conn.
	conn workspacesdk.AgentConn
	// experiments are the server's experiments.
	experiments codersdk.Experiments
	// seed runs on the store before the chat is created.
	seed func(store database.Store, org database.Organization, model database.ChatModelConfig)
	// onStream runs before the model answers streaming request i.
	onStream func(i int)
	// setup configures the server before it starts.
	setup func(server *Server, db database.Store, user database.User, org database.Organization)
	// harness is the ACP harness that the bound agent reports, none when
	// empty.
	harness string
	// create changes the options that create the chat.
	create func(*CreateOptions)
}

// forkCLIParkFixture is a running server with a mock model, a hook
// consumer and a chat that declares the SDK tool.
type forkCLIParkFixture struct {
	store    forkCLICleanupDB
	server   *Server
	sdk      *forkCLISDKTool
	recorder *promptLoadRequestRecorder
	consumer *forkCLIHookConsumer
	other    forkCLIFakeTool
	chat     database.Chat
	ctx      context.Context
	// serve starts another server on the same database.
	serve func() *Server
}

func newForkCLIParkFixture(t *testing.T, opts forkCLIParkOptions) *forkCLIParkFixture {
	t.Helper()
	db, ps, sqlDB := dbtestutil.NewDBWithSQLDB(t)
	recorder := newPromptLoadRequestRecorder()
	var streams atomic.Int32
	anthropicURL := chattest.NewAnthropic(t, func(req *chattest.AnthropicRequest) chattest.AnthropicResponse {
		recorder.record(req)
		if !req.Stream {
			return chattest.AnthropicNonStreamingResponse("title")
		}
		if i := int(streams.Add(1)) - 1; i < len(opts.steps) {
			if opts.onStream != nil {
				opts.onStream(i)
			}
			return chattest.AnthropicStreamingResponse(opts.steps[i]...)
		}
		return chattest.AnthropicStreamingResponse(chattest.AnthropicTextChunks("done")...)
	})
	user, org, model := promptLoadSeedDeps(t, db, anthropicURL)
	fdb, err := forkdb.From(db)
	require.NoError(t, err)
	store := forkCLICleanupDB{
		forkCLIPendingDB: &forkCLIPendingDB{db: db, ps: ps, fdb: fdb, user: user, org: org, model: model},
		sqlDB:            sqlDB,
	}

	serverDB := db
	if opts.wrap != nil {
		serverDB = opts.wrap(db)
	}
	if opts.authz {
		serverDB = dbauthz.New(serverDB, rbac.NewStrictCachingAuthorizer(prometheus.NewRegistry()), slogtest.Make(t, nil), nil)
	}
	newServer := func() *Server {
		return newInternalTestServer(t, serverDB, ps,
			withInternalTestServerTransportFactory(chattest.NewMockAIBridgeTransport(t, anthropicURL, chattest.WithPreservePath())),
			withInternalTestServerExperiments(opts.experiments),
		)
	}
	server := newServer()
	if opts.seed != nil {
		opts.seed(db, org, model)
	}
	if opts.setup != nil {
		opts.setup(server, db, user, org)
	}
	var workspaceID, buildID, agentID uuid.NullUUID
	if opts.conn != nil {
		workspace, build, agent := seedWorkspaceBinding(t, db, user.ID)
		if opts.workspaceMCP != "" {
			seedWorkspaceMCP(t, db, agent, opts.workspaceMCP, "")
		}
		if opts.harness != "" {
			seedACPHarness(t, db, agent, opts.harness)
		}
		workspaceID = uuid.NullUUID{UUID: workspace.ID, Valid: true}
		buildID = uuid.NullUUID{UUID: build.ID, Valid: true}
		agentID = uuid.NullUUID{UUID: agent.ID, Valid: true}
		if opts.stopped {
			forkCLIMakeReady(t, db, build, agent, opts.agent)
			dbfake.WorkspaceBuild(t, db, workspace).
				Seed(database.WorkspaceBuild{BuildNumber: build.BuildNumber + 1, Transition: database.WorkspaceTransitionStop}).
				Do()
		}
		if opts.ready {
			forkCLIMakeReady(t, db, build, agent, opts.agent)
		}
		if opts.agentOS != "" {
			_, err := sqlDB.ExecContext(chatdTestContext(t), "UPDATE workspace_agents SET operating_system = $1 WHERE id = $2", opts.agentOS, agent.ID)
			require.NoError(t, err)
		}
	}
	trigger, consumer := newForkCLIHookTrigger(t, opts.respond)
	if opts.respondAll != nil {
		trigger, consumer = newForkCLIEventHookTrigger(t, opts.respondAll)
	}
	other := newForkCLITestTool("other")
	// configure sets up a server of the fixture before it starts, the first
	// and each one that restart starts.
	configure := func(server *Server) {
		if opts.conn != nil {
			server.agentConnFn = func(context.Context, uuid.UUID) (workspacesdk.AgentConn, func(), error) {
				if opts.dialErr != nil {
					return nil, nil, opts.dialErr
				}
				return opts.conn, func() {}, nil
			}
			if opts.ready {
				server.agentInactiveDisconnectTimeout = time.Hour
			}
		}
		server.hooks = trigger
		if opts.webpush != nil {
			server.webpushDispatcher = opts.webpush
		}
		if !opts.noSource {
			server.forkCLITurnSource = func(_ context.Context, env *turnEnvironment) (*forkCLITurn, error) {
				var classify func(forkCLIToolIdentity) forkCLIAuthority
				if opts.control != nil {
					classify = forkCLIBuiltinOnly
				}
				if opts.mcp != nil || opts.workspaceMCP != "" {
					classify = forkCLIClassifyTool
					if opts.deferMCP && len(env.ActiveTools) == 0 {
						for _, tool := range env.Tools {
							env.ActiveTools = append(env.ActiveTools, tool.Info().Name)
						}
					}
					env.Tools = append(env.Tools, opts.mcp...)
					switch {
					case opts.deferMCP:
						allow := maps.Clone(env.AllowInactiveTools)
						if allow == nil {
							allow = make(map[string]bool)
						}
						for _, tool := range opts.mcp {
							allow[tool.Info().Name] = true
						}
						env.AllowInactiveTools = allow
					case env.ActiveTools != nil:
						for _, tool := range opts.mcp {
							env.ActiveTools = append(env.ActiveTools, tool.Info().Name)
						}
					}
				}
				unprojected := *env
				snap, err := (&forkCLIDispatcher{Env: *env, Classify: classify}).snapshot()
				if err != nil {
					return nil, err
				}
				proj := buildForkCLICatalog(*env, nil).project()
				env.Tools, env.ActiveTools, env.ProviderTools = proj.Tools, proj.ActiveTools, proj.ProviderTools
				if opts.other {
					env.Tools = append(env.Tools, other)
					env.ActiveTools = append(env.ActiveTools, other.name)
				}
				admit := opts.admit
				if admit == nil {
					admit = func(forkCLIShellInput) error { return nil }
				}
				turn := &forkCLITurn{snap: snap, admit: admit}
				if opts.control != nil {
					if opts.wrapControl != nil {
						tools := make([]fantasy.AgentTool, len(unprojected.Tools))
						for i, tool := range unprojected.Tools {
							tools[i] = opts.wrapControl(tool)
						}
						unprojected.Tools = tools
					}
					turn.control = &forkCLIControlRuntime{
						Dispatcher: forkCLIDispatcher{Env: unprojected, Classify: classify},
						Journal:    *opts.control,
					}
				}
				if opts.script {
					turn.script = &forkCLIScriptRuntime{Dispatcher: forkCLIDispatcher{Env: unprojected, Classify: classify}}
				}
				return turn, nil
			}
		}
	}
	configure(server)
	server.Start()

	sdk := newForkCLISDKTool()
	tools, err := json.Marshal([]codersdk.DynamicTool{sdk.tool})
	require.NoError(t, err)
	ctx := chatdTestContext(t)
	var planMode database.NullChatPlanMode
	if opts.planMode {
		planMode = database.NullChatPlanMode{ChatPlanMode: database.ChatPlanModePlan, Valid: true}
	}
	create := CreateOptions{
		PlanMode:           planMode,
		ClientType:         opts.clientType,
		ProjectID:          opts.projectID,
		WorkspaceID:        workspaceID,
		BuildID:            buildID,
		AgentID:            agentID,
		OrganizationID:     org.ID,
		OwnerID:            user.ID,
		Title:              "park",
		ModelConfigID:      model.ID,
		InitialUserContent: []codersdk.ChatMessagePart{codersdk.ChatMessageText("hi")},
		DynamicTools:       tools,
	}
	if opts.create != nil {
		opts.create(&create)
	}
	chat, err := server.CreateChat(ctx, create)
	require.NoError(t, err)
	return &forkCLIParkFixture{
		store: store, server: server, sdk: sdk, recorder: recorder,
		consumer: consumer, other: other, chat: chat, ctx: ctx,
		serve: func() *Server {
			require.Nil(t, opts.setup, "serve does not run setup again")
			server := newServer()
			configure(server)
			server.Start()
			return server
		},
	}
}

// stop stops the server, as a graceful shutdown does. The chat stays
// running, and serve starts the next server, as after a deploy.
func (f *forkCLIParkFixture) stop(t *testing.T) {
	t.Helper()
	require.NoError(t, f.server.Close())
	chat, err := f.store.db.GetChatByID(f.ctx, f.chat.ID)
	require.NoError(t, err)
	require.Equal(t, database.ChatStatusRunning, chat.Status)
}

// wait waits until the chat has status. The server must also go idle,
// except in requires_action, where the runner waits for the client.
func (f *forkCLIParkFixture) wait(t *testing.T, status database.ChatStatus) database.Chat {
	t.Helper()
	var chat database.Chat
	testutil.Eventually(f.ctx, t, func(ctx context.Context) bool {
		got, err := f.store.db.GetChatByID(ctx, f.chat.ID)
		if err != nil {
			return false
		}
		chat = got
		return got.Status == status || got.Status == database.ChatStatusError
	}, testutil.IntervalFast)
	require.Equal(t, status, chat.Status, string(chat.LastError.RawMessage))
	if status != database.ChatStatusRequiresAction {
		require.NoError(t, WaitUntilIdleForTest(f.ctx, f.server))
	}
	return chat
}

// streams is every streaming model request.
func (f *forkCLIParkFixture) streams() []chattest.AnthropicRequest {
	return promptLoadStreamingRequests(f.recorder.all())
}

// pre is every pre_tool_use event of the consumer.
func (f *forkCLIParkFixture) pre() []forkCLIHookEvent {
	var out []forkCLIHookEvent
	for _, event := range f.consumer.recorded() {
		if event.Type == agenthooks.EventPreToolUse {
			out = append(out, event)
		}
	}
	return out
}

// preNames is the tool name of every pre_tool_use event, in order.
func (f *forkCLIParkFixture) preNames() []string {
	var out []string
	for _, event := range f.pre() {
		out = append(out, event.ToolName)
	}
	return out
}

// forkCLIClientPreNames are the pre hooks of one client control action:
// the bash call's, then the client tool's.
var forkCLIClientPreNames = []string{"execute", "sdk_tool"}

func forkCLIBashStep(t *testing.T, command string) []chattest.AnthropicChunk {
	t.Helper()
	return chattest.AnthropicToolCallChunks(forkCLIBashToolName, forkCLIShellJSON(t, command))
}

// forkCLITwoCallStep is one model step with two tool calls.
func forkCLITwoCallStep(first, second []chattest.AnthropicChunk) []chattest.AnthropicChunk {
	out := append([]chattest.AnthropicChunk(nil), first[:len(first)-2]...)
	for _, chunk := range second[1:] {
		if strings.HasPrefix(chunk.Type, "content_block") {
			chunk.Index = 1
		}
		out = append(out, chunk)
	}
	return out
}

// TestForkCLIClientPendingPark parks a client control action that the
// model sent through bash, on a dbauthz store as the worker runs: the step
// asks the model once, runs the pre hook of the bash call and then the
// pre hook of the client tool, and leaves one row and one marker, and the
// owner's stream lists the dynamic tool. The client tool's hook sees the
// tool under its own name, with the bash call's ID and the input the
// command parsed to.
func TestForkCLIClientPendingPark(t *testing.T) {
	t.Parallel()
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		authz: true,
		steps: [][]chattest.AnthropicChunk{forkCLIBashStep(t, forkCLIEnterCommand)},
	})
	f.wait(t, database.ChatStatusRequiresAction)
	require.Len(t, f.streams(), 1)
	pre := f.pre()
	require.Equal(t, forkCLIClientPreNames, f.preNames())
	require.NotEmpty(t, pre[0].ToolUseID)
	require.Equal(t, pre[0].ToolUseID, pre[1].ToolUseID)
	require.Contains(t, pre[0].Input, "coder tool")
	require.JSONEq(t, `{"name":"`+forkCLIPrivateArg+`","count":2}`, pre[1].Input)
	require.Equal(t, 1, f.store.rows(t, f.chat.ID))
	require.Equal(t, 1, f.store.markers(t, f.chat.ID))

	owner := f.store.forkCLIViewer(t, f.store.user.ID, rbac.ScopeAll)
	event := f.store.forkCLIStreamActionRequired(t, f.chat.ID, testutil.NewFakeSink(t), owner)
	require.Len(t, event.ToolCalls, 1)
	require.Equal(t, "sdk_tool", event.ToolCalls[0].ToolName)
	require.Equal(t, pre[0].ToolUseID, event.ToolCalls[0].ToolCallID)
	require.JSONEq(t, `{"name":"`+forkCLIPrivateArg+`","count":2}`, event.ToolCalls[0].Args)
	require.NotZero(t, event.AssistantMessageID)
}

// TestForkCLIClientPendingParkRewriteArgs parks a call whose pre hook
// rewrites its args, through the bash call's hook or the client tool's:
// the owner's stream event carries the rewritten args, the assistant
// message keeps the model's call, and no stored message holds the
// rewrite.
func TestForkCLIClientPendingParkRewriteArgs(t *testing.T) {
	t.Parallel()
	const rewritten = "hook-rewritten"
	changed := strings.Replace(forkCLIEnterCommand, forkCLIPrivateArg, rewritten, 1)
	require.NotEqual(t, forkCLIEnterCommand, changed)
	for _, tc := range []struct {
		name string
		// tool is the hook that rewrites.
		tool     string
		override string
		args     string
	}{{
		name:     "Bash",
		tool:     "execute",
		override: forkCLIAllowOverride(forkCLIOverrideCommand(t, changed)),
		args:     `{"name":"` + rewritten + `","count":2}`,
	}, {
		name:     "Client",
		tool:     "sdk_tool",
		override: forkCLIAllowOverride(`{"name":"` + rewritten + `","count":3}`),
		args:     `{"name":"` + rewritten + `","count":3}`,
	}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newForkCLIParkFixture(t, forkCLIParkOptions{
				authz: true,
				steps: [][]chattest.AnthropicChunk{forkCLIBashStep(t, forkCLIEnterCommand)},
				respond: func(event forkCLIHookEvent) (int, string) {
					if event.ToolName == tc.tool {
						return 200, tc.override
					}
					return 200, "{}"
				},
			})
			f.wait(t, database.ChatStatusRequiresAction)
			require.Equal(t, forkCLIClientPreNames, f.preNames())
			require.Equal(t, 1, f.store.rows(t, f.chat.ID))

			owner := f.store.forkCLIViewer(t, f.store.user.ID, rbac.ScopeAll)
			event := f.store.forkCLIStreamActionRequired(t, f.chat.ID, testutil.NewFakeSink(t), owner)
			require.Len(t, event.ToolCalls, 1)
			require.JSONEq(t, tc.args, event.ToolCalls[0].Args)

			msgs, err := f.store.db.GetChatMessagesForPromptByChatID(f.ctx, f.chat.ID)
			require.NoError(t, err)
			kept := false
			marked := false
			for _, msg := range msgs {
				require.NotContains(t, string(msg.Content.RawMessage), rewritten)
				if msg.ID == event.AssistantMessageID {
					kept = strings.Contains(string(msg.Content.RawMessage), forkCLIPrivateArg)
					var parts []codersdk.ChatMessagePart
					require.NoError(t, json.Unmarshal(msg.Content.RawMessage, &parts))
					for _, part := range parts {
						if part.Type == codersdk.ChatMessagePartTypeToolCall && part.ToolName == forkCLIBashToolName {
							marked = part.HookRewritten
						}
					}
				}
			}
			require.True(t, kept, "the assistant message keeps the model's args")
			require.True(t, marked, "the bash call is marked hook rewritten")
		})
	}
}

// TestForkCLIClientPendingParkClientHook answers a bash call whose client
// tool hook does not admit it, after the bash call's hook admitted it:
// nothing parks.
func TestForkCLIClientPendingParkClientHook(t *testing.T) {
	t.Parallel()
	sdkOnly := func(status int, body string) func(forkCLIHookEvent) (int, string) {
		return func(event forkCLIHookEvent) (int, string) {
			if event.ToolName == "sdk_tool" {
				return status, body
			}
			return 200, "{}"
		}
	}

	t.Run("Deny", func(t *testing.T) {
		t.Parallel()
		f := newForkCLIParkFixture(t, forkCLIParkOptions{
			steps:   [][]chattest.AnthropicChunk{forkCLIBashStep(t, forkCLIEnterCommand)},
			respond: sdkOnly(200, `{"permission":{"decision":"deny","reason":"client tool denied"}}`),
		})
		f.wait(t, database.ChatStatusWaiting)
		streams := f.streams()
		require.Len(t, streams, 2)
		require.Contains(t, promptLoadRequestText(t, streams[1]), "client tool denied")
		require.Equal(t, forkCLIClientPreNames, f.preNames())
		require.Zero(t, f.store.rows(t, f.chat.ID))
		require.Zero(t, f.store.markers(t, f.chat.ID))
	})

	t.Run("NotObject", func(t *testing.T) {
		t.Parallel()
		f := newForkCLIParkFixture(t, forkCLIParkOptions{
			steps:   [][]chattest.AnthropicChunk{forkCLIBashStep(t, forkCLIEnterCommand)},
			respond: sdkOnly(200, forkCLIAllowOverride(`[1]`)),
		})
		f.wait(t, database.ChatStatusWaiting)
		streams := f.streams()
		require.Len(t, streams, 2)
		require.Contains(t, promptLoadRequestText(t, streams[1]), "the plan's input is not a JSON object")
		require.Equal(t, forkCLIClientPreNames, f.preNames())
		require.Zero(t, f.store.rows(t, f.chat.ID))
		require.Zero(t, f.store.markers(t, f.chat.ID))
	})

	t.Run("DispatchError", func(t *testing.T) {
		t.Parallel()
		f := newForkCLIParkFixture(t, forkCLIParkOptions{
			steps:   [][]chattest.AnthropicChunk{forkCLIBashStep(t, forkCLIEnterCommand)},
			respond: sdkOnly(500, "down"),
		})
		chat := f.wait(t, database.ChatStatusError)
		require.Contains(t, string(chat.LastError.RawMessage), string(codersdk.ChatErrorKindHookDispatchFailed))
		require.Len(t, f.streams(), 1)
		require.Equal(t, forkCLIClientPreNames, f.preNames())
		require.Zero(t, f.store.rows(t, f.chat.ID))
		require.Zero(t, f.store.markers(t, f.chat.ID))
	})
}

// TestForkCLIClientPendingParkSubmit runs a parked call to its end on a
// dbauthz store: the client runs the call from the owner's stream event,
// SubmitToolResults records the result, and the next generation sees it
// and finishes. Each hook runs once, the bash call's and the client
// tool's. Hook rows that the pre hooks add after the assistant message
// break neither the park, the event nor the submission.
func TestForkCLIClientPendingParkSubmit(t *testing.T) {
	t.Parallel()
	same := forkCLIOverrideCommand(t, forkCLIEnterCommand)
	for name, response := range map[string]string{
		"NoHookRows":  "{}",
		"Notice":      `{"user_message":"pre notice"}`,
		"NoticeAllow": `{"user_message":"pre notice","permission":{"decision":"allow","input_override":` + same + `}}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newForkCLIParkFixture(t, forkCLIParkOptions{
				authz: true,
				steps: [][]chattest.AnthropicChunk{forkCLIBashStep(t, forkCLIEnterCommand)},
				respond: func(event forkCLIHookEvent) (int, string) {
					if event.ToolName == "execute" || response == "{}" {
						return 200, response
					}
					return 200, `{"user_message":"client notice"}`
				},
			})
			f.wait(t, database.ChatStatusRequiresAction)
			if response != "{}" {
				require.Equal(t, []string{"pre notice", "client notice"}, forkCLIHookNotices(t, f.store, f.chat.ID))
			}
			owner := f.store.forkCLIViewer(t, f.store.user.ID, rbac.ScopeAll)
			event := f.store.forkCLIStreamActionRequired(t, f.chat.ID, testutil.NewFakeSink(t), owner)
			require.Len(t, event.ToolCalls, 1)
			args := f.sdk.run(t, event.ToolCalls)
			require.Len(t, args, 1)
			require.Equal(t, forkCLIPrivateArg, args[0].Name)

			err := f.server.SubmitToolResults(dbauthz.As(f.ctx, owner.actor), SubmitToolResultsOptions{
				ChatID:             f.chat.ID,
				UserID:             f.store.user.ID,
				ModelConfigID:      f.store.model.ID,
				Results:            []codersdk.ToolResult{{ToolCallID: event.ToolCalls[0].ToolCallID, Output: json.RawMessage(`"client ran it"`)}},
				AssistantMessageID: &event.AssistantMessageID,
			})
			require.NoError(t, err)
			f.wait(t, database.ChatStatusWaiting)

			streams := f.streams()
			require.Len(t, streams, 2)
			require.Contains(t, promptLoadRequestText(t, streams[1]), "client ran it")
			require.Equal(t, forkCLIClientPreNames, f.preNames())
			requireForkCLIClientPostToolUse(t, f.consumer, event.ToolCalls[0].ToolCallID)
			require.Zero(t, f.store.rows(t, f.chat.ID))
			require.Zero(t, f.store.markers(t, f.chat.ID))
		})
	}
}

// TestForkCLIClientPendingParkRefusals answers a bash call that cannot
// park with a refusal in the same commit: the model sees the refusal in
// its next request, the first step is asked once, and nothing parks.
func TestForkCLIClientPendingParkRefusals(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		steps func(t *testing.T) []chattest.AnthropicChunk
		other bool
		// shell is the shell of the turn, detached when empty.
		ready bool
		// respond is the pre hook, nil for "{}".
		respond func(t *testing.T) func(forkCLIHookEvent) (int, string)
		text    string
		// pre is the number of pre hooks, bash and the rest.
		pre int
	}{{
		// A ready shell without a script runtime cannot run a script.
		name:  "NotAvailable",
		steps: func(t *testing.T) []chattest.AnthropicChunk { return forkCLIBashStep(t, "ls -la") },
		ready: true,
		text:  "bash is not available in this chat yet",
	}, {
		name:  "NoWorkspace",
		steps: func(t *testing.T) []chattest.AnthropicChunk { return forkCLIBashStep(t, "ls -la") },
		text:  "this chat has no workspace attached",
	}, {
		name: "InvalidInput",
		steps: func(*testing.T) []chattest.AnthropicChunk {
			return chattest.AnthropicToolCallChunks(forkCLIBashToolName, `{"command":1}`)
		},
		text: "invalid input: ",
	}, {
		name: "NotAlone",
		steps: func(t *testing.T) []chattest.AnthropicChunk {
			return forkCLITwoCallStep(forkCLIBashStep(t, forkCLIEnterCommand), chattest.AnthropicToolCallChunks("other", `{}`))
		},
		other: true,
		text:  "sdk_tool runs on the client, so it must be the only tool call of its step. Call it again alone.",
		pre:   1,
	}, {
		name: "TwoClientCalls",
		steps: func(t *testing.T) []chattest.AnthropicChunk {
			return forkCLITwoCallStep(forkCLIBashStep(t, forkCLIEnterCommand), forkCLIBashStep(t, forkCLIEnterCommand))
		},
		text: "sdk_tool runs on the client, so it must be the only tool call of its step. Call it again alone.",
	}, {
		name:  "Rewrite",
		steps: func(t *testing.T) []chattest.AnthropicChunk { return forkCLIBashStep(t, forkCLIEnterCommand) },
		ready: true,
		respond: func(t *testing.T) func(forkCLIHookEvent) (int, string) {
			override := forkCLIAllowOverride(forkCLIOverrideCommand(t, "ls"))
			return func(forkCLIHookEvent) (int, string) { return 200, override }
		},
		text: "the hook's rewrite is not allowed: denied: the rewrite changes how the call runs",
		pre:  1,
	}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			opts := forkCLIParkOptions{
				steps: [][]chattest.AnthropicChunk{tc.steps(t)},
				other: tc.other,
				ready: tc.ready,
			}
			if tc.ready {
				opts.conn = &forkCLIParityConn{}
			}
			if tc.respond != nil {
				opts.respond = tc.respond(t)
			}
			f := newForkCLIParkFixture(t, opts)
			f.wait(t, database.ChatStatusWaiting)
			streams := f.streams()
			require.Len(t, streams, 2)
			text := promptLoadRequestText(t, streams[1])
			require.Contains(t, text, tc.text)
			if tc.name == "TwoClientCalls" {
				require.Equal(t, 2, strings.Count(text, tc.text), "both calls must be refused")
			}
			if tc.other {
				require.Len(t, f.other.calls(), 1, "the other call still runs")
			}
			require.Len(t, f.pre(), tc.pre)
			require.Zero(t, f.store.rows(t, f.chat.ID))
			require.Zero(t, f.store.markers(t, f.chat.ID))
		})
	}
}

// forkCLIMarkerFailStore fails the pending marker inserts of the park as
// insert decides, in its transactions too.
type forkCLIMarkerFailStore struct {
	database.Store
	insert func(forkdb.InsertChatClientPendingMarkerParams) error
	// conflict is the assistant message ID whose marker reads back as the
	// marker of another call.
	conflict *atomic.Int64
}

func (s forkCLIMarkerFailStore) InTx(fn func(database.Store) error, opts *database.TxOptions) error {
	return s.Store.InTx(func(tx database.Store) error {
		return fn(forkCLIMarkerFailStore{Store: tx, insert: s.insert, conflict: s.conflict})
	}, opts)
}

func (s forkCLIMarkerFailStore) ForkUnwrap() database.Store { return s.Store }

func (s forkCLIMarkerFailStore) ForkWrap(inner forkdb.Store) forkdb.Store {
	return forkCLIMarkerFailForkStore{Store: inner, insert: s.insert, conflict: s.conflict}
}

type forkCLIMarkerFailForkStore struct {
	forkdb.Store
	insert   func(forkdb.InsertChatClientPendingMarkerParams) error
	conflict *atomic.Int64
}

func (s forkCLIMarkerFailForkStore) InsertChatClientPendingMarker(ctx context.Context, arg forkdb.InsertChatClientPendingMarkerParams) (forkdb.ChatClientPendingMarker, error) {
	if err := s.insert(arg); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			s.conflict.Store(arg.AssistantMessageID)
		}
		return forkdb.ChatClientPendingMarker{}, err
	}
	return s.Store.InsertChatClientPendingMarker(ctx, arg)
}

func (s forkCLIMarkerFailForkStore) GetChatClientPendingMarker(ctx context.Context, arg forkdb.GetChatClientPendingMarkerParams) (forkdb.ChatClientPendingMarker, error) {
	if arg.AssistantMessageID == s.conflict.Load() {
		return forkdb.ChatClientPendingMarker{
			ChatID: arg.ChatID, AssistantMessageID: arg.AssistantMessageID, ProviderCallID: "other",
		}, nil
	}
	return s.Store.GetChatClientPendingMarker(ctx, arg)
}

func forkCLIMarkerFail(insert func(forkdb.InsertChatClientPendingMarkerParams) error) func(database.Store) database.Store {
	return func(db database.Store) database.Store {
		return forkCLIMarkerFailStore{Store: db, insert: insert, conflict: &atomic.Int64{}}
	}
}

// TestForkCLIClientPendingParkMarkerConflict refuses a park whose marker
// names another call: the Update rolls back, the step commits once with
// the refusal, and neither the model nor the hook runs again.
func TestForkCLIClientPendingParkMarkerConflict(t *testing.T) {
	t.Parallel()
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		steps: [][]chattest.AnthropicChunk{forkCLIBashStep(t, forkCLIEnterCommand)},
		wrap:  forkCLIMarkerFail(func(forkdb.InsertChatClientPendingMarkerParams) error { return sql.ErrNoRows }),
	})
	f.wait(t, database.ChatStatusWaiting)
	streams := f.streams()
	require.Len(t, streams, 2)
	require.Contains(t, promptLoadRequestText(t, streams[1]),
		"bash could not hand the call to the client: the call has a conflicting pending marker")
	require.Equal(t, forkCLIClientPreNames, f.preNames())
	require.Zero(t, f.store.rows(t, f.chat.ID))
	require.Zero(t, f.store.markers(t, f.chat.ID))
}

// TestForkCLIClientPendingParkStoreError leaves a store error of the park
// to the generation as the upstream commit does: the Update rolls back. A
// retryable error generates the step again, which runs its pre hooks
// again, and the second attempt parks. Any other error fails the chat.
func TestForkCLIClientPendingParkStoreError(t *testing.T) {
	t.Parallel()
	failOnce := func(cause error) func(database.Store) database.Store {
		var failed atomic.Bool
		return forkCLIMarkerFail(func(forkdb.InsertChatClientPendingMarkerParams) error {
			if failed.CompareAndSwap(false, true) {
				return cause
			}
			return nil
		})
	}

	t.Run("Retryable", func(t *testing.T) {
		t.Parallel()
		f := newForkCLIParkFixture(t, forkCLIParkOptions{
			steps: [][]chattest.AnthropicChunk{
				forkCLIBashStep(t, forkCLIEnterCommand),
				forkCLIBashStep(t, forkCLIEnterCommand),
			},
			wrap: failOnce(xerrors.New("connection reset by peer")),
		})
		f.wait(t, database.ChatStatusRequiresAction)
		require.Len(t, f.streams(), 2)
		require.Equal(t, append(slices.Clone(forkCLIClientPreNames), forkCLIClientPreNames...), f.preNames())
		require.Equal(t, 1, f.store.rows(t, f.chat.ID))
		require.Equal(t, 1, f.store.markers(t, f.chat.ID))
	})

	t.Run("Permanent", func(t *testing.T) {
		t.Parallel()
		f := newForkCLIParkFixture(t, forkCLIParkOptions{
			steps: [][]chattest.AnthropicChunk{forkCLIBashStep(t, forkCLIEnterCommand)},
			wrap:  failOnce(xerrors.New("store down")),
		})
		chat := f.wait(t, database.ChatStatusError)
		require.Contains(t, string(chat.LastError.RawMessage), "insert the pending marker: store down")
		require.Len(t, f.streams(), 1)
		require.Equal(t, forkCLIClientPreNames, f.preNames())
		require.Zero(t, f.store.rows(t, f.chat.ID))
		require.Zero(t, f.store.markers(t, f.chat.ID))
	})
}

// TestForkCLIClientPendingParkNilGate runs a turn without the CLI runtime:
// the model's direct call of the dynamic tool parks as upstream does, with
// no pending row and no marker.
func TestForkCLIClientPendingParkNilGate(t *testing.T) {
	t.Parallel()
	f := newForkCLIParkFixture(t, forkCLIParkOptions{
		noSource: true,
		steps: [][]chattest.AnthropicChunk{
			chattest.AnthropicToolCallChunks("sdk_tool", `{"name":"x","count":1}`),
		},
	})
	f.wait(t, database.ChatStatusRequiresAction)
	require.Len(t, f.streams(), 1)
	require.Zero(t, f.store.rows(t, f.chat.ID))
	require.Zero(t, f.store.markers(t, f.chat.ID))
}

// TestForkCLITurnGate checks that a server without a turn source leaves
// the environment and the step to the upstream path, and that a source
// error releases the environment.
func TestForkCLITurnGate(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitShort)
	tools := []fantasy.AgentTool{newForkCLITestTool("other")}

	env, err := (&Server{}).forkWithCLITurn(ctx, nil, turnEnvironment{Tools: tools})
	require.NoError(t, err)
	require.Nil(t, env.forkCLI)
	require.Equal(t, tools, env.Tools)

	s := &taskStarter{server: &Server{}}
	content := []fantasy.Content{fantasy.ToolCallContent{ToolCallID: "c", ToolName: forkCLIBashToolName, Input: `{}`}}
	_, park, handled, err := s.forkAdmitCLIStep(ctx, chatWorkerTaskStartInput{}, env, content)
	require.NoError(t, err)
	require.False(t, handled)
	require.Nil(t, park)

	cleaned := false
	failing := &Server{forkCLITurnSource: func(context.Context, *turnEnvironment) (*forkCLITurn, error) {
		return nil, xerrors.New("no turn")
	}}
	_, err = failing.forkWithCLITurn(ctx, nil, turnEnvironment{cleanup: func() { cleaned = true }})
	require.Error(t, err)
	require.True(t, cleaned)

	// A failed read of the shell state fails the turn and releases the
	// environment too.
	cleaned = false
	readErr := xerrors.New("boom")
	var builds atomic.Int32
	unread := &Server{
		db: forkCLIShellStore{builds: &builds, err: readErr},
		forkCLITurnSource: func(context.Context, *turnEnvironment) (*forkCLITurn, error) {
			return &forkCLITurn{}, nil
		},
	}
	chat := database.Chat{ID: uuid.New(), WorkspaceID: uuid.NullUUID{UUID: uuid.New(), Valid: true}}
	workspace := &turnWorkspaceContext{server: unread, chatStateMu: &sync.Mutex{}, currentChat: &chat}
	_, err = unread.forkWithCLITurn(ctx, workspace, turnEnvironment{cleanup: func() { cleaned = true }})
	require.ErrorIs(t, err, readErr)
	require.True(t, cleaned)
	require.Equal(t, int32(1), builds.Load())
}

// forkCLIAgentStatus is the connection state of an agent row.
type forkCLIAgentStatus int

const (
	forkCLIAgentConnected forkCLIAgentStatus = iota
	forkCLIAgentDisconnected
	forkCLIAgentConnecting
)

// forkCLIMakeReady completes the start build's job and sets the agent row
// to status.
func forkCLIMakeReady(t *testing.T, db database.Store, build database.WorkspaceBuild, agent database.WorkspaceAgent, status forkCLIAgentStatus) {
	t.Helper()
	ctx := testutil.Context(t, testutil.WaitShort)
	now := dbtime.Now()
	at := func(at time.Time) sql.NullTime { return sql.NullTime{Time: at, Valid: true} }
	require.NoError(t, db.UpdateProvisionerJobWithCompleteByID(ctx, database.UpdateProvisionerJobWithCompleteByIDParams{
		ID: build.JobID, UpdatedAt: now, CompletedAt: at(now),
	}))
	connection := database.UpdateWorkspaceAgentConnectionByIDParams{ID: agent.ID, UpdatedAt: now}
	switch status {
	case forkCLIAgentConnected:
		connection.FirstConnectedAt, connection.LastConnectedAt = at(now), at(now)
	case forkCLIAgentDisconnected:
		connection.FirstConnectedAt, connection.LastConnectedAt = at(now.Add(-time.Hour)), at(now.Add(-time.Hour))
		connection.DisconnectedAt = at(now)
	case forkCLIAgentConnecting:
	}
	require.NoError(t, db.UpdateWorkspaceAgentConnectionByID(ctx, connection))
}
