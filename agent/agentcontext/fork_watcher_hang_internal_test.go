package agentcontext

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/fsnotify/fsnotify"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
)

// testStall makes a file system call hang, as an open that waits for a macOS
// privacy prompt or a stat on a dead network mount does.
type testStall struct {
	// hung counts the calls that hang.
	hung atomic.Int32
	// entered receives when a call starts to hang.
	entered chan struct{}
	release func()
}

// stallCall makes every call of the kind on path hang until release.
func stallCall(t *testing.T, call, path string) *testStall {
	t.Helper()
	hang := make(chan struct{})
	key := stallKey{call: call, path: path}
	s := &testStall{entered: make(chan struct{}, 100)}
	var released atomic.Bool
	s.release = func() {
		if released.CompareAndSwap(false, true) {
			stalls.Delete(key)
			close(hang)
		}
	}
	stalls.Store(key, func() {
		s.hung.Add(1)
		defer s.hung.Add(-1)
		s.entered <- struct{}{}
		<-hang
	})
	t.Cleanup(s.release)
	return s
}

// async runs f and returns a channel that closes when f returned.
func async(f func()) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	return done
}

// advanceUntil fires the timers of clock one after another until done
// closes.
func advanceUntil(ctx context.Context, t *testing.T, clock *quartz.Mock, done <-chan struct{}) {
	t.Helper()
	advanceWhile(ctx, t, clock, func() bool {
		select {
		case <-done:
			return false
		default:
			return true
		}
	})
}

func advanceWhile(ctx context.Context, t *testing.T, clock *quartz.Mock, waiting func() bool) {
	t.Helper()
	require.True(t, testutil.Eventually(ctx, t, func(ctx context.Context) bool {
		if !waiting() {
			return true
		}
		_, w := clock.AdvanceNext()
		w.MustWait(ctx)
		return false
	}, testutil.IntervalFast))
}

// hungWatcher returns a watcher whose Sync of roots gave up on an Add of
// root that hangs.
func hungWatcher(ctx context.Context, t *testing.T, root string, roots []ScanRoot) (*Watcher, *testStall, *quartz.Mock, chan struct{}) {
	t.Helper()
	clock := quartz.NewMock(t)
	changes := make(chan struct{}, 10)
	w, err := NewWatcher(WatcherOptions{Logger: testutil.Logger(t), Clock: clock, OnChange: func() { changes <- struct{}{} }})
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })
	stall := stallCall(t, "add", root)
	synced := async(func() { w.Sync(ctx, roots) })
	testutil.TryReceive(ctx, t, stall.entered)
	advanceUntil(ctx, t, clock, synced)
	return w, stall, clock, changes
}

func fsnotifyOf(w *Watcher) *fsnotify.Watcher {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.watcher
}

func isWatched(w *Watcher, dir string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	_, ok := w.watched[dir]
	return ok
}

// While an Add hangs, nothing that takes the lock of the watcher waits for
// it, and a Sync returns at once. The watcher is uncovered. When the Add
// returns, its watch is recorded, the newest skipped Sync runs, and a change
// is signaled.
func TestWatcher_HungAdd(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitShort)
	base := t.TempDir()
	root, other := filepath.Join(base, "root"), filepath.Join(base, "other")
	require.NoError(t, os.Mkdir(root, 0o755))
	require.NoError(t, os.Mkdir(other, 0o755))
	w, stall, clock, changes := hungWatcher(ctx, t, root, []ScanRoot{{Path: root}})

	testutil.TryReceive(ctx, t, async(func() {
		_, covered := w.coverage()
		require.False(t, covered)
		require.Empty(t, w.Degraded())
		require.False(t, w.inPackWatch(root))
		w.Sync(ctx, []ScanRoot{{Path: base}})
		w.Sync(ctx, []ScanRoot{{Path: root}, {Path: other}})
	}))
	require.EqualValues(t, 1, stall.hung.Load(), "the skipped Syncs start nothing")
	require.False(t, isWatched(w, root))

	stall.release()
	testutil.Eventually(ctx, t, func(context.Context) bool {
		_, covered := w.coverage()
		return isWatched(w, root) && isWatched(w, other) && !covered
	}, testutil.IntervalFast, "both watches are in place and the change is pending")
	require.False(t, isWatched(w, base), "only the newest skipped Sync runs")
	clock.Advance(w.debounce).MustWait(ctx)
	testutil.TryReceive(ctx, t, changes)

	w.Sync(ctx, []ScanRoot{{Path: root}, {Path: other}})
	_, covered := w.coverage()
	require.True(t, covered)
	require.NoError(t, os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("x"), 0o600))
	testutil.Eventually(ctx, t, func(context.Context) bool {
		_, covered := w.coverage()
		return !covered
	}, testutil.IntervalFast, "the late watch reports events")
}

// An event or an overflow that arrives while the Add of a directory hangs
// can mean that its watch is dead, so the watch is not recorded, and the
// next Sync adds it again.
func TestWatcher_HungAddOfRemovedDirectory(t *testing.T) {
	t.Parallel()
	for name, drop := range map[string]func(w *Watcher, root string){
		"Removed":  func(w *Watcher, root string) { w.forgetRemovedWatch(fsnotify.Event{Name: root, Op: fsnotify.Remove}) },
		"Overflow": func(w *Watcher, _ string) { w.dropWatchesAfterOverflow() },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitShort)
			root := t.TempDir()
			w, stall, _, _ := hungWatcher(ctx, t, root, []ScanRoot{{Path: root}})
			testutil.TryReceive(ctx, t, async(func() { drop(w, root) }))

			stall.release()
			testutil.Eventually(ctx, t, func(context.Context) bool {
				w.mu.Lock()
				defer w.mu.Unlock()
				return w.timer != nil
			}, testutil.IntervalFast, "the late pass ended")
			require.False(t, isWatched(w, root))

			w.Sync(ctx, []ScanRoot{{Path: root}})
			require.True(t, isWatched(w, root))
		})
	}
}

// A root that is no longer wanted when its Add returns loses its watch.
func TestWatcher_HungAddOfDroppedRoot(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitShort)
	base := t.TempDir()
	root, other := filepath.Join(base, "root"), filepath.Join(base, "other")
	require.NoError(t, os.Mkdir(root, 0o755))
	require.NoError(t, os.Mkdir(other, 0o755))
	w, stall, _, _ := hungWatcher(ctx, t, root, []ScanRoot{{Path: root}})
	w.Sync(ctx, []ScanRoot{{Path: other}})
	fsw := fsnotifyOf(w)

	stall.release()
	testutil.Eventually(ctx, t, func(context.Context) bool { return isWatched(w, other) }, testutil.IntervalFast)
	require.False(t, isWatched(w, root))
	require.Equal(t, []string{other}, fsw.WatchList())
}

// Close does not wait for an Add that hangs. fsnotify stays open until the
// Add returned, and no watch is recorded then.
func TestWatcher_HungAddClose(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitShort)
	base := t.TempDir()
	root := filepath.Join(base, "root")
	require.NoError(t, os.Mkdir(root, 0o755))
	w, stall, _, _ := hungWatcher(ctx, t, root, []ScanRoot{{Path: root}, {Path: base}})
	fsw := fsnotifyOf(w)
	testutil.TryReceive(ctx, t, async(func() { _ = w.Close() }))
	require.NotNil(t, fsw.WatchList(), "fsnotify is open while the Add runs")

	stall.release()
	testutil.Eventually(ctx, t, func(context.Context) bool { return fsw.WatchList() == nil }, testutil.IntervalFast, "the pass closes fsnotify")
	require.False(t, isWatched(w, root))
	require.False(t, isWatched(w, base), "the pass adds nothing after Close")
}

// hangPusher takes every push. It advertises plugin packs, so every connection
// resolves again, and turns the resolve cache on.
type hangPusher struct{ pushed chan *PushRequest }

func (p *hangPusher) PushContextState(ctx context.Context, req *PushRequest) (*PushResponse, error) {
	select {
	case p.pushed <- req:
		return &PushResponse{Accepted: true, ForkPluginPacks: true, ForkContextCache: true}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// settled returns the content the first settled push of a connection has for
// the AGENTS.md of dir.
func (p *hangPusher) settled(ctx context.Context, t *testing.T, dir string) string {
	t.Helper()
	for {
		req := testutil.TryReceive(ctx, t, p.pushed)
		if req.CapabilityGeneration != 0 {
			continue
		}
		for _, r := range req.Resources {
			if r.Source == filepath.Join(dir, "AGENTS.md") {
				return string(r.Payload)
			}
		}
		return ""
	}
}

// connect starts a push loop, as a coderd connection does. hangUp ends it
// and waits until it returned.
func (p *hangPusher) connect(ctx context.Context, t *testing.T, m *Manager, clock *quartz.Mock) (hangUp func()) {
	t.Helper()
	pushCtx, cancel := context.WithCancel(ctx)
	done := async(func() { _ = m.RunPush(pushCtx, p, PushOptions{Logger: testutil.Logger(t)}) })
	return func() {
		cancel()
		advanceUntil(ctx, t, clock, done)
	}
}

func hangManager(t *testing.T) (*Manager, *quartz.Mock, string) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("v1"), 0o600))
	clock := quartz.NewMock(t)
	return NewManager(ManagerOptions{Logger: testutil.Logger(t), Clock: clock, WorkingDir: func() string { return dir }}), clock, dir
}

// While the Add of the working directory hangs, the first and a later
// connection get the context as it is, uncached. Their push loops end with
// the connection, and the Manager closes.
func TestRunPush_HungAdd(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitMedium)
	m, clock, dir := hangManager(t)
	stall := stallCall(t, "add", dir)
	run := async(func() { _ = m.Run(ctx) })
	testutil.TryReceive(ctx, t, stall.entered)
	m.SetReady()
	m.mu.Lock()
	w := m.watcher
	m.mu.Unlock()
	advanceWhile(ctx, t, clock, func() bool { return !w.cover.hang.passes.Overdue() })

	p := &hangPusher{pushed: make(chan *PushRequest)}
	hangUp := p.connect(ctx, t, m, clock)
	require.Equal(t, "v1", p.settled(ctx, t, dir))
	hangUp()

	require.NoError(t, os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("v2"), 0o600))
	hangUp = p.connect(ctx, t, m, clock)
	require.Equal(t, "v2", p.settled(ctx, t, dir))
	hangUp()
	require.EqualValues(t, 1, stall.hung.Load())
	m.resolveCache.mu.Lock()
	cached := len(m.resolveCache.entries)
	m.resolveCache.mu.Unlock()
	require.Zero(t, cached)

	advanceUntil(ctx, t, clock, async(func() { _ = m.Close() }))
	testutil.TryReceive(ctx, t, run)
}

// The resolver, the watcher and the resolve cache stat the root.
func TestRunPush_HungStat(t *testing.T) {
	t.Parallel()
	m, clock, dir := hangManager(t)
	testHungResolve(t, m, clock, dir, stallCall(t, "stat", dir))
}

// The built-in roots are canonicalized before each resolve.
//
//nolint:paralleltest // Every Manager of the test binary has these roots.
func TestRunPush_HungCanonicalize(t *testing.T) {
	m, clock, dir := hangManager(t)
	testHungResolve(t, m, clock, dir, stallCall(t, "canonicalize", defaultBuiltinRoots()[0]))
}

// testHungResolve checks that while a resolve hangs, every push loop ends
// with its connection. At most one goroutine each of the push loops, of Run
// and of the watcher hangs, however often the agent connects, and nothing
// else that takes the lock of the Manager waits. When the call returns, the current connection
// gets the context.
func testHungResolve(t *testing.T, m *Manager, clock *quartz.Mock, dir string, stall *testStall) {
	t.Helper()
	ctx := testutil.Context(t, testutil.WaitMedium)
	run := async(func() { _ = m.Run(ctx) })
	testutil.TryReceive(ctx, t, m.Started())
	testutil.TryReceive(ctx, t, stall.entered)
	m.SetReady()

	p := &hangPusher{pushed: make(chan *PushRequest)}
	for range 4 {
		hangUp := p.connect(ctx, t, m, clock)
		testutil.TryReceive(ctx, t, async(func() { _, _ = m.Snapshot(), m.Sources() }))
		hangUp()
	}
	require.LessOrEqual(t, stall.hung.Load(), int32(3), "one of the push loops, one of Run and one of the watcher")

	hangUp := p.connect(ctx, t, m, clock)
	stall.release()
	require.Equal(t, "v1", p.settled(ctx, t, dir))
	hangUp()
	advanceUntil(ctx, t, clock, async(func() { _ = m.Close() }))
	testutil.TryReceive(ctx, t, run)
}

// Close of the Manager does not wait for a resolve that hangs.
func TestManager_HungResolveClose(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitMedium)
	m, clock, dir := hangManager(t)
	stall := stallCall(t, "stat", dir)
	run := async(func() { _ = m.Run(ctx) })
	testutil.TryReceive(ctx, t, stall.entered)
	m.SetReady()
	// The watcher hangs first. Run gives up on that and resolves.
	advanceWhile(ctx, t, clock, func() bool { return stall.hung.Load() < 2 })
	advanceUntil(ctx, t, clock, async(func() { _ = m.Close() }))
	testutil.TryReceive(ctx, t, run)
	require.EqualValues(t, 2, stall.hung.Load())
	require.Zero(t, m.Snapshot().Version)
}
