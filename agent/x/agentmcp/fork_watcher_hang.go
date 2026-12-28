package agentmcp

// This file is fork code: it keeps an fsnotify Add that never returns, such
// as one that waits for a macOS privacy prompt, from stopping the reloads
// and the close of the Manager. The configWatcher holds its lock while it
// adds a watch. The agentcontext push loop reconnects the MCP servers on
// every new coderd connection, so a caller that waited for that lock would
// also stop the agent from connecting again (#923).

import "github.com/coder/coder/v2/agent/forkhang"

// syncWatcher syncs w to paths and the current pack files. It waits for a
// bounded time, and not at all while an earlier Sync is overdue. A reload
// without the watch still reads the files. After an overdue Sync returned, a
// reload picks up what changed before the watch existed.
func (m *Manager) syncWatcher(w *configWatcher, paths []string) {
	m.watcherSyncs.Run(m.ctx, m.clock, func() {
		w.Sync(m.withPackFiles(paths))
	}, func() { go m.handleWatchedConfigChange() })
}

// closeWatcher closes w. A Sync that hangs keeps the lock Close needs, so
// closeWatcher waits for a bounded time and leaves the rest to the
// goroutine.
func (m *Manager) closeWatcher(w *configWatcher) {
	forkhang.Wait(m.clock, func() { _ = w.Close() })
}
