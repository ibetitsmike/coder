package agentcontext

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/fsnotify/fsnotify"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/quartz"
)

// DefaultWatchDebounce coalesces editor-style multi-event writes
// (truncate plus rename plus chmod) into a single re-resolve.
// Mirrors the debounce window the existing MCP config watcher
// uses so behavior is consistent across the agent.
const DefaultWatchDebounce = 250 * time.Millisecond

// WatcherOptions parameterizes the watcher.
type WatcherOptions struct {
	Logger   slog.Logger
	Clock    quartz.Clock
	Debounce time.Duration
	// OnChange runs at most once per debounce window. The
	// caller must not block; the recommended pattern is a
	// non-blocking send on a re-resolve trigger channel.
	OnChange func()
}

// Watcher is a fixed-location fsnotify wrapper. It watches only
// the directories that can hold recognized resources (each scan
// root plus its skill containers and immediate skill dirs) rather
// than walking the tree, mirroring the resolver's fixed-location
// discovery. Inotify ENOSPC degrades the watcher into a poll-only
// mode that still re-resolves on Sync calls.
type Watcher struct {
	logger   slog.Logger
	clock    quartz.Clock
	debounce time.Duration
	onChange func()

	mu        sync.Mutex
	watcher   *fsnotify.Watcher
	watched   map[string]struct{}
	timer     *quartz.Timer
	degraded  string // non-empty when the watcher dropped events
	closed    bool
	closedCh  chan struct{}
	runDoneCh chan struct{}

	// pack holds the pack paths whose writes are relevant (guarded by
	// mu, see packWatchPaths).
	pack packWatchPaths

	cover watchCoverage // fork: fork_resolve_cache.go
}

// NewWatcher constructs a recursive watcher. The watcher does
// nothing until Sync is called.
func NewWatcher(opts WatcherOptions) (*Watcher, error) {
	if opts.OnChange == nil {
		return nil, xerrors.New("OnChange callback is required")
	}
	debounce := opts.Debounce
	if debounce <= 0 {
		debounce = DefaultWatchDebounce
	}
	clock := opts.Clock
	if clock == nil {
		clock = quartz.NewReal()
	}

	w, err := fsnotify.NewWatcher()
	if err != nil {
		// On Linux, fsnotify.NewWatcher only fails when the
		// inotify subsystem is at the system-wide watch
		// limit. Surface a Watcher in "degraded" mode so the
		// caller can still rely on explicit Sync triggers.
		degraded := &Watcher{
			logger:    opts.Logger,
			clock:     clock,
			debounce:  debounce,
			onChange:  opts.OnChange,
			watched:   make(map[string]struct{}),
			degraded:  "fsnotify init failed: " + err.Error(),
			closedCh:  make(chan struct{}),
			runDoneCh: closedChan(),
		}
		return degraded, nil
	}

	cw := &Watcher{
		logger:    opts.Logger,
		clock:     clock,
		debounce:  debounce,
		onChange:  opts.OnChange,
		watcher:   w,
		watched:   make(map[string]struct{}),
		closedCh:  make(chan struct{}),
		runDoneCh: make(chan struct{}),
	}
	cw.startRun(w) // fork: fork_resolve_cache.go
	return cw, nil
}

// closedChan returns an already-closed channel for the
// degraded-watcher case where there is no run goroutine.
func closedChan() chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}

// Degraded returns a non-empty string when the watcher is
// running with reduced functionality (typically inotify
// ENOSPC). The string is suitable for use as a snapshot-level
// error message.
func (w *Watcher) Degraded() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.degraded
}

// Sync replaces the set of watched directories with the fixed
// locations that can hold recognized resources: each scan root,
// its skill containers, and the immediate skill subdirectories.
// Files are not watched directly; watching the parent directory
// catches creates, renames, removes, and writes that touch any
// recognized basename. Files that are themselves scan roots are
// handled by watching their parent.
//
// Sync is idempotent and safe to call repeatedly. The lock is
// released around the directory scan so concurrent Close,
// schedule, and the run goroutine are not blocked by a slow
// filesystem. Sync waits for its pass only for a bounded time.
func (w *Watcher) Sync(ctx context.Context, roots []ScanRoot) {
	w.runSync(ctx, func() { w.syncPass(ctx, roots) }) // fork: fork_watcher_hang.go
}

// syncPass is one Sync. Passes never overlap. fork: Sync was one function.
func (w *Watcher) syncPass(ctx context.Context, roots []ScanRoot) {
	defer w.revalidateSync(roots, w.watchAdds()) // fork: fork_resolve_cache.go
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	if w.watcher == nil {
		// Degraded mode: no fsnotify, so there is nothing
		// to wire up. Do NOT fire the OnChange callback
		// from here; the Manager's signal handler is the
		// usual OnChange, and the Run loop calls back into
		// Sync when it observes that signal. Firing here
		// would re-arm an endless 250ms scan-and-push loop
		// on hosts where inotify cannot initialize. Manual
		// Resync, AddSource, and RemoveSource still drive
		// re-resolves; auto-updates on file edits simply
		// do not happen until fsnotify recovers.
		w.mu.Unlock()
		return
	}
	w.mu.Unlock()

	// collectDirs touches the filesystem (stat/ReadDir on every
	// scan root and skill container). Compute the desired set
	// outside the mutex so it does not block the run goroutine,
	// Close, or schedule.
	desired, pack, current := w.collectSyncDirs(roots) // fork: fork_resolve_cache.go

	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	w.pack = pack
	w.removeStaleWatches() // fork: fork_watcher_hang.go

	// Remove directories no longer wanted.
	for path := range w.watched {
		if _, ok := desired[path]; ok {
			continue
		}
		w.removeWatch(path) // fork: fork_watcher_hang.go
		delete(w.watched, path)
	}
	// Track whether every Add in this pass succeeded so a
	// recovered ENOSPC clears the degraded marker.
	addedAll := w.beginSync(current) // fork: fork_resolve_cache.go
	// Add directories that are new.
	for _, path := range deepestFirst(desired) { // fork: fork_watcher_hang.go
		if w.closed { // fork: addWatch releases w.mu
			return
		}
		if _, ok := w.watched[path]; ok {
			continue
		}
		if err := w.addWatch(path); err != nil { // fork: fork_resolve_cache.go
			// ENOSPC means the kernel's per-user inotify
			// watch budget is exhausted. Mark the watcher
			// degraded; subsequent Sync calls still fire
			// the change callback so resync still works.
			if errors.Is(err, syscall.ENOSPC) {
				w.degraded = "inotify watch limit exceeded (ENOSPC)"
				addedAll = false
				w.logger.Warn(ctx, "context watcher degraded: inotify watch limit exceeded",
					slog.F("dir", path))
				break
			}
			w.logger.Debug(ctx, "context watcher could not add dir",
				slog.F("dir", path), slog.Error(err))
			continue
		}
		w.watched[path] = struct{}{}
	}
	// Clear a previously-set ENOSPC mark when every Add in this
	// pass succeeded. A user who bumps the kernel's inotify
	// limit and re-syncs now sees a clean snapshot instead of a
	// permanent SnapshotError.
	if addedAll && w.degraded != "" {
		w.degraded = ""
	}
}

// Close stops the watcher and releases all kernel watch slots.
// Close is idempotent.
func (w *Watcher) Close() error {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil
	}
	w.closed = true
	close(w.closedCh)
	timer := w.timer
	watcher := w.watcher
	w.timer = nil
	w.watcher = nil
	w.mu.Unlock()

	if timer != nil {
		timer.Stop()
	}
	if watcher != nil {
		w.closeFsnotify(watcher) // fork: fork_watcher_hang.go
	}
	<-w.runDoneCh
	return nil
}

// run forwards fsnotify events into the debounce timer. It exits
// when Close is called or the underlying watcher is closed.
func (w *Watcher) run(events <-chan fsnotify.Event, errs <-chan error) { // fork: relayed
	defer close(w.runDoneCh)
	for {
		select {
		case <-w.closedCh:
			return
		case ev, ok := <-events: // fork: relayed
			if !ok {
				return
			}
			w.forgetRemovedWatch(ev) // fork: fork_resolve_cache.go
			if !w.eventRelevant(ev) {
				continue
			}
			w.schedule()
		case err, ok := <-errs: // fork: relayed
			if !ok {
				return
			}
			if err != nil {
				w.logger.Debug(context.Background(), "context watcher error", slog.Error(err))
				w.scheduleOnOverflow(err) // fork: fork_resolve_cache.go
			}
		}
	}
}

// eventRelevant filters out events that cannot affect any
// recognized resource. The check is conservative: any event on
// a directory triggers a re-resolve so newly created subtrees
// are picked up.
func (w *Watcher) eventRelevant(ev fsnotify.Event) bool {
	name := filepath.Base(ev.Name)
	if recognizedInstructionFile(name) || name == mcpConfigFileName || name == skillMetaFileName ||
		name == packManifestBaseName || isClaudePluginStateFile(name) || isAgentDefinitionPath(ev.Name) || isRulePath(ev.Name) || w.inPackWatch(ev.Name) {
		return true
	}
	// Directory create/remove flips re-resolve so new subtrees
	// arm watches and removed subtrees stop arming them.
	if ev.Has(fsnotify.Create) || ev.Has(fsnotify.Remove) || ev.Has(fsnotify.Rename) {
		return true
	}
	return false
}

// inPackWatch reports whether path is a pack path whose writes are
// relevant: an agent definition in a pack agent container, or a Claude
// Code user settings file.
func (w *Watcher) inPackWatch(path string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.pack.relevant(path)
}

// schedule arms or resets the debounce timer.
func (w *Watcher) schedule() {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	cb := w.onChange
	w.noteScheduled() // fork: fork_resolve_cache.go
	if w.timer != nil {
		w.timer.Reset(w.debounce)
		w.mu.Unlock()
		return
	}
	w.timer = w.clock.AfterFunc(w.debounce, func() {
		w.mu.Lock()
		w.timer = nil
		w.mu.Unlock()
		cb()
	})
	w.mu.Unlock()
}

// collectDirs returns the set of directories to watch. Discovery
// is fixed-location, mirroring the resolver: for each scan root we
// watch the root directory itself (catching top-level instruction
// and .mcp.json changes), plus every existing skill container and
// its immediate skill subdirectories (catching skill add/remove
// and SKILL.md writes). The watcher never recurses the tree.
func (*Watcher) collectDirs(roots []ScanRoot) (dirs map[string]struct{}, pack packWatchPaths) {
	out := make(map[string]struct{})
	pack = newPackWatchPaths()
	for _, root := range roots {
		if root.Path == "" {
			continue
		}
		info, err := statNoted(root.Path) // fork: fork_resolve_cache.go
		if err != nil {
			// Watch the deepest existing ancestor so the
			// root being created later still fires.
			if ancestor := existingAncestor(root.Path); ancestor != "" {
				out[ancestor] = struct{}{}
			}
			continue
		}
		if !info.IsDir() {
			out[filepath.Dir(root.Path)] = struct{}{}
			continue
		}
		out[root.Path] = struct{}{}
		addAgentWatchDirs(root.Path, out)
		addRuleWatchDirs(root.Path, out)
		addSkillParentWatchDirs(root.Path, out) // fork: fork_resolve_cache.go
		// Watch pack roots and their declared containers so
		// plugin pack changes re-resolve (fork_plugins.go).
		addPackWatchDirs(root.Path, out, pack)
		for _, container := range skillContainersFor(root.Path) {
			out[container] = struct{}{}
			entries, err := readDirNoted(container) // fork: fork_resolve_cache.go
			if err != nil {
				continue
			}
			for _, e := range entries {
				if e.IsDir() {
					out[filepath.Join(container, e.Name())] = struct{}{}
				}
			}
		}
	}
	return out, pack
}

// existingAncestor returns the deepest existing ancestor of
// path, or "" if no ancestor exists (e.g. an entirely missing
// drive on Windows).
func existingAncestor(path string) string {
	cur := filepath.Dir(path)
	for {
		if cur == "" || cur == "." {
			return ""
		}
		info, err := statNoted(cur) // fork: fork_resolve_cache.go
		if err == nil && info.IsDir() {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return ""
		}
		cur = parent
	}
}
