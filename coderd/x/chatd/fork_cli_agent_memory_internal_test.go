package chatd

import (
	"context"
	"database/sql"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3/sloggers/slogtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbmock"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk/agentconnmock"
	"github.com/coder/coder/v2/codersdk/x/forkclitool"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
	"github.com/coder/websocket"
)

// nextStep gives the harness the CLI runtime of a new generation step, so
// only the server's memory carries over from the steps before.
func (h *forkCLIScriptHarness) nextStep() {
	turn := *h.prepared.forkCLI
	old := turn.script
	turn.script = &forkCLIScriptRuntime{Dispatcher: old.Dispatcher, Limits: old.Limits, Journal: old.Journal}
	h.prepared.forkCLI = &turn
}

// runPlain runs forkCLIScriptCommand as the one bash call of the current
// step and returns its result.
func (h *forkCLIScriptHarness) runPlain(ctx context.Context) forkCLIBashResult {
	h.t.Helper()
	call := forkCLIBashCall(forkCLIShellJSON(h.t, forkCLIScriptCommand))
	resp := h.run(h.step(ctx, call), uuid.New(), call)
	return forkCLIBashResultOf(h.t, resp.Content)
}

func forkCLIAgentRow(id uuid.UUID, started time.Time, version string) database.WorkspaceAgent {
	return database.WorkspaceAgent{ID: id, StartedAt: sql.NullTime{Time: started, Valid: true}, Version: version}
}

// TestForkCLIAgentMemoryUnbridged checks that the server remembers that an
// agent run cannot bridge across steps and chats, and that each chat sees
// the legacy note once per agent run. A restart or an update of the agent
// asks again, and a row that names no run keeps the answers in the step.
func TestForkCLIAgentMemoryUnbridged(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	h := newForkCLIScriptHarness(t, nil, nil)
	h.agent.dial = func(int) error { return forkCLIScriptDialStatus(http.StatusNotFound) }
	h.agent.legacy = true
	started := time.Now().UTC().Truncate(time.Second)
	h.row = forkCLIAgentRow(h.row.ID, started, "v2.30.0")

	require.Equal(t, forkCLIScriptLegacyNote, h.runPlain(ctx).Note)
	require.Equal(t, 1, h.agent.counts().dials)

	h.nextStep()
	h.conn = &forkCLIScriptBridgedAgent{h.agent}
	require.Empty(t, h.runPlain(ctx).Note, "a later step said the agent is old a second time")
	counts := h.agent.counts()
	require.Equal(t, 1, counts.dials, "a later step dialed the agent run again")
	require.Equal(t, 2, counts.starts)

	h.nextStep()
	h.prepared.Chat.ID = uuid.New()
	require.Equal(t, forkCLIScriptLegacyNote, h.runPlain(ctx).Note, "another chat did not see the note")
	require.Equal(t, 1, h.agent.counts().dials, "another chat dialed the agent run again")

	h.nextStep()
	h.row = forkCLIAgentRow(h.row.ID, started.Add(time.Minute), "v2.30.0")
	require.Equal(t, forkCLIScriptLegacyNote, h.runPlain(ctx).Note)
	require.Equal(t, 2, h.agent.counts().dials, "a restarted agent was not asked again")

	h.nextStep()
	h.row = forkCLIAgentRow(h.row.ID, started.Add(time.Minute), "v2.31.0")
	require.Equal(t, forkCLIScriptLegacyNote, h.runPlain(ctx).Note)
	require.Equal(t, 3, h.agent.counts().dials, "an updated agent was not asked again")

	h.row = database.WorkspaceAgent{ID: h.row.ID}
	for want := 4; want <= 5; want++ {
		h.nextStep()
		require.Equal(t, forkCLIScriptLegacyNote, h.runPlain(ctx).Note)
		require.Equal(t, want, h.agent.counts().dials, "a row without started_at was remembered past the step")
	}
}

// TestForkCLIAgentMemoryTransient checks that dial errors that leave the
// answer unknown are not remembered: the next step bridges.
func TestForkCLIAgentMemoryTransient(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	h := newForkCLIScriptHarness(t, nil, nil)
	var failing atomic.Bool
	failing.Store(true)
	h.agent.dial = func(int) error {
		if failing.Load() {
			return forkCLIScriptDialStatus(http.StatusBadGateway)
		}
		return nil
	}
	h.row = forkCLIAgentRow(h.row.ID, time.Now(), "v2.30.0")
	key, ok := forkCLIAgentKeyOf(h.row)
	require.True(t, ok)

	call := forkCLIBashCall(forkCLIShellJSON(t, forkCLIScriptCommand))
	result := forkCLIScriptExecuteResult(t, h.run(h.step(ctx, call), uuid.New(), call))
	require.False(t, result.Success)
	counts := h.agent.counts()
	require.Equal(t, forkCLIScriptStartAttempts, counts.dials)
	require.Zero(t, counts.starts)
	_, ok = h.s.server.forkCLIAgents.unbridgedOn(key)
	require.False(t, ok, "a transient dial error was remembered")

	failing.Store(false)
	h.nextStep()
	got := h.runPlain(ctx)
	require.True(t, got.Success)
	require.Empty(t, got.Note)
	require.Equal(t, forkclitool.ShellBash, testutil.RequireReceive(ctx, t, h.agent.bridge.starts).Process.Shell)
	require.Equal(t, websocket.StatusNormalClosure, h.peer(ctx).closed(ctx))
	require.Equal(t, forkCLIScriptStartAttempts+1, h.agent.counts().dials)
	require.Zero(t, h.agent.counts().starts)
}

// TestForkCLIAgentMemoryLevel checks that the start level stays in the
// step: a later step on the same agent run tries the shell start first
// again, while the legacy note it already saw is not shown again.
func TestForkCLIAgentMemoryLevel(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	h := newForkCLIScriptHarness(t, nil, nil)
	h.agent.bridge.refuseShell = true
	h.row = forkCLIAgentRow(h.row.ID, time.Now(), "v2.30.0")

	for i, note := range []string{forkCLIScriptLegacyNote, ""} {
		if i > 0 {
			h.nextStep()
		}
		result := h.runPlain(ctx)
		require.True(t, result.Success)
		require.Equal(t, note, result.Note)
		require.Equal(t, forkclitool.ShellBash, testutil.RequireReceive(ctx, t, h.agent.bridge.starts).Process.Shell)
		require.Empty(t, testutil.RequireReceive(ctx, t, h.agent.bridge.starts).Process.Shell)
		require.Equal(t, websocket.StatusNormalClosure, h.peer(ctx).closed(ctx))
		require.Equal(t, 2*(i+1), h.agent.counts().dials)
	}
}

// TestForkCLIAgentMemoryConcurrent runs many chats on one memory at once.
// Each chat sees each note once, and every chat reads the answer one of
// them recorded.
func TestForkCLIAgentMemoryConcurrent(t *testing.T) {
	t.Parallel()
	var memory forkCLIAgentMemory
	key := forkCLIAgentKey{agent: uuid.New(), startedAt: 1, version: "v"}
	const chats = 16
	var firsts atomic.Int64
	var wg sync.WaitGroup
	for range chats {
		chat := uuid.New()
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				memory.rememberUnbridged(key, forkCLIUnbridgedOutdated)
				for _, n := range []forkCLIJobNote{forkCLIJobNoteLegacy, forkCLIJobNoteSh, forkCLIJobNoteNoLog} {
					if memory.firstNote(forkCLINoteKey{chat: chat, agent: key}, n) {
						firsts.Add(1)
					}
				}
			}()
		}
	}
	wg.Wait()
	require.EqualValues(t, chats*3, firsts.Load())
	u, ok := memory.unbridgedOn(key)
	require.True(t, ok)
	require.Equal(t, forkCLIUnbridgedOutdated, u)
}

// TestForkCLICappedMap checks that the map drops its oldest key when a new
// key would grow it past its bound, and that setting a known key drops
// nothing.
func TestForkCLICappedMap(t *testing.T) {
	t.Parallel()
	var m forkCLICappedMap[int, string]
	for i := range 3 {
		m.put(i, "a", 3)
	}
	m.put(0, "b", 3)
	v, ok := m.get(0)
	require.True(t, ok)
	require.Equal(t, "b", v)
	m.put(3, "c", 3)
	_, ok = m.get(0)
	require.False(t, ok, "the oldest key was kept")
	for _, k := range []int{1, 2, 3} {
		_, ok := m.get(k)
		require.True(t, ok, "key %d was dropped", k)
	}
	require.Len(t, m.m, 3)
	require.Len(t, m.order, 3)
}

// TestForkCLIAgentKeyOf checks that only a row that names its agent and
// when it started keys an agent run.
func TestForkCLIAgentKeyOf(t *testing.T) {
	t.Parallel()
	id := uuid.New()
	started := time.Now()
	_, ok := forkCLIAgentKeyOf(database.WorkspaceAgent{ID: id})
	require.False(t, ok)
	_, ok = forkCLIAgentKeyOf(forkCLIAgentRow(uuid.Nil, started, "v"))
	require.False(t, ok)
	key, ok := forkCLIAgentKeyOf(forkCLIAgentRow(id, started, "v"))
	require.True(t, ok)
	require.Equal(t, forkCLIAgentKey{agent: id, startedAt: started.UnixNano(), version: "v"}, key)
}

// TestForkWithFreshAgent checks that a binding takes the row of a status
// check only when the read worked and names the same agent.
func TestForkWithFreshAgent(t *testing.T) {
	t.Parallel()
	id := uuid.New()
	b := workspaceBinding{agent: database.WorkspaceAgent{ID: id}}
	fresh := forkCLIAgentRow(id, time.Now(), "v")
	require.Equal(t, fresh, b.forkWithFreshAgent(fresh, nil).agent)
	require.Equal(t, b.agent, b.forkWithFreshAgent(fresh, xerrors.New("db down")).agent)
	require.Equal(t, b.agent, b.forkWithFreshAgent(forkCLIAgentRow(uuid.New(), time.Now(), "v"), nil).agent)
}

// TestForkCLIAgentBindingFreshRow checks that a cached connection binds
// the agent row its status check read, so the key of the agent run
// follows a restart that kept the connection.
func TestForkCLIAgentBindingFreshRow(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)
	db := dbmock.NewMockStore(ctrl)
	workspaceID, agentID := uuid.New(), uuid.New()
	expectLiveWorkspace(db, workspaceID)
	clock := quartz.NewMock(t)
	now := clock.Now()
	cached := forkCLIAgentRow(agentID, now.Add(-time.Hour), "v2.30.0")
	cached.FirstConnectedAt = sql.NullTime{Time: now.Add(-time.Hour), Valid: true}
	cached.LastConnectedAt = sql.NullTime{Time: now, Valid: true}
	fresh := cached
	fresh.StartedAt = sql.NullTime{Time: now.Add(-time.Minute), Valid: true}
	fresh.Version = "v2.31.0"
	db.EXPECT().GetWorkspaceAgentByID(gomock.Any(), agentID).Return(fresh, nil).Times(1)

	server := &Server{
		db:                             db,
		logger:                         slogtest.Make(t, &slogtest.Options{IgnoreErrors: true}),
		clock:                          clock,
		agentInactiveDisconnectTimeout: 30 * time.Second,
		dialTimeout:                    defaultDialTimeout,
	}
	server.agentConnFn = func(context.Context, uuid.UUID) (workspacesdk.AgentConn, func(), error) {
		return nil, nil, xerrors.New("should not be called")
	}
	chat := database.Chat{
		ID:          uuid.New(),
		WorkspaceID: uuid.NullUUID{UUID: workspaceID, Valid: true},
		AgentID:     uuid.NullUUID{UUID: agentID, Valid: true},
	}
	currentChat := chat
	conn := agentconnmock.NewMockAgentConn(ctrl)
	workspaceCtx := turnWorkspaceContext{
		server:      server,
		chatStateMu: &sync.Mutex{},
		currentChat: &currentChat,
		loadChatSnapshot: func(context.Context, uuid.UUID) (database.Chat, error) {
			return database.Chat{}, nil
		},
		agent:             cached,
		agentLoaded:       true,
		conn:              conn,
		releaseConn:       func() {},
		cachedWorkspaceID: chat.WorkspaceID,
	}
	defer workspaceCtx.close()

	binding, err := workspaceCtx.getWorkspaceBinding(testutil.Context(t, testutil.WaitShort))
	require.NoError(t, err)
	require.Same(t, conn, binding.conn)
	require.Equal(t, fresh, binding.agent)
	key, ok := forkCLIAgentKeyOf(binding.agent)
	require.True(t, ok)
	want, _ := forkCLIAgentKeyOf(fresh)
	require.Equal(t, want, key)
}
