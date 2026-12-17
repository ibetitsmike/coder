package dbpurge

// This file is fork code: it purges the rows of fork tables. purgeTick calls
// purgeForkInTx once, so fork tables never add code to dbpurge.go.

import (
	"context"

	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/forkdb"
)

// forkPurgeBatchSize bounds how many rows of one fork table one tick
// deletes.
const forkPurgeBatchSize = 1000

// forkWorkflowPurgeBatchSize bounds the workflow runs one tick deletes. It
// is smaller than forkPurgeBatchSize because a run cascades to up to 50
// steps with values of up to 256 KiB, and a slow delete would roll back the
// whole purge transaction.
const forkWorkflowPurgeBatchSize = 100

// chatUserNotificationsBatchSize bounds how many old notify_user records one
// tick deletes.
const chatUserNotificationsBatchSize = 1000

// chatStagedFilesBatchSize bounds the staged files one tick deletes. A file
// cascades to up to 100 MiB of chunks, so the batch is small.
const chatStagedFilesBatchSize = 20

// chatStagedFileIdleSeconds is how long an upload may go without a chunk
// before the purge deletes it as interrupted.
const chatStagedFileIdleSeconds = 15 * 60

// purgeForkInTx MUST BE CALLED WITH A TRANSACTION. It returns how many
// chat secret answers it purged. It also deletes the wake-up run counts older
// than 7 days, expired plugin link codes, the closed wake-ups and ended
// workflow runs older than 30 days, and the notify_user records older than a
// day, except those of tool calls, which stay until their chat is deleted.
// It deletes staged chat files past their retention and interrupted uploads
// whether or not the fork-staged-attachments experiment is on, so turning
// the experiment off does not keep their bytes.
func (i *instance) purgeForkInTx(ctx context.Context, tx database.Store) (int64, error) {
	ftx, err := forkdb.From(tx)
	if err != nil {
		// Only the mock stores of upstream's purge tests lack fork queries.
		// Reads of secret answers apply the TTL too, so a skipped purge
		// leaves no answer usable past it.
		i.logger.Warn(ctx, "skip fork purge", slog.Error(err))
		return 0, nil
	}
	purged, err := ftx.DeleteOldChatSecretAnswers(ctx, forkPurgeBatchSize)
	if err != nil {
		return 0, xerrors.Errorf("failed to delete old chat secret answers: %w", err)
	}
	for _, purge := range []struct {
		name string
		run  func(context.Context) (int64, error)
	}{
		{"chat wake-up run counts", ftx.DeleteOldChatWakeupRunCounts},
		{"plugin link codes", func(ctx context.Context) (int64, error) {
			return ftx.DeleteExpiredPluginLinkCodes(ctx, forkPurgeBatchSize)
		}},
		{"chat wake-ups", func(ctx context.Context) (int64, error) {
			return ftx.DeleteOldChatWakeups(ctx, forkPurgeBatchSize)
		}},
		{"workflow runs", func(ctx context.Context) (int64, error) {
			return ftx.DeleteOldWorkflowRuns(ctx, forkWorkflowPurgeBatchSize)
		}},
		{"chat user notifications", func(ctx context.Context) (int64, error) {
			return ftx.DeleteOldChatUserNotifications(ctx, chatUserNotificationsBatchSize)
		}},
		{"chat staged files", func(ctx context.Context) (int64, error) {
			return ftx.DeleteExpiredChatStagedFiles(ctx, forkdb.DeleteExpiredChatStagedFilesParams{
				IdleSeconds: chatStagedFileIdleSeconds,
				LimitCount:  chatStagedFilesBatchSize,
			})
		}},
		{"chat staged file uploads", func(ctx context.Context) (int64, error) {
			return ftx.DeleteOldChatStagedFileUploads(ctx, chatStagedFilesBatchSize)
		}},
	} {
		count, err := purge.run(ctx)
		if err != nil {
			return 0, xerrors.Errorf("failed to delete old %s: %w", purge.name, err)
		}
		if count > 0 {
			i.logger.Debug(ctx, "purged old "+purge.name, slog.F("count", count))
		}
	}
	return purged, nil
}
