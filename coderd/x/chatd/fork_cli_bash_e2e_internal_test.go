//go:build linux

package chatd

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"
	"google.golang.org/protobuf/types/known/timestamppb"

	"cdr.dev/slog/v3"
	"cdr.dev/slog/v3/sloggers/slogtest"
	"github.com/coder/coder/v2/agent"
	"github.com/coder/coder/v2/agent/agenttest"
	"github.com/coder/coder/v2/agent/proto"
	"github.com/coder/coder/v2/agent/usershell"
	"github.com/coder/coder/v2/buildinfo"
	"github.com/coder/coder/v2/coderd/agentapi"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/coderd/x/chatd/chattool"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/agentsdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/x/agenthooks"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/codersdk/x/forktoolcli"
	"github.com/coder/coder/v2/tailnet"
	"github.com/coder/coder/v2/tailnet/tailnettest"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/websocket"
)

// forkCLIE2EClientEnv makes TestForkCLIE2EToolClient the `coder tool`
// client of the e2e tests. It runs the code cli/fork_tool.go runs, with the
// arguments after "--".
const forkCLIE2EClientEnv = "FORK_CLI_TOOL_CLIENT"

// forkCLIE2ETimeout bounds each e2e test. Every turn crosses a real agent
// over tailnet, which is slow under -race.
const forkCLIE2ETimeout = testutil.WaitSuperLong

func TestForkCLIE2EToolClient(t *testing.T) {
	t.Parallel()
	if os.Getenv(forkCLIE2EClientEnv) == "" {
		t.Skip("helper process")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	dial, err := forktoolcli.BridgeDialer(os.Getenv(forktoolcli.EnvBridge))
	if err != nil {
		dial = func(context.Context) (io.ReadWriteCloser, error) { return nil, err }
	}
	code := forktoolcli.Run(ctx, forktoolcli.Env{
		Stdout: os.Stdout,
		Stderr: os.Stderr,
		Dial:   dial,
		Inputs: forktoolcli.Inputs{
			Stdin: os.Stdin,
			Open:  func(name string) (io.ReadCloser, error) { return os.Open(name) },
		},
		Client: forkclitool.ClientInfo{Name: "coder", Version: buildinfo.Version()},
	}, flag.Args())
	stop()
	os.Exit(code) //nolint:revive // The helper process exits with the client's code.
}

// forkCLIE2EClient is a shell command that runs `coder tool` with args.
// Run with exec in a subshell, its process is the subshell's.
func forkCLIE2EClient(t *testing.T, args ...string) string {
	t.Helper()
	exe, err := os.Executable()
	require.NoError(t, err)
	quoted := make([]string, len(args))
	for i, arg := range args {
		quoted[i] = forkCLIE2EQuote(arg)
	}
	return fmt.Sprintf("env %s=1 %s -test.run='^TestForkCLIE2EToolClient$' -- %s",
		forkCLIE2EClientEnv, forkCLIE2EQuote(exe), strings.Join(quoted, " "))
}

func forkCLIE2EQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// forkCLIE2EAgent is a real workspace agent on its own coordinator, and a
// client connection to it as coderd dials one. A restart replaces the agent
// with a new one of the same ID, and the connection reaches the new agent.
type forkCLIE2EAgent struct {
	t           *testing.T
	logger      slog.Logger
	manifest    agentsdk.Manifest
	coordinator tailnet.Coordinator
	conn        workspacesdk.AgentConn
	// home is the home directory of the agent, so its scratch directories
	// and job logs stay out of the real one.
	home string

	mu    sync.Mutex
	agent agent.Agent
	// events answers the process event reports of every agent of a, nil
	// for an ack.
	events func(context.Context, *proto.ReportChatProcessEventsRequest) (*proto.ReportChatProcessEventsResponse, error)
}

func newForkCLIE2EAgent(t *testing.T, agentID uuid.UUID) *forkCLIE2EAgent {
	t.Helper()
	logger := slogtest.Make(t, &slogtest.Options{IgnoreErrors: true}).Leveled(slog.LevelDebug)
	derpMap, _ := tailnettest.RunDERPAndSTUN(t)
	a := &forkCLIE2EAgent{
		t:      t,
		logger: logger,
		manifest: agentsdk.Manifest{
			AgentID:       agentID,
			AgentName:     "main",
			WorkspaceName: "e2e",
			OwnerName:     "e2e",
			WorkspaceID:   uuid.New(),
			DERPMap:       derpMap,
		},
		coordinator: tailnet.NewCoordinator(logger),
		home:        t.TempDir(),
	}
	t.Cleanup(func() { _ = a.coordinator.Close() })
	a.start()

	conn, err := tailnet.NewConn(&tailnet.Options{
		Addresses: []netip.Prefix{netip.PrefixFrom(tailnet.TailscaleServicePrefix.RandomAddr(), 128)},
		DERPMap:   derpMap,
		Logger:    logger.Named("client"),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	ctrl := tailnet.NewTunnelSrcCoordController(logger, conn)
	ctrl.AddDestination(agentID)
	coordination := ctrl.New(tailnet.NewInMemoryCoordinatorClient(
		logger, uuid.New(), tailnet.ClientCoordinateeAuth{AgentID: agentID}, a.coordinator))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), testutil.WaitShort)
		defer cancel()
		_ = coordination.Close(ctx)
	})
	a.conn = workspacesdk.NewAgentConn(conn, workspacesdk.AgentConnOptions{AgentID: agentID})
	t.Cleanup(func() { _ = a.conn.Close() })
	a.awaitReachable()
	return a
}

func (a *forkCLIE2EAgent) start() {
	stats := make(chan *proto.Stats, 50)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-stats:
			case <-done:
				return
			}
		}
	}()
	client := agenttest.NewClient(a.t, a.logger.Named("agenttest"), a.manifest.AgentID, a.manifest, stats, a.coordinator)
	client.SetChatProcessEventsHandler(a.reportEvents)
	agnt := agent.New(agent.Options{
		Client:               client,
		Filesystem:           afero.NewOsFs(),
		Logger:               a.logger.Named("agent"),
		EnvironmentVariables: map[string]string{},
		StatsReportInterval:  agenttest.StatsInterval,
		EnvInfo:              forkCLIE2EEnvInfo{home: a.home},
	})
	a.t.Cleanup(func() {
		_ = agnt.Close()
		client.Close()
		close(done)
	})
	a.mu.Lock()
	a.agent = agnt
	a.mu.Unlock()
}

// reportEvents answers a process event report of the agent.
func (a *forkCLIE2EAgent) reportEvents(ctx context.Context, req *proto.ReportChatProcessEventsRequest) (*proto.ReportChatProcessEventsResponse, error) {
	a.mu.Lock()
	events := a.events
	a.mu.Unlock()
	if events == nil {
		return &proto.ReportChatProcessEventsResponse{AckedAt: timestamppb.Now()}, nil
	}
	return events(ctx, req)
}

// forkCLIE2EEnvInfo is the system environment with the home directory home.
type forkCLIE2EEnvInfo struct {
	usershell.SystemEnvInfo
	home string
}

func (e forkCLIE2EEnvInfo) HomeDir() (string, error) { return e.home, nil }

// restart closes the agent and starts a new one with the same ID.
func (a *forkCLIE2EAgent) restart() {
	a.mu.Lock()
	old := a.agent
	a.mu.Unlock()
	require.NoError(a.t, old.Close())
	a.start()
	a.awaitReachable()
}

func (a *forkCLIE2EAgent) awaitReachable() {
	ctx := testutil.Context(a.t, forkCLIE2ETimeout)
	require.True(a.t, a.conn.AwaitReachable(ctx), "agent not reachable")
}

// forkCLIE2EUnbridgedConn is an agent connection whose agent has no
// bridged route, as an agent of an older build answers.
type forkCLIE2EUnbridgedConn struct {
	workspacesdk.AgentConn
}

func (*forkCLIE2EUnbridgedConn) ForkDialBridgedProcess(context.Context) (*websocket.Conn, error) {
	return nil, forkCLIScriptDialStatus(404)
}

// ForkWatchProcess keeps the process watch API of the agent, which agents
// had before the bridge.
func (c *forkCLIE2EUnbridgedConn) ForkWatchProcess(ctx context.Context, id string, req workspacesdk.ForkWatchProcessRequest) (workspacesdk.ForkWatchProcessResponse, error) {
	events, ok := c.AgentConn.(workspacesdk.ForkProcessEventsConn)
	if !ok {
		return workspacesdk.ForkWatchProcessResponse{}, xerrors.New("the agent connection has no process watch API")
	}
	return events.ForkWatchProcess(ctx, id, req)
}

// forkCLIE2EVersionConn relays the bridged start to the real agent in
// another bridge version, as a server of another build sends it, and
// records the agent's answer.
type forkCLIE2EVersionConn struct {
	workspacesdk.AgentConn
	t       *testing.T
	url     string
	ups     chan *websocket.Conn
	answers chan forkclitool.BridgedStarted
}

func newForkCLIE2EVersionConn(t *testing.T, conn workspacesdk.AgentConn) *forkCLIE2EVersionConn {
	c := &forkCLIE2EVersionConn{
		AgentConn: conn,
		t:         t,
		ups:       make(chan *websocket.Conn, 4),
		answers:   make(chan forkclitool.BridgedStarted, 4),
	}
	server := httptest.NewServer(c)
	t.Cleanup(server.Close)
	c.url = server.URL
	return c
}

func (c *forkCLIE2EVersionConn) ForkDialBridgedProcess(ctx context.Context) (*websocket.Conn, error) {
	bridged, ok := c.AgentConn.(workspacesdk.ForkBridgedConn)
	if !ok {
		return nil, xerrors.New("the agent connection cannot bridge")
	}
	up, err := bridged.ForkDialBridgedProcess(ctx)
	if err != nil {
		return nil, err
	}
	c.ups <- up
	//nolint:bodyclose // The websocket owns the response body.
	down, _, err := websocket.Dial(ctx, c.url, nil)
	return down, err
}

func (c *forkCLIE2EVersionConn) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	up := <-c.ups
	defer up.CloseNow()
	down, err := websocket.Accept(w, r, nil)
	if !assert.NoError(c.t, err) {
		return
	}
	defer down.CloseNow()
	ctx, cancel := context.WithTimeout(r.Context(), testutil.WaitLong)
	defer cancel()
	_, data, err := down.Read(ctx)
	if !assert.NoError(c.t, err) {
		return
	}
	var start map[string]json.RawMessage
	if !assert.NoError(c.t, json.Unmarshal(data, &start)) {
		return
	}
	start["version"] = json.RawMessage(`"coder-tool-bridge/v0"`)
	data, err = json.Marshal(start)
	if !assert.NoError(c.t, err) || !assert.NoError(c.t, up.Write(ctx, websocket.MessageText, data)) {
		return
	}
	typ, answer, err := up.Read(ctx)
	if !assert.NoError(c.t, err) {
		return
	}
	var started forkclitool.BridgedStarted
	if !assert.NoError(c.t, json.Unmarshal(answer, &started)) {
		return
	}
	c.answers <- started
	if !assert.NoError(c.t, down.Write(ctx, typ, answer)) {
		return
	}
	// Wait for the server to close the stream.
	for {
		if _, _, err := down.Read(ctx); err != nil {
			return
		}
	}
}

type forkCLIE2EOptions struct {
	// steps are the streaming replies of the model in order. Once they run
	// out, the model answers "done".
	steps [][]chattest.AnthropicChunk
	// respond is the pre_tool_use hook response, nil for "{}".
	respond func(forkCLIHookEvent) (int, string)
	// unbridged dials the agent as one without the bridged route.
	unbridged bool
	// step, when set, is the reply of the model to its i-th streaming
	// request. A nil reply falls back to steps.
	step func(i int, req *chattest.AnthropicRequest) []chattest.AnthropicChunk
	// wakeups turns on the fork-chat-wakeups experiment and hands the
	// process events of the agent to a real Agent API, which fires the
	// process watches of wait_for_events. It records the reports.
	wakeups *forkCLIE2EReports
	// conn, when set, wraps the connection to the real agent.
	conn func(workspacesdk.AgentConn) workspacesdk.AgentConn
	// chatOrg puts the workspace in the organization of the chat, as the
	// API requires. Otherwise the workspace has an organization of its own.
	chatOrg bool
	// detached creates the chat without the workspace.
	detached bool
	// control runs literal server calls on the server, as the park fixture
	// does. Otherwise such a call is refused.
	control bool
	// experiments are the server's experiments.
	experiments codersdk.Experiments
	// production gives the server the turn source that coderd installs,
	// forkCLIProductionTurn, instead of forkCLIE2ETurnSource.
	production bool
	// flat gives the server no turn source, so the model calls execute, as
	// in a computer-use chat.
	flat bool
	// configure, when set, changes each server before it starts.
	configure func(*Server)
}

// forkCLIE2E is a running server whose chat is bound to a real agent, with
// a mock model and a hook consumer. Bash calls run as scripts.
type forkCLIE2E struct {
	db     database.Store
	server *Server
	// serve starts another server on the same database, as a second
	// worker.
	serve    func() *Server
	recorder *promptLoadRequestRecorder
	consumer *forkCLIHookConsumer
	agent    *forkCLIE2EAgent
	chat     database.Chat
	ctx      context.Context
}

func newForkCLIE2E(t *testing.T, opts forkCLIE2EOptions) *forkCLIE2E {
	t.Helper()
	db, ps, _ := dbtestutil.NewDBWithSQLDB(t)
	recorder := newPromptLoadRequestRecorder()
	var streams atomic.Int32
	anthropicURL := chattest.NewAnthropic(t, func(req *chattest.AnthropicRequest) chattest.AnthropicResponse {
		recorder.record(req)
		if !req.Stream {
			return chattest.AnthropicNonStreamingResponse("title")
		}
		i := int(streams.Add(1)) - 1
		if opts.step != nil {
			if chunks := opts.step(i, req); chunks != nil {
				return chattest.AnthropicStreamingResponse(chunks...)
			}
		}
		if i < len(opts.steps) {
			return chattest.AnthropicStreamingResponse(opts.steps[i]...)
		}
		return chattest.AnthropicStreamingResponse(chattest.AnthropicTextChunks("done")...)
	})
	user, org, model := promptLoadSeedDeps(t, db, anthropicURL)
	var (
		workspace database.WorkspaceTable
		build     database.WorkspaceBuild
		dbAgent   database.WorkspaceAgent
	)
	if opts.chatOrg {
		workspace, build, dbAgent = forkSeedWorkspaceBindingInOrg(t, db, user.ID, org.ID)
	} else {
		workspace, build, dbAgent = seedWorkspaceBinding(t, db, user.ID)
	}
	// The server derives the shell state from the latest build, so the
	// start build must have succeeded for bash to run scripts.
	forkCLIMakeReady(t, db, build, dbAgent, forkCLIAgentConnected)
	realAgent := newForkCLIE2EAgent(t, dbAgent.ID)

	trigger, consumer := newForkCLIHookTrigger(t, opts.respond)
	serverOpts := []internalTestServerOpt{
		withInternalTestServerTransportFactory(chattest.NewMockAIBridgeTransport(t, anthropicURL, chattest.WithPreservePath())),
	}
	// current is the server that the last serve started, which the Agent
	// API pokes when a process watch fires.
	var current atomic.Pointer[Server]
	experiments := opts.experiments
	if opts.wakeups != nil {
		if experiments == nil {
			experiments = upstreamExperimentsKnown()
		}
		experiments = append(slices.Clone(experiments), codersdk.ExperimentForkChatWakeups)
		api := agentapi.New(agentapi.Options{
			AgentID:          dbAgent.ID,
			AuthenticatedCtx: testutil.Context(t, forkCLIE2ETimeout),
			Log:              realAgent.logger.Named("agentapi"),
			Database:         db,
			ForkChatProcessEvents: &agentapi.ForkChatProcessEvents{
				Poke:  func(chatID uuid.UUID) { current.Load().ForkPokeChatWakeups(chatID) },
				Scrub: ForkSecretAnswerScrubber(db),
			},
		}, database.Workspace{}, database.WorkspaceAgent{ID: dbAgent.ID})
		realAgent.mu.Lock()
		realAgent.events = func(ctx context.Context, req *proto.ReportChatProcessEventsRequest) (*proto.ReportChatProcessEventsResponse, error) {
			for _, event := range req.GetEvents() {
				if exit := event.GetExit(); exit != nil && opts.wakeups.oldCoderd {
					exit.DescendantsRunning = false
				}
			}
			resp, err := api.ReportChatProcessEvents(ctx, req)
			if err == nil {
				opts.wakeups.record(req)
			}
			return resp, err
		}
		realAgent.mu.Unlock()
	}
	if experiments != nil {
		serverOpts = append(serverOpts, withInternalTestServerExperiments(experiments))
	}
	conn := realAgent.conn
	if opts.conn != nil {
		conn = opts.conn(conn)
	}
	serve := func() *Server {
		server := newInternalTestServer(t, db, ps, serverOpts...)
		server.hooks = trigger
		server.agentConnFn = func(context.Context, uuid.UUID) (workspacesdk.AgentConn, func(), error) {
			if opts.unbridged {
				return &forkCLIE2EUnbridgedConn{AgentConn: realAgent.conn}, func() {}, nil
			}
			return conn, func() {}, nil
		}
		server.forkCLITurnSource = forkCLIE2ETurnSource
		if opts.control {
			server.forkCLITurnSource = func(ctx context.Context, env *turnEnvironment) (*forkCLITurn, error) {
				turn, err := forkCLIE2ETurnSource(ctx, env)
				if err != nil {
					return nil, err
				}
				turn.control = &forkCLIControlRuntime{Dispatcher: turn.script.Dispatcher, Journal: *forkCLIControlScope()}
				return turn, nil
			}
		}
		if opts.production {
			server.forkCLITurnSource = nil
			server.forkInitCLITools(true)
		}
		if opts.flat {
			server.forkCLITurnSource = nil
		}
		if opts.configure != nil {
			opts.configure(server)
		}
		current.Store(server)
		server.Start()
		return server
	}
	server := serve()

	ctx := dbauthz.AsChatd(testutil.Context(t, forkCLIE2ETimeout))
	chat, err := server.CreateChat(ctx, CreateOptions{
		OrganizationID:     org.ID,
		OwnerID:            user.ID,
		WorkspaceID:        uuid.NullUUID{UUID: workspace.ID, Valid: !opts.detached},
		BuildID:            uuid.NullUUID{UUID: build.ID, Valid: !opts.detached},
		AgentID:            uuid.NullUUID{UUID: dbAgent.ID, Valid: !opts.detached},
		Title:              "e2e",
		ModelConfigID:      model.ID,
		InitialUserContent: []codersdk.ChatMessagePart{codersdk.ChatMessageText("hi")},
	})
	require.NoError(t, err)
	return &forkCLIE2E{
		db: db, server: server, serve: serve, recorder: recorder, consumer: consumer,
		agent: realAgent, chat: chat, ctx: ctx,
	}
}

// forkCLIE2ETurnSource gives each turn the script runtime, whose script
// calls bind under forkCLIBuiltinOnly and claim in the journal, and the
// control runtime, which runs a literal server call such as
// `coder tool wait_for_events`. The server sets the shell state.
func forkCLIE2ETurnSource(_ context.Context, env *turnEnvironment) (*forkCLITurn, error) {
	env.Tools = forkCLINameBashInQuestions(env.Tools)
	unprojected := *env
	snap, err := (&forkCLIDispatcher{Env: *env, Classify: forkCLIBuiltinOnly}).snapshot()
	if err != nil {
		return nil, err
	}
	proj := buildForkCLICatalog(*env, nil).project()
	env.Tools, env.ActiveTools, env.ProviderTools = proj.Tools, proj.ActiveTools, proj.ProviderTools
	return &forkCLITurn{
		snap:  snap,
		admit: forkCLIAllowShell,
		control: &forkCLIControlRuntime{
			Dispatcher: forkCLIDispatcher{Env: unprojected, Classify: forkCLIBuiltinOnly},
		},
		script: &forkCLIScriptRuntime{
			Dispatcher: forkCLIDispatcher{Env: unprojected, Classify: forkCLIBuiltinOnly},
			Journal:    &forkCLIJournalScope{},
		},
	}, nil
}

// wait waits until the chat has status and the server is idle.
func (f *forkCLIE2E) wait(t *testing.T, status database.ChatStatus) database.Chat {
	t.Helper()
	var chat database.Chat
	testutil.Eventually(f.ctx, t, func(ctx context.Context) bool {
		got, err := f.db.GetChatByID(ctx, f.chat.ID)
		if err != nil {
			return false
		}
		chat = got
		return got.Status == status || got.Status == database.ChatStatusError
	}, testutil.IntervalFast)
	require.Equal(t, status, chat.Status, string(chat.LastError.RawMessage))
	require.NoError(t, WaitUntilIdleForTest(f.ctx, f.server))
	return chat
}

// streams is every streaming model request.
func (f *forkCLIE2E) streams() []chattest.AnthropicRequest {
	return promptLoadStreamingRequests(f.recorder.all())
}

// events is every hook event of tool name.
func (f *forkCLIE2E) events(name string) []forkCLIHookEvent {
	var out []forkCLIHookEvent
	for _, event := range f.consumer.recorded() {
		if event.ToolName == name {
			out = append(out, event)
		}
	}
	return out
}

// results is every stored tool result of the chat, in order.
func (f *forkCLIE2E) results(t *testing.T) []codersdk.ChatMessagePart {
	t.Helper()
	messages, err := f.db.GetChatMessagesByChatID(f.ctx, database.GetChatMessagesByChatIDParams{ChatID: f.chat.ID})
	require.NoError(t, err)
	var out []codersdk.ChatMessagePart
	for _, msg := range messages {
		parts, err := chatprompt.ParseContent(msg)
		require.NoError(t, err)
		for _, part := range parts {
			if part.Type == codersdk.ChatMessagePartTypeToolResult {
				out = append(out, part)
			}
		}
	}
	return out
}

// bashResults decodes the stored results of the bash calls of the chat.
func (f *forkCLIE2E) bashResults(t *testing.T) []chattool.ExecuteResult {
	t.Helper()
	var out []chattool.ExecuteResult
	for _, part := range f.results(t) {
		if part.ToolName != forkCLIBashToolName {
			continue
		}
		var result chattool.ExecuteResult
		require.NoError(t, json.Unmarshal(part.Result, &result), string(part.Result))
		out = append(out, result)
	}
	return out
}

// bashResult decodes the stored result of the only bash call of the chat.
func (f *forkCLIE2E) bashResult(t *testing.T) chattool.ExecuteResult {
	t.Helper()
	results := f.bashResults(t)
	require.Len(t, results, 1)
	return results[0]
}

// nestedCalls is every journal row of the chat's script calls.
func (f *forkCLIE2E) nestedCalls(t *testing.T) []forkdb.ChatNestedCall {
	t.Helper()
	store, err := forkdb.From(f.db)
	require.NoError(t, err)
	rows, err := store.ListChatNestedCalls(f.ctx, forkdb.ListChatNestedCallsParams{ChatID: f.chat.ID, LimitCount: 100})
	require.NoError(t, err)
	return rows
}

// forkCLIE2ENote writes a file with unique content.
func forkCLIE2ENote(t *testing.T) (path, content string) {
	t.Helper()
	content = "e2e-" + uuid.NewString()
	path = filepath.Join(t.TempDir(), "note.txt")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path, content
}

// forkCLIE2EFIFO makes a named pipe, which a script and the test use to
// wait for each other.
func forkCLIE2EFIFO(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	require.NoError(t, syscall.Mkfifo(path, 0o600))
	return path
}

// forkCLIE2ERead reads what a script writes to fifo.
func forkCLIE2ERead(ctx context.Context, t *testing.T, fifo string) string {
	t.Helper()
	type read struct {
		data []byte
		err  error
	}
	done := make(chan read, 1)
	go func() {
		data, err := os.ReadFile(fifo)
		done <- read{data, err}
	}()
	select {
	case got := <-done:
		require.NoError(t, got.err)
		return string(got.data)
	case <-ctx.Done():
		// A writer that opens and closes unblocks the reader.
		if w, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			_ = w.Close()
		}
		<-done
		t.Fatalf("the script did not write %s", fifo)
		return ""
	}
}

// forkCLIE2EWrite releases a script that reads fifo.
func forkCLIE2EWrite(ctx context.Context, t *testing.T, fifo string) {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		w, err := os.OpenFile(fifo, os.O_WRONLY, 0)
		if err != nil {
			done <- err
			return
		}
		_, err = w.WriteString("go\n")
		done <- errors.Join(err, w.Close())
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-ctx.Done():
		// A reader that opens and closes unblocks the writer.
		if r, err := os.OpenFile(fifo, os.O_RDONLY|syscall.O_NONBLOCK, 0); err == nil {
			_ = r.Close()
		}
		<-done
		t.Fatalf("the script did not read %s", fifo)
	}
}

// forkCLIE2EAlive tells whether process pid runs and is not a zombie.
func forkCLIE2EAlive(t *testing.T, pid string) bool {
	t.Helper()
	stat, err := os.ReadFile(filepath.Join("/proc", strings.TrimSpace(pid), "stat"))
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
		return false
	}
	require.NoError(t, err)
	fields := strings.Fields(string(stat[strings.LastIndexByte(string(stat), ')')+1:]))
	return len(fields) > 0 && fields[0] != "Z"
}

// forkCLIE2EGone waits until process pid is gone.
func forkCLIE2EGone(ctx context.Context, t *testing.T, pid string) {
	t.Helper()
	testutil.Eventually(ctx, t, func(context.Context) bool {
		return !forkCLIE2EAlive(t, pid)
	}, testutil.IntervalFast, "process %s still runs", pid)
}

// forkCLIE2EGated holds the pre_tool_use hook of read_file until the test
// opens gate, then answers status.
func forkCLIE2EGated(ctx context.Context, gate *forkCLIGate, status int) func(forkCLIHookEvent) (int, string) {
	return func(event forkCLIHookEvent) (int, string) {
		if event.ToolName != "read_file" {
			return http.StatusOK, "{}"
		}
		_ = gate.wait(ctx)
		if status != http.StatusOK {
			return status, ""
		}
		return status, "{}"
	}
}

// TestForkCLIE2EForeground runs the full generation path: the model's bash
// call runs a script on a real agent, the script calls read_file through
// `coder tool`, and the next model step sees the tool's output and the
// script's exit code. The script's call runs the pre and post hooks.
func TestForkCLIE2EForeground(t *testing.T) {
	t.Parallel()
	path, content := forkCLIE2ENote(t)

	command := forkCLIE2EClient(t, "read_file", "--path", path) + "; echo rc=$?"
	f := newForkCLIE2E(t, forkCLIE2EOptions{steps: [][]chattest.AnthropicChunk{forkCLIBashStep(t, command)}})
	f.wait(t, database.ChatStatusWaiting)

	streams := f.streams()
	require.Len(t, streams, 2)
	text := promptLoadRequestText(t, streams[1])
	require.Contains(t, text, content)
	require.Contains(t, text, "rc=0")
	events := f.events("read_file")
	require.Len(t, events, 2, "%+v", events)
	require.Equal(t, agenthooks.EventPreToolUse, events[0].Type)
	require.Equal(t, agenthooks.EventPostToolUse, events[1].Type)
	require.Contains(t, events[1].Response, content)

	var callID string
	for _, part := range f.results(t) {
		if part.ToolName == forkCLIBashToolName {
			callID = part.ToolCallID
		}
	}
	rows := f.nestedCalls(t)
	require.Len(t, rows, 1)
	require.Equal(t, "builtin:read_file", rows[0].ToolID)
	require.Equal(t, string(forkclitool.EventCompleted), rows[0].State)
	require.NotEmpty(t, callID)
	require.Equal(t, callID, rows[0].ProviderCallID)
	require.Equal(t, f.chat.AgentID, rows[0].AgentID)
	require.NotEmpty(t, rows[0].ProcessID)
}

// TestForkCLIE2EForegroundProduction runs the foreground script with the
// turn source that coderd installs, so the production projection, grant and
// bridge serve the script's call.
func TestForkCLIE2EForegroundProduction(t *testing.T) {
	t.Parallel()
	path, content := forkCLIE2ENote(t)

	command := forkCLIE2EClient(t, "read_file", "--path", path) + "; echo rc=$?"
	f := newForkCLIE2E(t, forkCLIE2EOptions{
		steps:      [][]chattest.AnthropicChunk{forkCLIBashStep(t, command)},
		production: true,
	})
	f.wait(t, database.ChatStatusWaiting)

	streams := f.streams()
	require.Len(t, streams, 2)
	text := promptLoadRequestText(t, streams[1])
	require.Contains(t, text, content)
	require.Contains(t, text, "rc=0")
	rows := f.nestedCalls(t)
	require.Len(t, rows, 1)
	require.Equal(t, "builtin:read_file", rows[0].ToolID)
	require.Equal(t, string(forkclitool.EventCompleted), rows[0].State)
}

// TestForkCLIE2EStdin runs a script that pipes the input of a tool to
// `coder tool` with --json -, with the turn source that coderd installs.
func TestForkCLIE2EStdin(t *testing.T) {
	t.Parallel()
	path, content := forkCLIE2ENote(t)
	input, err := json.Marshal(map[string]string{"path": path})
	require.NoError(t, err)

	command := "echo " + forkCLIE2EQuote(string(input)) + " | " + forkCLIE2EClient(t, "read_file", "--json", "-") + "; echo rc=$?"
	f := newForkCLIE2E(t, forkCLIE2EOptions{
		steps:      [][]chattest.AnthropicChunk{forkCLIBashStep(t, command)},
		production: true,
	})
	f.wait(t, database.ChatStatusWaiting)

	streams := f.streams()
	require.Len(t, streams, 2)
	text := promptLoadRequestText(t, streams[1])
	require.Contains(t, text, content)
	require.Contains(t, text, "rc=0")
}

// TestForkCLIE2EDenied runs a script whose call the pre hook denies: the
// tool does not run, and `coder tool` fails with the reason.
func TestForkCLIE2EDenied(t *testing.T) {
	t.Parallel()
	path, content := forkCLIE2ENote(t)

	command := forkCLIE2EClient(t, "read_file", "--path", path) + "; echo rc=$?"
	f := newForkCLIE2E(t, forkCLIE2EOptions{
		steps: [][]chattest.AnthropicChunk{forkCLIBashStep(t, command)},
		respond: func(event forkCLIHookEvent) (int, string) {
			if event.ToolName == "read_file" {
				return 200, `{"permission":{"decision":"deny","reason":"no e2e reads"}}`
			}
			return 200, "{}"
		},
	})
	f.wait(t, database.ChatStatusWaiting)

	result := f.bashResult(t)
	require.NotContains(t, result.Output, content)
	require.Contains(t, result.Output, "the call was denied")
	require.Contains(t, result.Output, "no e2e reads")
	require.Contains(t, result.Output, "rc=1")
	require.Len(t, f.events("read_file"), 1)
}

// TestForkCLIE2EScriptCancel interrupts `coder tool` while its call waits
// on the pre hook: the client cancels the call, the tool does not run, and
// the script sees the call fail.
func TestForkCLIE2EScriptCancel(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, forkCLIE2ETimeout)
	gate := newForkCLIGate(t)
	defer gate.open()
	path, _ := forkCLIE2ENote(t)
	release := forkCLIE2EFIFO(t, "release")

	command := fmt.Sprintf("(exec %s 2>&1) & p=$!; read x < %s; kill -TERM $p; wait $p; echo rc=$?",
		forkCLIE2EClient(t, "read_file", "--path", path), forkCLIE2EQuote(release))
	f := newForkCLIE2E(t, forkCLIE2EOptions{
		steps:   [][]chattest.AnthropicChunk{forkCLIBashStep(t, command)},
		respond: forkCLIE2EGated(ctx, gate, http.StatusOK),
	})
	gate.requireStarted(ctx, t)
	forkCLIE2EWrite(ctx, t, release)
	f.wait(t, database.ChatStatusWaiting)

	result := f.bashResult(t)
	require.Contains(t, result.Output, "the call was canceled")
	require.Contains(t, result.Output, "rc=1")
	events := f.events("read_file")
	require.Len(t, events, 1, "%+v", events)
	require.Equal(t, agenthooks.EventPreToolUse, events[0].Type)
}

// TestForkCLIE2EBackground calls `coder tool` from a command that runs in
// the background after its bash call returned: the call fails with a clear
// error, and the tool does not run.
func TestForkCLIE2EBackground(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, forkCLIE2ETimeout)
	path, content := forkCLIE2ENote(t)
	release, done := forkCLIE2EFIFO(t, "release"), forkCLIE2EFIFO(t, "done")
	out := filepath.Join(t.TempDir(), "out")

	command := fmt.Sprintf("read x < %s; %s > %s 2>&1; echo rc=$? > %s", forkCLIE2EQuote(release),
		forkCLIE2EClient(t, "read_file", "--path", path), forkCLIE2EQuote(out), forkCLIE2EQuote(done))
	f := newForkCLIE2E(t, forkCLIE2EOptions{steps: [][]chattest.AnthropicChunk{
		chattest.AnthropicToolCallChunks(forkCLIBashToolName, forkCLIScriptAsyncJSON(t, command, 0)),
	}})
	f.wait(t, database.ChatStatusWaiting)

	result := f.bashResult(t)
	require.True(t, result.Backgrounded, "%+v", result)
	require.Equal(t, forkCLIScriptHandoffNote, result.Note)
	forkCLIE2EWrite(ctx, t, release)
	rc := forkCLIE2ERead(ctx, t, done)
	output, err := os.ReadFile(out)
	require.NoError(t, err)
	require.Equal(t, "rc=1\n", rc)
	require.Contains(t, string(output), "the bash call that started this command may have ended")
	require.NotContains(t, string(output), content)
	require.Empty(t, f.events("read_file"))
}

// TestForkCLIE2ETurnFailure fails the turn from a script call whose pre
// hook fails, while the script still runs: the bash call kills the
// process group of the script, so the script's child is gone.
func TestForkCLIE2ETurnFailure(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, forkCLIE2ETimeout)
	path, _ := forkCLIE2ENote(t)
	pidFile := filepath.Join(t.TempDir(), "pid")

	command := fmt.Sprintf("sleep 1000 & echo $! > %s; %s; wait", forkCLIE2EQuote(pidFile),
		forkCLIE2EClient(t, "read_file", "--path", path))
	f := newForkCLIE2E(t, forkCLIE2EOptions{
		steps: [][]chattest.AnthropicChunk{
			chattest.AnthropicToolCallChunks(forkCLIBashToolName, forkCLIScriptAsyncJSON(t, command, 8000)),
		},
		respond: func(event forkCLIHookEvent) (int, string) {
			if event.ToolName == "read_file" {
				return http.StatusInternalServerError, ""
			}
			return http.StatusOK, "{}"
		},
	})
	chat := f.wait(t, database.ChatStatusError)
	require.Contains(t, string(chat.LastError.RawMessage), "hook_dispatch_failed")

	pid, err := os.ReadFile(pidFile)
	require.NoError(t, err)
	forkCLIE2EGone(ctx, t, string(pid))
	require.Len(t, f.events("read_file"), 1)
}

// TestForkCLIE2ETurnFailureShellExited fails the turn from a script call
// whose pre hook fails, and the shell exits after the call while a process
// it started still runs: the bash call returns at once and still kills the
// process group, so the child is gone.
func TestForkCLIE2ETurnFailureShellExited(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, forkCLIE2ETimeout)
	path, _ := forkCLIE2ENote(t)
	pidFile := filepath.Join(t.TempDir(), "pid")

	command := fmt.Sprintf("sleep 1000 & echo $! > %s; %s", forkCLIE2EQuote(pidFile),
		forkCLIE2EClient(t, "read_file", "--path", path))
	f := newForkCLIE2E(t, forkCLIE2EOptions{
		steps: [][]chattest.AnthropicChunk{
			chattest.AnthropicToolCallChunks(forkCLIBashToolName, forkCLIScriptAsyncJSON(t, command, 60_000)),
		},
		respond: func(event forkCLIHookEvent) (int, string) {
			if event.ToolName == "read_file" {
				return http.StatusInternalServerError, ""
			}
			return http.StatusOK, "{}"
		},
	})
	chat := f.wait(t, database.ChatStatusError)
	require.Contains(t, string(chat.LastError.RawMessage), "hook_dispatch_failed")

	pid, err := os.ReadFile(pidFile)
	require.NoError(t, err)
	forkCLIE2EGone(ctx, t, string(pid))
	require.Len(t, f.events("read_file"), 1)
}

// TestForkCLIE2EInterrupt interrupts the chat while its bash call runs: the
// process of the call and its child are gone.
func TestForkCLIE2EInterrupt(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, forkCLIE2ETimeout)
	started := forkCLIE2EFIFO(t, "started")

	command := fmt.Sprintf(`sleep 1000 & echo "$$ $!" > %s; wait`, forkCLIE2EQuote(started))
	f := newForkCLIE2E(t, forkCLIE2EOptions{steps: [][]chattest.AnthropicChunk{
		chattest.AnthropicToolCallChunks(forkCLIBashToolName, forkCLIScriptAsyncJSON(t, command, 60_000)),
	}})
	pids := strings.Fields(forkCLIE2ERead(ctx, t, started))
	require.Len(t, pids, 2)
	for _, pid := range pids {
		require.True(t, forkCLIE2EAlive(t, pid), pid)
	}
	chat, err := f.db.GetChatByID(f.ctx, f.chat.ID)
	require.NoError(t, err)
	_, _, err = f.server.InterruptChat(f.ctx, chat)
	require.NoError(t, err)
	f.wait(t, database.ChatStatusWaiting)

	for _, pid := range pids {
		forkCLIE2EGone(ctx, t, pid)
	}
	result := f.bashResult(t)
	require.True(t, result.Canceled, "%+v", result)
	require.False(t, result.Success)
}

// TestForkCLIE2EReplay runs the same bash call twice on a real agent, as a
// second worker does after it lost the first. The agent runs the script
// once, and the repeat runs no hooks.
func TestForkCLIE2EReplay(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, forkCLIE2ETimeout)
	h := newForkCLIScriptHarness(t, nil, nil)
	a := newForkCLIE2EAgent(t, uuid.New())
	a.conn.SetExtraHeaders(http.Header{workspacesdk.CoderChatIDHeader: {h.chat.ID.String()}})
	h.conn = a.conn
	count := filepath.Join(t.TempDir(), "count")

	command := fmt.Sprintf("echo run >> %s; %s; echo rc=$?", forkCLIE2EQuote(count),
		forkCLIE2EClient(t, "read_file"))
	call := forkCLIBashCall(forkCLIShellJSON(t, command))
	id := uuid.New()
	first := forkCLIScriptExecuteResult(t, h.run(h.step(ctx, call), id, call))
	stepCtx := h.attempt(ctx, chatWorkerTaskStartInput{GenerationAttempt: 2}, call)
	second := forkCLIScriptExecuteResult(t, h.run(stepCtx, id, call))

	require.True(t, first.Success)
	require.Contains(t, first.Output, "ran read_file")
	require.Contains(t, first.Output, "rc=0")
	require.True(t, second.Success)
	require.Empty(t, forkCLIScriptReportOf(stepCtx, t, call.ToolCallID).hookResults)
	runs, err := os.ReadFile(count)
	require.NoError(t, err)
	require.Equal(t, "run\n", string(runs))
	require.Len(t, h.read.calls(), 1)
}

// TestForkCLIE2EWorkerLoss closes the worker while its bash call runs, and
// a second worker takes the chat over. It runs the call again with the
// same tool call ID, so the agent replays the script's process instead of
// starting the script again, and the chat gets one result.
func TestForkCLIE2EWorkerLoss(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, forkCLIE2ETimeout)
	started, release := forkCLIE2EFIFO(t, "started"), forkCLIE2EFIFO(t, "release")
	count := filepath.Join(t.TempDir(), "count")

	command := fmt.Sprintf("echo run >> %s; echo started > %s; read x < %s; echo finished",
		forkCLIE2EQuote(count), forkCLIE2EQuote(started), forkCLIE2EQuote(release))
	f := newForkCLIE2E(t, forkCLIE2EOptions{steps: [][]chattest.AnthropicChunk{forkCLIBashStep(t, command)}})
	require.Equal(t, "started\n", forkCLIE2ERead(ctx, t, started))
	require.NoError(t, f.server.Close())
	chat, err := f.db.GetChatByID(ctx, f.chat.ID)
	require.NoError(t, err)
	require.Equal(t, database.ChatStatusRunning, chat.Status)
	require.Empty(t, f.bashResults(t))

	f.server = f.serve()
	forkCLIE2EWrite(ctx, t, release)
	f.wait(t, database.ChatStatusWaiting)

	result := f.bashResult(t)
	require.True(t, result.Success, "%+v", result)
	require.Equal(t, "finished\n", result.Output)
	runs, err := os.ReadFile(count)
	require.NoError(t, err)
	require.Equal(t, "run\n", string(runs))
	require.Len(t, f.streams(), 2)
}

// TestForkCLIE2ELostFence moves the chat's generation on while a script
// runs, as a new attempt does. The worker that ran the bash call refuses
// the script's next call without running it, leaves the process alone and
// commits nothing. A second worker takes the chat over and gets the full
// output of the process.
func TestForkCLIE2ELostFence(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, forkCLIE2ETimeout)
	path, content := forkCLIE2ENote(t)
	started, refused := forkCLIE2EFIFO(t, "started"), forkCLIE2EFIFO(t, "refused")
	first, second := forkCLIE2EFIFO(t, "first"), forkCLIE2EFIFO(t, "second")
	count := filepath.Join(t.TempDir(), "count")

	command := fmt.Sprintf("echo run >> %s; echo $$ > %s; read x < %s; %s; echo rc=$? > %s; read x < %s; echo finished",
		forkCLIE2EQuote(count), forkCLIE2EQuote(started), forkCLIE2EQuote(first),
		forkCLIE2EClient(t, "read_file", "--path", path), forkCLIE2EQuote(refused), forkCLIE2EQuote(second))
	f := newForkCLIE2E(t, forkCLIE2EOptions{steps: [][]chattest.AnthropicChunk{forkCLIBashStep(t, command)}})
	pid := strings.TrimSpace(forkCLIE2ERead(ctx, t, started))
	_, err := f.db.IncrementChatGenerationAttempt(ctx, f.chat.ID)
	require.NoError(t, err)
	forkCLIE2EWrite(ctx, t, first)
	rc := forkCLIE2ERead(ctx, t, refused)
	require.Contains(t, rc, "rc=")
	require.NotEqual(t, "rc=0\n", rc, "the call was refused")

	require.Empty(t, f.events("read_file"))
	require.Empty(t, f.nestedCalls(t))
	require.Empty(t, f.bashResults(t))
	require.True(t, forkCLIE2EAlive(t, pid), pid)
	require.NoError(t, f.server.Close())
	chat, err := f.db.GetChatByID(ctx, f.chat.ID)
	require.NoError(t, err)
	require.Equal(t, database.ChatStatusRunning, chat.Status)
	require.Empty(t, f.bashResults(t))

	f.server = f.serve()
	forkCLIE2EWrite(ctx, t, second)
	f.wait(t, database.ChatStatusWaiting)

	result := f.bashResult(t)
	// The lost fence ends the bridge while the refusal is on its way, so the
	// script reads the refusal or a call whose outcome is unknown.
	require.Regexp(t, "before it started|outcome is unknown", result.Output)
	require.Contains(t, result.Output, "finished")
	require.NotContains(t, result.Output, content)
	runs, err := os.ReadFile(count)
	require.NoError(t, err)
	require.Equal(t, "run\n", string(runs))
	require.Empty(t, f.events("read_file"))
	require.Empty(t, f.nestedCalls(t))
}

// forkCLIE2EAgentRestartAsyncAfter bounds the output wait of the bash call
// in TestForkCLIE2EAgentRestart. The old agent can die before the bytes of
// its last response leave, and chatd then waits on a connection that no
// packet will ever end.
const forkCLIE2EAgentRestartAsyncAfter = 15 * time.Second

// TestForkCLIE2EAgentRestart restarts the agent while a script call waits
// on the pre hook. The bash call ends, and the turn goes on to the next
// step on the new agent.
func TestForkCLIE2EAgentRestart(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, forkCLIE2ETimeout)
	gate := newForkCLIGate(t)
	defer gate.open()
	path, _ := forkCLIE2ENote(t)

	after := forkCLIE2EAgentRestartAsyncAfter.Milliseconds()
	input, err := json.Marshal(forkCLIShellInput{
		Command:      forkCLIE2EClient(t, "read_file", "--path", path) + "; echo rc=$?",
		Description:  "d",
		AsyncAfterMS: &after,
	})
	require.NoError(t, err)
	f := newForkCLIE2E(t, forkCLIE2EOptions{
		steps: [][]chattest.AnthropicChunk{
			chattest.AnthropicToolCallChunks(forkCLIBashToolName, string(input)),
			forkCLIBashStep(t, "echo after"),
		},
		respond: forkCLIE2EGated(ctx, gate, http.StatusOK),
	})
	gate.requireStarted(ctx, t)
	f.agent.restart()
	gate.open()
	f.wait(t, database.ChatStatusWaiting)

	results := f.bashResults(t)
	require.Len(t, results, 2)
	require.False(t, results[0].Success, "%+v", results[0])
	require.Equal(t, -1, results[0].ExitCode)
	require.NotContains(t, results[0].Output, "rc=0")
	require.Equal(t, "after\n", results[1].Output)
}

// TestForkCLIE2ENoBridge runs `coder tool` on an agent without the bridge:
// it fails at once with a clear error, does not use the Coder login of the
// environment, and the result tells the model why.
func TestForkCLIE2ENoBridge(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	login := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(login.Close)
	path, content := forkCLIE2ENote(t)

	// The shell that runs the tests can have a bridge of its own.
	command := fmt.Sprintf("unset %s; CODER_URL=%s CODER_SESSION_TOKEN=x %s; echo rc=$? # coder tool",
		forktoolcli.EnvBridge, forkCLIE2EQuote(login.URL), forkCLIE2EClient(t, "read_file", "--path", path))
	f := newForkCLIE2E(t, forkCLIE2EOptions{
		steps:     [][]chattest.AnthropicChunk{forkCLIBashStep(t, command)},
		unbridged: true,
	})
	f.wait(t, database.ChatStatusWaiting)

	result := f.bashResult(t)
	require.Contains(t, result.Output, forktoolcli.EnvBridge+" is not set")
	require.Contains(t, result.Output, "it never uses a Coder login")
	require.Contains(t, result.Output, "rc=1")
	require.NotContains(t, result.Output, content)
	require.Equal(t, forkCLIUnbridgedOutdated.note(), result.Note)
	require.Zero(t, hits.Load())
	require.Empty(t, f.events("read_file"))
}

// forkCLIE2EReports records the process event reports of the agent that
// the Agent API accepted.
type forkCLIE2EReports struct {
	mu     sync.Mutex
	events []*proto.ReportChatProcessEventsRequest_Event
	// changed closes on the next report.
	changed chan struct{}
	// oldCoderd drops the fields that a coderd from before #861 ignores.
	oldCoderd bool
}

func newForkCLIE2EReports() *forkCLIE2EReports {
	return &forkCLIE2EReports{changed: make(chan struct{})}
}

func (r *forkCLIE2EReports) record(req *proto.ReportChatProcessEventsRequest) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, req.GetEvents()...)
	close(r.changed)
	r.changed = make(chan struct{})
}

// exit returns the reported exit of process id, nil while there is none,
// and a channel that closes on the next report.
func (r *forkCLIE2EReports) exit(id string) (*proto.ReportChatProcessEventsRequest_Event_Exit, <-chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, event := range r.events {
		if event.GetProcessId() == id && event.GetExit() != nil {
			return event.GetExit(), r.changed
		}
	}
	return nil, r.changed
}

// awaitExit waits until the Agent API accepted the exit of process id.
func (r *forkCLIE2EReports) awaitExit(ctx context.Context, id string) (*proto.ReportChatProcessEventsRequest_Event_Exit, error) {
	for {
		exit, changed := r.exit(id)
		if exit != nil {
			return exit, nil
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return nil, xerrors.Errorf("no exit of process %s: %w", id, ctx.Err())
		}
	}
}

// exits counts the reported exits of process id.
func (r *forkCLIE2EReports) exits(id string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	var n int
	for _, event := range r.events {
		if event.GetProcessId() == id && event.GetExit() != nil {
			n++
		}
	}
	return n
}

// forkCLIE2EProcessIDPattern finds the background process ID in the
// tool results of a model request.
var forkCLIE2EProcessIDPattern = regexp.MustCompile(`background_process_id\\*"\s*:\s*\\*"([^"\\]+)`)

// forkCLIE2EProcessID is the first background process ID in the tool
// results of req, empty when there is none.
func forkCLIE2EProcessID(req *chattest.AnthropicRequest) string {
	raw, err := json.Marshal(req.Messages)
	if err != nil {
		return ""
	}
	match := forkCLIE2EProcessIDPattern.FindSubmatch(raw)
	if match == nil {
		return ""
	}
	return string(match[1])
}

// forkCLIE2EWatch is the second model step of a test whose first bash call
// started a background process: a literal wait_for_events call for the
// process with prompt and flags. before, when set, runs with the process
// ID ahead of the call.
func forkCLIE2EWatch(prompt string, flags []string, before func(id string)) func(int, *chattest.AnthropicRequest) []chattest.AnthropicChunk {
	return func(i int, req *chattest.AnthropicRequest) []chattest.AnthropicChunk {
		if i != 1 {
			return nil
		}
		id := forkCLIE2EProcessID(req)
		if id == "" {
			return chattest.AnthropicTextChunks("no background process")
		}
		if before != nil {
			before(id)
		}
		args := []string{"coder", "tool", "wait_for_events", "--process_ids", forkCLIE2EQuote(id), "--prompt", forkCLIE2EQuote(prompt)}
		for _, flag := range flags {
			args = append(args, forkCLIE2EQuote(flag))
		}
		input, _ := json.Marshal(forkCLIShellInput{Command: strings.Join(args, " "), Description: "d"})
		return chattest.AnthropicToolCallChunks(forkCLIBashToolName, string(input))
	}
}

// wakes returns, in order, the texts of the user messages from the chat
// owner that start with prompt.
func (f *forkCLIE2E) wakes(t *testing.T, prompt string) []string {
	t.Helper()
	messages, err := f.db.GetChatMessagesByChatID(f.ctx, database.GetChatMessagesByChatIDParams{ChatID: f.chat.ID})
	require.NoError(t, err)
	var texts []string
	for _, msg := range messages {
		if msg.Role != database.ChatMessageRoleUser || msg.CreatedBy.UUID != f.chat.OwnerID {
			continue
		}
		parts, err := chatprompt.ParseContent(msg)
		require.NoError(t, err)
		var text strings.Builder
		for _, part := range parts {
			_, _ = text.WriteString(part.Text)
		}
		if strings.HasPrefix(text.String(), prompt) {
			texts = append(texts, text.String())
		}
	}
	return texts
}

// awaitWakes waits until the chat got n wake-up messages that start with
// prompt, and returns them.
func (f *forkCLIE2E) awaitWakes(t *testing.T, prompt string, n int) []string {
	t.Helper()
	var wakes []string
	testutil.Eventually(f.ctx, t, func(context.Context) bool {
		wakes = f.wakes(t, prompt)
		return len(wakes) >= n
	}, testutil.IntervalFast, "the chat got no wake-up")
	require.Len(t, wakes, n, "%q", wakes)
	return wakes
}

// awaitStreams waits until the model got n streaming requests and the chat
// waits again.
func (f *forkCLIE2E) awaitStreams(t *testing.T, n int) {
	t.Helper()
	testutil.Eventually(f.ctx, t, func(context.Context) bool {
		return len(f.streams()) >= n
	}, testutil.IntervalFast, "the wake-up started no turn")
	f.wait(t, database.ChatStatusWaiting)
	require.Len(t, f.streams(), n)
}

// backgrounded checks that the first bash call of the chat went to the
// background and returns its process ID, and that the second one, the
// watch, set up a wake-up for that process with the agent.
func (f *forkCLIE2E) backgrounded(t *testing.T) string {
	t.Helper()
	var parts []codersdk.ChatMessagePart
	for _, part := range f.results(t) {
		if part.ToolName == forkCLIBashToolName {
			parts = append(parts, part)
		}
	}
	require.Len(t, parts, 2)
	var started chattool.ExecuteResult
	require.NoError(t, json.Unmarshal(parts[0].Result, &started), string(parts[0].Result))
	require.True(t, started.Backgrounded, "%+v", started)
	require.NotEmpty(t, started.BackgroundProcessID)

	require.False(t, parts[1].IsError, string(parts[1].Result))
	var watch waitForEventsResult
	require.NoError(t, json.Unmarshal(parts[1].Result, &watch), string(parts[1].Result))
	require.NotEqual(t, uuid.Nil, watch.ID, string(parts[1].Result))
	require.Empty(t, watch.Warning)
	require.Len(t, watch.Processes, 1, string(parts[1].Result))
	return started.BackgroundProcessID
}

// TestForkCLIE2EExitWake starts a process in the background with bash and
// watches it with a literal wait_for_events call. Its exit after the turn
// ended wakes the chat with its exit code and output.
func TestForkCLIE2EExitWake(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, forkCLIE2ETimeout)
	release := forkCLIE2EFIFO(t, "release")
	const prompt = "The build is done."

	command := fmt.Sprintf("read x < %s; echo finished; exit 3", forkCLIE2EQuote(release))
	f := newForkCLIE2E(t, forkCLIE2EOptions{
		steps:   [][]chattest.AnthropicChunk{chattest.AnthropicToolCallChunks(forkCLIBashToolName, forkCLIScriptAsyncJSON(t, command, 0))},
		step:    forkCLIE2EWatch(prompt, nil, nil),
		wakeups: newForkCLIE2EReports(),
	})
	f.wait(t, database.ChatStatusWaiting)
	id := f.backgrounded(t)
	require.Empty(t, f.wakes(t, prompt), "the process still runs")
	require.Len(t, f.streams(), 3)

	forkCLIE2EWrite(ctx, t, release)
	wake := f.awaitWakes(t, prompt, 1)[0]
	require.Contains(t, wake, "Background process "+id)
	require.Contains(t, wake, "exited with code 3")
	require.Contains(t, wake, "finished")
	f.awaitStreams(t, 4)
}

// TestForkCLIE2EShellExitWake watches a background command that leaves a
// process behind. The report of the agent wakes the chat when the shell
// exits, without a recheck, and the end of the process wakes it no more. A
// coderd that does not know descendants_running sends the message without
// its note (#861).
func TestForkCLIE2EShellExitWake(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]string{
		"Current":   "exited with code 3, and processes it started still run.",
		"OldCoderd": "exited with code 3.",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, forkCLIE2ETimeout)
			release := forkCLIE2EFIFO(t, "release")
			pidFile := filepath.Join(t.TempDir(), "pid")
			const prompt = "The build is done."
			reports := newForkCLIE2EReports()
			reports.oldCoderd = name == "OldCoderd"

			command := fmt.Sprintf("read x < %s; sleep 300 & echo $! > %s; exit 3", forkCLIE2EQuote(release), forkCLIE2EQuote(pidFile))
			f := newForkCLIE2E(t, forkCLIE2EOptions{
				steps:   [][]chattest.AnthropicChunk{chattest.AnthropicToolCallChunks(forkCLIBashToolName, forkCLIScriptAsyncJSON(t, command, 0))},
				step:    forkCLIE2EWatch(prompt, nil, nil),
				wakeups: reports,
			})
			f.wait(t, database.ChatStatusWaiting)
			id := f.backgrounded(t)
			require.Empty(t, f.wakes(t, prompt), "the shell still runs")

			forkCLIE2EWrite(ctx, t, release)
			wake := f.awaitWakes(t, prompt, 1)[0]
			require.Contains(t, wake, want)
			f.awaitStreams(t, 4)
			pid, err := os.ReadFile(pidFile)
			require.NoError(t, err)
			require.True(t, forkCLIE2EAlive(t, string(pid)), "the wake waited for the child")
			require.Equal(t, 1, reports.exits(id))

			require.NoError(t, f.agent.conn.SignalProcess(ctx, id, "kill"))
			testutil.Eventually(ctx, t, func(context.Context) bool {
				return reports.exits(id) == 2
			}, testutil.IntervalFast, "the agent did not report the end of the job")
			require.Len(t, f.wakes(t, prompt), 1)
			require.Len(t, f.streams(), 4)

			results := f.results(t)
			var result waitForEventsResult
			require.NoError(t, json.Unmarshal(results[len(results)-1].Result, &result))
			fdb, err := forkdb.From(f.db)
			require.NoError(t, err)
			watches, err := fdb.ListChatWakeupWatchesByWakeupID(ctx, result.ID)
			require.NoError(t, err)
			require.Len(t, watches, 1)
			require.True(t, watches[0].DeliveredAt.Valid, "nothing is left to deliver")
			require.NotContains(t, string(watches[0].Spec), "rechecked_at")
		})
	}
}

// forkCLIE2EJobPattern finds the first process_id key in the tool results
// of a model request. A bash result names it only in its job.
var forkCLIE2EJobPattern = regexp.MustCompile(`[{,]\s*\\*"process_id\\*"\s*:\s*\\*"([^"\\]+)`)

// TestForkCLIE2EShellExitedDescendants runs a bash call whose shell exits
// while a process it started still runs. The call returns with the shell's
// exit code and output well before its foreground limit, and its job names
// the process group. A watch of the job fires at once and tells that
// processes still run. One with an output pattern fires once a signal, as
// process_signal sends it, ends the group.
func TestForkCLIE2EShellExitedDescendants(t *testing.T) {
	t.Parallel()
	t.Run("Exit", func(t *testing.T) {
		t.Parallel()
		forkCLIE2EWatchLeftChild(t, "")
	})
	t.Run("OutputPattern", func(t *testing.T) {
		t.Parallel()
		forkCLIE2EWatchLeftChild(t, "never printed")
	})
}

func forkCLIE2EWatchLeftChild(t *testing.T, pattern string) {
	ctx := testutil.Context(t, forkCLIE2ETimeout)
	pidFile := filepath.Join(t.TempDir(), "pid")
	const prompt = "The server stopped."
	const limit = 20_000

	// The list call returns only once the agent serves the bridge, so the
	// shell is still alive when the agent checks it, and the call is
	// bridged.
	command := fmt.Sprintf("%s > /dev/null || exit 7; sleep 300 & echo $! > %s; echo ready",
		forkCLIE2EClient(t, "list"), forkCLIE2EQuote(pidFile))
	f := newForkCLIE2E(t, forkCLIE2EOptions{
		steps: [][]chattest.AnthropicChunk{chattest.AnthropicToolCallChunks(forkCLIBashToolName, forkCLIScriptAsyncJSON(t, command, limit))},
		step: func(i int, req *chattest.AnthropicRequest) []chattest.AnthropicChunk {
			if i != 1 {
				return nil
			}
			raw, err := json.Marshal(req.Messages)
			if err != nil {
				return nil
			}
			match := forkCLIE2EJobPattern.FindSubmatch(raw)
			if match == nil {
				return chattest.AnthropicTextChunks("no job")
			}
			wait := "coder tool wait_for_events --process_ids " + forkCLIE2EQuote(string(match[1])) + " --prompt " + forkCLIE2EQuote(prompt)
			if pattern != "" {
				wait += " --process_output_pattern " + forkCLIE2EQuote(pattern)
			}
			input, _ := json.Marshal(forkCLIShellInput{Command: wait, Description: "d"})
			return chattest.AnthropicToolCallChunks(forkCLIBashToolName, string(input))
		},
		wakeups: newForkCLIE2EReports(),
	})
	f.wait(t, database.ChatStatusWaiting)

	var parts []codersdk.ChatMessagePart
	for _, part := range f.results(t) {
		if part.ToolName == forkCLIBashToolName {
			parts = append(parts, part)
		}
	}
	require.Len(t, parts, 2)
	result := forkCLIBashResultOf(t, string(parts[0].Result))
	require.True(t, result.Success, "%+v", result)
	require.Zero(t, result.ExitCode)
	require.Equal(t, "ready\n", result.Output)
	require.Empty(t, result.BackgroundProcessID)
	require.Less(t, result.WallDurationMs, int64(limit/2), "the call waited for the child, not the shell")
	require.NotNil(t, result.Job, "%+v", result)
	require.True(t, result.Job.DescendantsRunning, "%+v", result.Job)
	require.Contains(t, result.Note, forkCLIScriptHandoffNote)
	require.Contains(t, result.Note, "processes it started still run")
	id := result.Job.ProcessID
	require.NotEmpty(t, id)

	require.False(t, parts[1].IsError, string(parts[1].Result))
	var watch waitForEventsResult
	require.NoError(t, json.Unmarshal(parts[1].Result, &watch), string(parts[1].Result))
	require.Empty(t, watch.Warning)
	require.Len(t, watch.Processes, 1, string(parts[1].Result))

	pid, err := os.ReadFile(pidFile)
	require.NoError(t, err)
	require.True(t, forkCLIE2EAlive(t, string(pid)))
	want := "exited with code 0, and processes it started still run."
	if pattern != "" {
		require.Len(t, f.streams(), 3)
		require.Empty(t, f.wakes(t, prompt), "the child still runs")
		want = "exited with code 0."
	} else {
		f.awaitWakes(t, prompt, 1)
		require.True(t, forkCLIE2EAlive(t, string(pid)), "the wake waited for the child")
	}

	require.NoError(t, f.agent.conn.SignalProcess(ctx, id, "kill"))
	forkCLIE2EGone(ctx, t, string(pid))
	wake := f.awaitWakes(t, prompt, 1)[0]
	require.Contains(t, wake, "Background process "+id)
	require.Contains(t, wake, want, "the wake carries the shell's exit code")
	f.awaitStreams(t, 4)
}

// TestForkCLIE2EExitBeforeWatch watches a background process that already
// exited: the watch fires at once.
func TestForkCLIE2EExitBeforeWatch(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, forkCLIE2ETimeout)
	reports := newForkCLIE2EReports()
	const prompt = "The build is done."

	f := newForkCLIE2E(t, forkCLIE2EOptions{
		steps: [][]chattest.AnthropicChunk{chattest.AnthropicToolCallChunks(forkCLIBashToolName, forkCLIScriptAsyncJSON(t, "echo early; exit 3", 0))},
		step: forkCLIE2EWatch(prompt, nil, func(id string) {
			_, _ = reports.awaitExit(ctx, id)
		}),
		wakeups: reports,
	})
	wake := f.awaitWakes(t, prompt, 1)[0]
	id := f.backgrounded(t)
	exit, err := reports.awaitExit(ctx, id)
	require.NoError(t, err)
	require.EqualValues(t, 3, exit.GetExitCode())
	require.Contains(t, wake, "Background process "+id)
	require.Contains(t, wake, "exited with code 3")
	require.Contains(t, wake, "early")
	f.awaitStreams(t, 4)
}

// TestForkCLIE2EOutputWake watches the output of a background process: a
// matching line wakes the chat while the process runs, and its exit wakes
// it again.
func TestForkCLIE2EOutputWake(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, forkCLIE2ETimeout)
	first, second := forkCLIE2EFIFO(t, "first"), forkCLIE2EFIFO(t, "second")
	const prompt = "The server printed."

	command := fmt.Sprintf("read x < %s; echo ready; read x < %s; exit 4", forkCLIE2EQuote(first), forkCLIE2EQuote(second))
	f := newForkCLIE2E(t, forkCLIE2EOptions{
		steps: [][]chattest.AnthropicChunk{chattest.AnthropicToolCallChunks(forkCLIBashToolName, forkCLIScriptAsyncJSON(t, command, 0))},
		step: forkCLIE2EWatch(prompt, []string{
			"--process_output_pattern", "^ready$", "--process_output_cooldown_seconds", "0",
		}, nil),
		wakeups: newForkCLIE2EReports(),
	})
	f.wait(t, database.ChatStatusWaiting)
	id := f.backgrounded(t)
	require.Empty(t, f.wakes(t, prompt))

	forkCLIE2EWrite(ctx, t, first)
	wake := f.awaitWakes(t, prompt, 1)[0]
	require.Contains(t, wake, "Background process "+id)
	require.Contains(t, wake, "is still running and printed 1 new line matching `^ready$`")
	f.awaitStreams(t, 4)

	forkCLIE2EWrite(ctx, t, second)
	wake = f.awaitWakes(t, prompt, 2)[1]
	require.Contains(t, wake, "Background process "+id)
	require.Contains(t, wake, "exited with code 4")
	f.awaitStreams(t, 5)
}

// TestForkCLIE2EExitWakeServerRestart closes the server between the watch
// and the exit. The Agent API fires the watch while no server runs, and
// the next server delivers the wake-up.
func TestForkCLIE2EExitWakeServerRestart(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, forkCLIE2ETimeout)
	release := forkCLIE2EFIFO(t, "release")
	reports := newForkCLIE2EReports()
	const prompt = "The build is done."

	command := fmt.Sprintf("read x < %s; echo finished; exit 3", forkCLIE2EQuote(release))
	f := newForkCLIE2E(t, forkCLIE2EOptions{
		steps:   [][]chattest.AnthropicChunk{chattest.AnthropicToolCallChunks(forkCLIBashToolName, forkCLIScriptAsyncJSON(t, command, 0))},
		step:    forkCLIE2EWatch(prompt, nil, nil),
		wakeups: reports,
	})
	f.wait(t, database.ChatStatusWaiting)
	id := f.backgrounded(t)
	require.NoError(t, f.server.Close())

	forkCLIE2EWrite(ctx, t, release)
	_, err := reports.awaitExit(ctx, id)
	require.NoError(t, err)
	require.Empty(t, f.wakes(t, prompt))

	f.server = f.serve()
	wake := f.awaitWakes(t, prompt, 1)[0]
	require.Contains(t, wake, "Background process "+id)
	require.Contains(t, wake, "exited with code 3")
	f.awaitStreams(t, 4)
}

// TestForkCLIE2EExitWakeNoBridge runs the background process on an agent
// without the bridge, which starts it as execute does. Its exit wakes the
// chat the same way.
func TestForkCLIE2EExitWakeNoBridge(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, forkCLIE2ETimeout)
	release := forkCLIE2EFIFO(t, "release")
	const prompt = "The build is done."

	command := fmt.Sprintf("read x < %s; echo finished; exit 3", forkCLIE2EQuote(release))
	f := newForkCLIE2E(t, forkCLIE2EOptions{
		steps:     [][]chattest.AnthropicChunk{chattest.AnthropicToolCallChunks(forkCLIBashToolName, forkCLIScriptAsyncJSON(t, command, 0))},
		step:      forkCLIE2EWatch(prompt, nil, nil),
		unbridged: true,
		wakeups:   newForkCLIE2EReports(),
	})
	f.wait(t, database.ChatStatusWaiting)
	id := f.backgrounded(t)
	require.Empty(t, f.wakes(t, prompt))

	forkCLIE2EWrite(ctx, t, release)
	wake := f.awaitWakes(t, prompt, 1)[0]
	require.Contains(t, wake, "Background process "+id)
	require.Contains(t, wake, "exited with code 3")
	require.Contains(t, wake, "finished")
	f.awaitStreams(t, 4)
}

// TestForkCLIE2EExitWakeSecretAnswer watches a background process that
// prints a secret answer of the chat. The agent reports the value, and
// the wake-up and the stored watch hold its placeholder instead.
func TestForkCLIE2EExitWakeSecretAnswer(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, forkCLIE2ETimeout)
	release := forkCLIE2EFIFO(t, "release")
	reports := newForkCLIE2EReports()
	value := "s3cr3t-" + uuid.NewString()
	secret := filepath.Join(t.TempDir(), "secret")
	require.NoError(t, os.WriteFile(secret, []byte(value+"\n"), 0o600))
	const prompt = "The build is done."

	command := fmt.Sprintf("read x < %s; cat %s", forkCLIE2EQuote(release), forkCLIE2EQuote(secret))
	f := newForkCLIE2E(t, forkCLIE2EOptions{
		steps:   [][]chattest.AnthropicChunk{chattest.AnthropicToolCallChunks(forkCLIBashToolName, forkCLIScriptAsyncJSON(t, command, 0))},
		step:    forkCLIE2EWatch(prompt, nil, nil),
		wakeups: reports,
	})
	fdb, err := forkdb.From(f.db)
	require.NoError(t, err)
	require.NoError(t, fdb.InsertChatSecretAnswer(ctx, forkdb.InsertChatSecretAnswerParams{ChatID: f.chat.ID, ToolCallID: "ask", Value: value}))
	f.wait(t, database.ChatStatusWaiting)
	id := f.backgrounded(t)

	forkCLIE2EWrite(ctx, t, release)
	exit, err := reports.awaitExit(ctx, id)
	require.NoError(t, err)
	require.Contains(t, exit.GetOutputTail(), value, "the agent reports the output as it is")
	wake := f.awaitWakes(t, prompt, 1)[0]
	require.Contains(t, wake, "Background process "+id)
	require.Contains(t, wake, secretPlaceholder("ask"))
	require.NotContains(t, wake, value)
	f.awaitStreams(t, 4)

	wakeups, err := fdb.ListChatWakeupsByChatID(ctx, forkdb.ListChatWakeupsByChatIDParams{ChatID: f.chat.ID})
	require.NoError(t, err)
	require.Len(t, wakeups, 1)
	watches, err := fdb.ListChatWakeupWatchesByWakeupID(ctx, wakeups[0].ID)
	require.NoError(t, err)
	require.Len(t, watches, 1)
	require.True(t, watches[0].DeliveredAt.Valid)
	require.NotContains(t, string(watches[0].Spec), value)
	for _, part := range f.results(t) {
		require.NotContains(t, string(part.Result), value)
	}
}

// TestForkCLIE2EBridgeVersion runs bash calls on a real agent that refuses
// the bridged start of another version. The refusal comes before the agent
// claims the tool call ID, so the plain start with the same ID runs the
// command once. A command that names `coder tool` gets the note, and an
// ordinary command reads as it does on any agent.
func TestForkCLIE2EBridgeVersion(t *testing.T) {
	t.Parallel()
	count := filepath.Join(t.TempDir(), "count")
	path, content := forkCLIE2ENote(t)
	// The shell that runs the tests can have a bridge of its own.
	command := fmt.Sprintf("unset %s; echo run >> %s; %s; echo rc=$? # coder tool",
		forktoolcli.EnvBridge, forkCLIE2EQuote(count), forkCLIE2EClient(t, "read_file", "--path", path))
	var conn *forkCLIE2EVersionConn
	f := newForkCLIE2E(t, forkCLIE2EOptions{
		steps: [][]chattest.AnthropicChunk{
			forkCLIBashStep(t, command),
			forkCLIBashStep(t, "ls -la | head"),
		},
		conn: func(agentConn workspacesdk.AgentConn) workspacesdk.AgentConn {
			conn = newForkCLIE2EVersionConn(t, agentConn)
			return conn
		},
	})
	f.wait(t, database.ChatStatusWaiting)

	// The agent row names no run, so nothing keeps the answer past the
	// step, and each step asks the agent once.
	for range 2 {
		answer := testutil.RequireReceive(f.ctx, t, conn.answers)
		require.NotNil(t, answer.Error)
		require.Equal(t, forkclitool.ErrorVersionMismatch, answer.Error.Code)
	}
	require.Empty(t, conn.answers)
	results := f.bashResults(t)
	require.Len(t, results, 2)
	require.Contains(t, results[0].Output, forktoolcli.EnvBridge+" is not set")
	require.Contains(t, results[0].Output, "rc=1")
	require.NotContains(t, results[0].Output, content)
	require.Equal(t, forkCLIUnbridgedVersion.note(), results[0].Note)
	require.True(t, results[1].Success)
	require.Empty(t, results[1].Note)
	runs, err := os.ReadFile(count)
	require.NoError(t, err)
	require.Equal(t, "run\n", string(runs), "the command did not run exactly once")
	require.Empty(t, f.events("read_file"))
}

// TestForkCLIE2ESchemaErrors shows that a call whose input does not match the
// schema tells the model what the field accepts, as a literal command, which
// starts no process, and from a script on a real agent.
func TestForkCLIE2ESchemaErrors(t *testing.T) {
	t.Parallel()
	const private = "sk-live-4242"
	f := newForkCLIE2E(t, forkCLIE2EOptions{
		production:  true,
		experiments: codersdk.Experiments{codersdk.ExperimentForkSubagentIsolation},
		steps: [][]chattest.AnthropicChunk{
			forkCLIBashStep(t, `coder tool spawn_agent --json '{"type":"general","title":"x","prompt":5}'`),
			forkCLIBashStep(t, "coder tool spawn_agent --type general --title x --prompt y --isolation "+private),
			forkCLIBashStep(t, `coder tool edit_files --json '{"files":[{"path":"/a","edits":"`+private+`"}]}'`),
			forkCLIBashStep(t, forkCLIE2EClient(t, "read_file", "--json", `{"path":["`+private+`"]}`)),
		},
	})
	f.wait(t, database.ChatStatusWaiting)

	streams := f.streams()
	require.Len(t, streams, 5)
	for i, want := range []string{
		"spawn_agent input does not match its schema: prompt must be a string; run coder tool spawn_agent --help",
		"spawn_agent input does not match its schema: isolation must be one of shared, worktree, workspace; run coder tool spawn_agent --help",
		"edit_files input does not match its schema: files[0].edits must be an array; run coder tool edit_files --help",
		"read_file input does not match its schema: path must be a string; run coder tool read_file --help",
	} {
		require.Contains(t, promptLoadRequestText(t, streams[i+1]), want)
	}
	for _, part := range f.results(t) {
		require.NotContains(t, string(part.Result), private)
	}
	require.Empty(t, f.events("spawn_agent"))
	require.Empty(t, f.events("read_file"))
}
