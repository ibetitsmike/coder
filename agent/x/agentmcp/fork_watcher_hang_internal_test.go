package agentmcp

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/agent/agentexec"
	"github.com/coder/coder/v2/agent/forkhang"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

// hungConfigWatcher returns a Manager that reloaded the config of oldDir and
// whose watcher then keeps its lock until release, as it does while an
// fsnotify Add hangs.
func hungConfigWatcher(ctx context.Context, t *testing.T, oldDir string) (m *Manager, w *configWatcher, clock *quartz.Mock, release func()) {
	t.Helper()
	m = NewManager(ctx, testutil.Logger(t), agentexec.DefaultExecer, nil, nil, nil, nil)
	clock = quartz.NewMock(t)
	m.clock = clock
	require.NoError(t, m.Reload(ctx, []string{writeMCPConfig(t, oldDir, nil)}))
	m.mu.RLock()
	w = m.watcher
	m.mu.RUnlock()
	w.mu.Lock()
	return m, w, clock, w.mu.Unlock
}

// waitOut runs f, which waits for the hung watcher, and fires the timer of
// that wait.
func waitOut(ctx context.Context, t *testing.T, clock *quartz.Mock, tag string, f func() error) {
	t.Helper()
	trap := clock.Trap().NewTimer("forkhang", tag)
	defer trap.Close()
	done := make(chan error, 1)
	go func() { done <- f() }()
	trap.MustWait(ctx).MustRelease(ctx)
	clock.Advance(forkhang.PassWait).MustWait(ctx)
	require.NoError(t, testutil.TryReceive(ctx, t, done))
}

// A reload waits for an Add that hangs for a bounded time once, and the
// reloads after it do not wait. When the Add returns, the newest paths are
// watched, and a reload picks up what changed before that.
func TestReload_HungWatcher(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitShort)
	m, w, clock, release := hungConfigWatcher(ctx, t, t.TempDir())
	newDir := t.TempDir()
	path := writeMCPConfig(t, newDir, nil)
	waitOut(ctx, t, clock, "pass", func() error { return m.Reload(ctx, []string{path}) })
	require.NoError(t, m.Reconnect(ctx))
	require.NoError(t, m.Reconnect(ctx))

	writeMCPConfig(t, newDir, map[string]mcpServerEntry{"broken": {Command: "/does/not/exist"}})
	require.True(t, m.SnapshotChanged([]string{path}))
	release()
	testutil.Eventually(ctx, t, func(context.Context) bool { return !m.SnapshotChanged([]string{path}) }, testutil.IntervalFast)
	testutil.Eventually(ctx, t, func(context.Context) bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return len(w.files) == 1 && w.files[resolvePath(path)] != ""
	}, testutil.IntervalFast)
	require.NoError(t, m.Close())
}

// Close does not wait for an Add that hangs. The watcher closes when the Add
// returned.
func TestClose_HungWatcher(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitShort)
	m, w, clock, release := hungConfigWatcher(ctx, t, t.TempDir())
	waitOut(ctx, t, clock, "wait", m.Close)
	release()
	testutil.TryReceive(ctx, t, w.runDoneCh)
}
