package chatd

// This file is fork code: it runs the sweep of the nested call journal of
// the Bash CLI in the chat worker of every replica. The sweep ends the open
// calls whose worker or agent was lost when no retry came.

import (
	"context"
	"time"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/x/chatd/forkclijournal"
	"github.com/coder/quartz"
)

const (
	// forkCLIJournalSweepInterval is how often each replica sweeps the
	// journal.
	forkCLIJournalSweepInterval = 30 * time.Second
	// forkCLIJournalSweepLimit is how many calls one sweep ends at most.
	forkCLIJournalSweepLimit = 100
)

// runForkCLIJournalSweep sweeps the journal every interval until ctx ends.
// A call ends once its lease expired more than one lease ago, or more than
// forkclijournal.DefaultRerunGrace ago for a replay safe call that a rerun
// may still claim. Sweep logs the calls it fails to end.
func runForkCLIJournalSweep(ctx context.Context, store database.Store, clock quartz.Clock, logger slog.Logger, interval time.Duration) {
	//nolint:gocritic // The sweep reads the nested calls of every chat.
	ctx = dbauthz.AsChatd(ctx)
	journal := forkclijournal.New(store, clock, forkclijournal.DefaultLease)
	ticker := clock.NewTicker(interval, "chatd", "cli-journal-sweep")
	defer ticker.Stop("chatd", "cli-journal-sweep")
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		// Sweep warns about each call it fails to end, so the summary
		// stays at debug.
		ended, err := journal.Sweep(ctx, logger, forkclijournal.DefaultLease, forkclijournal.DefaultRerunGrace, forkCLIJournalSweepLimit)
		if ended > 0 || err != nil {
			logger.Debug(ctx, "swept nested calls", slog.F("ended", ended), slog.Error(err))
		}
	}
}
