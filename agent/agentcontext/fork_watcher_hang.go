package agentcontext

// This file is fork code: it keeps a file system call that never returns
// from stopping the agent. On macOS, fsnotify opens every entry of a
// directory it watches, and an open waits for as long as a privacy prompt is
// unanswered. On Linux, a stat on a dead network mount does not return
// either. No context ends such a call, and a goroutine that waits for a lock
// its caller holds does not end with a context either. The agent dials again
// only after RunPush returned, so one such call used to disconnect the
// workspace for good at the next server restart (#923).
//
// The rules:
//
//   - No file system or fsnotify call runs with Watcher.mu or Manager.mu
//     held. fsnotify has locks of its own that an Add can hold while it
//     hangs, so only the passes of Watcher.cover.hang.passes call into it.
//     They never overlap.
//   - Sync waits for its pass for at most forkhang.PassWait, and not at all
//     while an earlier pass is overdue. The watcher is uncovered until the
//     pass of a Sync that returned early ends, so no resolve result is
//     cached or taken from the cache. When
//     the call returns after all, the pass completes, the newest skipped
//     Sync runs, and a re-resolve picks up what changed in between.
//   - Close leaves the close of fsnotify to the pass that hangs, so nothing
//     is added to a closed fsnotify watcher.
//   - The push loop and Run each run their resolve work in a forkhang.Slot.
//     They return when their context ends, and a resolve that hangs keeps
//     its slot, so a later connection waits for it, until its own context
//     ends, instead of starting another one that would hang too.

import (
	"cmp"
	"context"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/fsnotify/fsnotify"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/agent/forkhang"
)

// errWatchGone is the result of an Add whose directory was removed before
// the watch was recorded.
var errWatchGone = xerrors.New("the directory was removed while its watch was added")

// watcherHang is the Watcher state that lets a pass run without w.mu,
// guarded by Watcher.mu.
type watcherHang struct {
	passes forkhang.Passes
	// unlocked is set while a pass released w.mu for a file system call. It
	// is between two watches then, so the watcher covers nothing.
	unlocked bool
	// adding is the directory whose Add runs, and gone is set when an event
	// said meanwhile that its watch is dead.
	adding string
	gone   bool
	// stale holds watches that the next pass removes from fsnotify.
	stale map[string]struct{}
	// closing is the fsnotify watcher that the current or next pass closes.
	closing *fsnotify.Watcher
}

// runSync runs a Sync pass unless the watcher has nothing to sync.
func (w *Watcher) runSync(ctx context.Context, pass func()) {
	w.mu.Lock()
	skip := w.closed || w.watcher == nil
	w.mu.Unlock()
	if skip {
		return
	}
	was := w.cover.hang.passes.Overdue()
	w.cover.hang.passes.Run(ctx, w.clock, func() {
		// A Sync that raced with Close can replace the queued pass that
		// closes fsnotify, so every pass ends with the close.
		defer w.finishClose()
		pass()
	}, w.lateSync)
	if !was && w.cover.hang.passes.Overdue() {
		w.mu.Lock()
		adding := w.cover.hang.adding
		w.mu.Unlock()
		w.logger.Warn(ctx, "context watcher waits for a file system call that does not return, changes to context files may not be noticed until it does",
			slog.F("adding_dir", adding))
	}
}

// lateSync re-resolves after a pass that callers gave up on: a change before
// its watches existed fired no event, and the resolves since then did not
// wait for it.
func (w *Watcher) lateSync() {
	w.mu.Lock()
	closed := w.closed
	w.mu.Unlock()
	if closed {
		return
	}
	w.logger.Info(context.Background(), "context watcher continues after a slow file system call")
	w.schedule()
}

// withoutLock runs f, which makes file system calls, without w.mu. The
// caller holds w.mu.
func (w *Watcher) withoutLock(f func()) {
	w.cover.hang.unlocked = true
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		w.cover.hang.unlocked = false
	}()
	f()
}

// adding runs add, which adds the watch of path, without w.mu. It reports
// whether the event loop dropped the watch meanwhile.
func (w *Watcher) adding(path string, add func()) (gone bool) {
	w.cover.hang.adding, w.cover.hang.gone = path, false
	w.withoutLock(add)
	w.cover.hang.adding = ""
	return w.cover.hang.gone
}

// removeWatch removes a watch from fsnotify in a pass, without w.mu, which
// the caller holds.
func (w *Watcher) removeWatch(path string) {
	if fsw := w.watcher; fsw != nil {
		w.withoutLock(func() { _ = fsw.Remove(path) })
	}
}

// noteGone records, with w.mu held, that fsnotify dropped the watch of path.
func (w *Watcher) noteGone(path string) {
	if path == w.cover.hang.adding {
		w.cover.hang.gone = true
	}
}

// noteAllGone records, with w.mu held, that any watch can be dead.
func (w *Watcher) noteAllGone() {
	if path := w.cover.hang.adding; path != "" {
		w.cover.hang.gone = true
		w.markStale(path)
	}
}

// markStale leaves the removal of a watch to the next pass, with w.mu held.
func (w *Watcher) markStale(path string) {
	if w.cover.hang.stale == nil {
		w.cover.hang.stale = make(map[string]struct{})
	}
	w.cover.hang.stale[path] = struct{}{}
}

// removeStaleWatches removes the stale watches at the start of a pass, with
// w.mu held. A directory that an earlier pass watched again since then loses
// that watch too, and this pass adds it back.
func (w *Watcher) removeStaleWatches() {
	for path := range w.cover.hang.stale {
		delete(w.cover.hang.stale, path)
		w.removeWatch(path)
		if _, ok := w.watched[path]; ok {
			delete(w.watched, path)
			delete(w.cover.dirs, path)
			w.cover.gen++
		}
	}
}

// deepestFirst orders the directories to watch, so a hang on a directory
// near the root of the file system, such as the home directory on macOS,
// leaves the directories below it watched.
func deepestFirst(dirs map[string]struct{}) []string {
	out := make([]string, 0, len(dirs))
	for dir := range dirs {
		out = append(out, dir)
	}
	depth := func(dir string) int { return strings.Count(dir, string(os.PathSeparator)) }
	slices.SortFunc(out, func(a, b string) int { return cmp.Compare(depth(b), depth(a)) })
	return out
}

// closeFsnotify closes fsw after the pass that runs, if any, and waits for
// that as Sync waits for a pass. w.closed is set, so no later pass adds a
// watch.
func (w *Watcher) closeFsnotify(fsw *fsnotify.Watcher) {
	w.mu.Lock()
	w.cover.hang.closing = fsw
	w.mu.Unlock()
	w.cover.hang.passes.Run(context.Background(), w.clock, w.finishClose, nil)
}

// finishClose closes fsnotify when Close asked for it. Every pass ends with
// it.
func (w *Watcher) finishClose() {
	w.mu.Lock()
	fsw := w.cover.hang.closing
	w.cover.hang.closing = nil
	w.mu.Unlock()
	if fsw != nil {
		_ = fsw.Close()
	}
}

// builtinScanRoots returns the canonical built-in scan roots. It resolves
// symlinks, so it must not run with m.mu held.
func (m *Manager) builtinScanRoots() []ScanRoot {
	// The user-level Cursor skills root joins the built-ins only while the
	// server advertises fork-cursor-skills (fork_cursor_skills.go), so the
	// resolver's first-valid-wins deduplication sees it before the working
	// directory, like every other built-in root.
	paths := append(defaultBuiltinRoots(), cursorSkillsBuiltinRoots(m.cursorSkillsAdvertised.Load)...)
	out := make([]ScanRoot, 0, len(paths))
	for _, path := range paths {
		stallForTest("canonicalize", path)
		if canonical, err := resolveCanonicalPath(m.envInfo.HomeDir, path); err == nil {
			out = append(out, ScanRoot{Path: canonical})
		}
	}
	return out
}

// scanRoots returns the current scan roots.
func (m *Manager) scanRoots() []ScanRoot {
	builtin := m.builtinScanRoots()
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.scanRootsLocked(builtin)
}

// runDetached runs one piece of work of Run, and returns early when ctx ends
// or the Manager closes.
func (m *Manager) runDetached(ctx context.Context, work func(context.Context)) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-m.closedCh:
			cancel()
		case <-ctx.Done():
		}
	}()
	_, _ = forkhang.Do(ctx, m.clock, &m.runWork, func(ctx context.Context) (struct{}, error) {
		work(ctx)
		return struct{}{}, nil
	})
}

// resyncDetached is Resync for the push loop.
func (m *Manager) resyncDetached(ctx context.Context) (Snapshot, error) {
	return forkhang.Do(ctx, m.clock, &m.pushWork, m.Resync)
}

// statDir is os.Stat for the identity of a directory. On Windows, FileInfo
// opens the file for its identity when os.SameFile first asks, which can be
// under a lock, so statDir asks right away.
func statDir(path string) (os.FileInfo, error) {
	stallForTest("stat", path)
	info, err := os.Stat(path)
	if err == nil {
		_ = os.SameFile(info, info)
	}
	return info, err
}

// stalls maps a call and its path to a func that a test runs before the
// call, so the call hangs for as long as the test wants. It is empty in
// production.
var stalls sync.Map

type stallKey struct{ call, path string }

func stallForTest(call, path string) {
	if stall, ok := stalls.Load(stallKey{call: call, path: path}); ok {
		if f, ok := stall.(func()); ok {
			f()
		}
	}
}
