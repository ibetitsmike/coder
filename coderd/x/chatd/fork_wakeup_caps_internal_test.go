package chatd

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/notifications"
	"github.com/coder/coder/v2/coderd/notifications/notificationstest"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
	"github.com/coder/quartz"
	"github.com/coder/serpent"
)

func TestWakeupCaps(t *testing.T) {
	t.Parallel()
	now := wakeupTestSlot.Add(time.Second)
	recent := wakeupTestSlot.Add(-time.Hour)
	old := now.Add(-wakeupCapWindow - time.Minute)
	cost := func(micros int64) sql.NullInt64 { return sql.NullInt64{Int64: micros, Valid: true} }

	for _, tc := range []struct {
		name string
		seed func(t *testing.T, f *workerTestFixture, chat database.Chat, wakeup forkdb.ChatWakeup)
		// caps, when set, are the caps that the organization stores.
		caps *forkdb.UpsertChatOrganizationWakeupCapsParams
		// wantReason is the pause reason, or "" when the wake-up delivers.
		wantReason string
		// wantText is the pause text, when it differs from the default.
		wantText string
	}{
		{
			name: "ChatRunsAtCap",
			seed: func(t *testing.T, f *workerTestFixture, _ database.Chat, wakeup forkdb.ChatWakeup) {
				f.seedDeliveredRuns(t, wakeup, maxChatWakeupRunsPerDay, recent)
			},
			wantReason: wakeupReasonDailyRunCap,
		},
		{
			name: "ChatRunsBelowCap",
			seed: func(t *testing.T, f *workerTestFixture, _ database.Chat, wakeup forkdb.ChatWakeup) {
				f.seedDeliveredRuns(t, wakeup, maxChatWakeupRunsPerDay-1, recent)
				f.seedDeliveredRuns(t, wakeup, 5, old)
			},
		},
		{
			name: "OrganizationRunsAtCap",
			seed: func(t *testing.T, f *workerTestFixture, _ database.Chat, _ forkdb.ChatWakeup) {
				f.seedDeliveredRuns(t, f.insertDoneWakeup(t, f.createWakeupChat(t)), maxOrganizationWakeupRunsPerDay, recent)
			},
			wantReason: wakeupReasonOrgDailyRunCap,
		},
		{
			name: "ChatSpendAtCap",
			seed: func(t *testing.T, f *workerTestFixture, chat database.Chat, _ forkdb.ChatWakeup) {
				f.insertCostMessage(t, chat, cost(maxChatWakeupSpendMicrosPerDay), recent)
			},
			wantReason: wakeupReasonDailySpendCap,
		},
		{
			name: "ChatSpendBelowCap",
			seed: func(t *testing.T, f *workerTestFixture, chat database.Chat, _ forkdb.ChatWakeup) {
				f.insertCostMessage(t, chat, cost(maxChatWakeupSpendMicrosPerDay-1), recent)
				f.insertCostMessage(t, chat, sql.NullInt64{}, recent)
				f.insertCostMessage(t, chat, cost(maxChatWakeupSpendMicrosPerDay), old)
			},
		},
		{
			name: "OrganizationSpendAtCap",
			seed: func(t *testing.T, f *workerTestFixture, _ database.Chat, _ forkdb.ChatWakeup) {
				other := f.createWakeupChat(t)
				f.seedDeliveredRuns(t, f.insertDoneWakeup(t, other), 1, recent)
				f.insertCostMessage(t, other, cost(maxOrganizationWakeupSpendMicrosPerDay), recent)
			},
			wantReason: wakeupReasonOrgDailySpendCap,
		},
		{
			name: "OrganizationSpendOfChatsWithoutRecentRunsIgnored",
			seed: func(t *testing.T, f *workerTestFixture, _ database.Chat, _ forkdb.ChatWakeup) {
				other := f.createWakeupChat(t)
				f.seedDeliveredRuns(t, f.insertDoneWakeup(t, other), 1, old)
				f.insertCostMessage(t, other, cost(maxOrganizationWakeupSpendMicrosPerDay), recent)
			},
		},
		{
			name: "OrganizationSpendOfHumanChatsIgnored",
			seed: func(t *testing.T, f *workerTestFixture, _ database.Chat, _ forkdb.ChatWakeup) {
				f.insertCostMessage(t, f.createWakeupChat(t), cost(maxOrganizationWakeupSpendMicrosPerDay), recent)
			},
		},
		{
			name: "OrganizationLowersChatRuns",
			caps: &forkdb.UpsertChatOrganizationWakeupCapsParams{MaxChatRunsPerDay: sql.NullInt32{Int32: 2, Valid: true}},
			seed: func(t *testing.T, f *workerTestFixture, _ database.Chat, wakeup forkdb.ChatWakeup) {
				f.seedDeliveredRuns(t, wakeup, 2, recent)
			},
			wantReason: wakeupReasonDailyRunCap,
			wantText:   "it reached the daily limit of 2 runs",
		},
		{
			name: "OrganizationRaisesChatRuns",
			caps: &forkdb.UpsertChatOrganizationWakeupCapsParams{MaxChatRunsPerDay: sql.NullInt32{Int32: maxChatWakeupRunsPerDay + 1, Valid: true}},
			seed: func(t *testing.T, f *workerTestFixture, _ database.Chat, wakeup forkdb.ChatWakeup) {
				f.seedDeliveredRuns(t, wakeup, maxChatWakeupRunsPerDay, recent)
			},
		},
		{
			name: "OrganizationLowersOrganizationRuns",
			caps: &forkdb.UpsertChatOrganizationWakeupCapsParams{MaxOrganizationRunsPerDay: sql.NullInt32{Int32: 3, Valid: true}},
			seed: func(t *testing.T, f *workerTestFixture, _ database.Chat, _ forkdb.ChatWakeup) {
				f.seedDeliveredRuns(t, f.insertDoneWakeup(t, f.createWakeupChat(t)), 3, recent)
			},
			wantReason: wakeupReasonOrgDailyRunCap,
			wantText:   "the organization reached its daily limit of 3 wake-up runs",
		},
		{
			name: "OrganizationLowersChatSpend",
			caps: &forkdb.UpsertChatOrganizationWakeupCapsParams{MaxChatSpendMicrosPerDay: cost(1_500_000)},
			seed: func(t *testing.T, f *workerTestFixture, chat database.Chat, _ forkdb.ChatWakeup) {
				f.insertCostMessage(t, chat, cost(1_500_000), recent)
			},
			wantReason: wakeupReasonDailySpendCap,
			wantText:   "the chat reached its daily spend limit of $1.50",
		},
		{
			name: "OrganizationLowersOrganizationSpend",
			caps: &forkdb.UpsertChatOrganizationWakeupCapsParams{MaxOrganizationSpendMicrosPerDay: cost(5_000_000)},
			seed: func(t *testing.T, f *workerTestFixture, _ database.Chat, _ forkdb.ChatWakeup) {
				other := f.createWakeupChat(t)
				f.seedDeliveredRuns(t, f.insertDoneWakeup(t, other), 1, recent)
				f.insertCostMessage(t, other, cost(5_000_000), recent)
			},
			wantReason: wakeupReasonOrgDailySpendCap,
			wantText:   "the organization reached its daily wake-up spend limit of $5",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newWorkerTestFixture(t)
			ctx := testutil.Context(t, testutil.WaitLong)
			chat := f.createWakeupChat(t)
			if tc.caps != nil {
				fdb, err := forkdb.From(f.db)
				require.NoError(t, err)
				tc.caps.OrganizationID = f.org.ID
				_, err = fdb.UpsertChatOrganizationWakeupCaps(ctx, *tc.caps)
				require.NoError(t, err)
			}
			wakeup := f.insertWakeup(t, chat, forkdb.InsertChatWakeupParams{
				Kind:            forkdb.ChatWakeupKindInterval,
				IntervalSeconds: sql.NullInt32{Int32: 60, Valid: true},
			})
			tc.seed(t, f, chat, wakeup)
			runsBefore := len(f.wakeupRunStatuses(t, wakeup.ID))
			worker := f.newArchiveWorker(t, nil, nil, nil)
			enqueuer := useFakeEnqueuer(worker)

			worker.wakeupOnce(ctx, now)
			got := f.wakeup(t, wakeup.ID)
			sent := enqueuer.Sent(notificationstest.WithTemplateID(notifications.TemplateCustomNotification))
			if tc.wantReason == "" {
				require.Equal(t, 1, f.countPromptMessages(t, chat, wakeup.Prompt))
				require.Equal(t, forkdb.ChatWakeupStatusActive, got.Status)
				require.Empty(t, sent)
				return
			}
			require.Zero(t, f.countPromptMessages(t, chat, wakeup.Prompt))
			require.Len(t, f.wakeupRunStatuses(t, wakeup.ID), runsBefore, "a capped wake-up records no run")
			require.Equal(t, forkdb.ChatWakeupStatusPaused, got.Status)
			require.Equal(t, tc.wantReason, got.StatusReason.String)
			require.False(t, got.NextRunAt.Valid)
			require.Zero(t, got.RunCount)
			if tc.wantText == "" {
				requireWakeupPausedNotification(t, sent, chat, tc.wantReason)
				return
			}
			require.Len(t, sent, 1)
			require.Equal(t, `A wake-up of chat "`+chat.Title+`" is paused: `+tc.wantText+".", sent[0].Labels["custom_message"])
		})
	}

	// The due list skips busy chats, so the chat turns busy after the list
	// to reach the busy check of the delivery, which comes before the caps.
	t.Run("ChatBusyAfterListAtCapStaysDue", func(t *testing.T) {
		t.Parallel()
		f := newWorkerTestFixture(t)
		//nolint:gocritic // The test lists like the waker.
		ctx := dbauthz.AsChatd(testutil.Context(t, testutil.WaitLong))
		chat := f.createWakeupChat(t)
		wakeup := f.insertWakeup(t, chat, forkdb.InsertChatWakeupParams{
			Kind:            forkdb.ChatWakeupKindInterval,
			IntervalSeconds: sql.NullInt32{Int32: 60, Valid: true},
		})
		f.seedDeliveredRuns(t, wakeup, maxChatWakeupRunsPerDay, recent)
		worker := f.newArchiveWorker(t, nil, nil, nil)
		enqueuer := useFakeEnqueuer(worker)
		fdb, err := forkdb.From(f.db)
		require.NoError(t, err)
		listed, err := fdb.ListDueChatWakeups(ctx, forkdb.ListDueChatWakeupsParams{
			Now:        now,
			LimitCount: 1,
		})
		require.NoError(t, err)
		require.Len(t, listed, 1)
		require.True(t, listed[0].Due)
		forceExecutionState(t, f, chat.ID, database.ChatStatusRunning, false)

		require.ErrorIs(t, worker.server.deliverWakeupSafely(ctx, fdb, listed[0].ChatWakeup, now), errWakeupChatBusy)
		got := f.wakeup(t, wakeup.ID)
		require.Equal(t, forkdb.ChatWakeupStatusActive, got.Status)
		require.True(t, wakeupTestSlot.Equal(got.NextRunAt.Time), "still due: %s", got.NextRunAt.Time)
		require.Empty(t, enqueuer.Sent())
	})

	// The enqueuer dedupes identical payloads per day, so several wake-ups of
	// a capped chat notify its owner once.
	t.Run("WakeupsOfCappedChatNotifyOnce", func(t *testing.T) {
		t.Parallel()
		f := newWorkerTestFixture(t)
		ctx := testutil.Context(t, testutil.WaitLong)
		chat := f.createWakeupChat(t)
		params := forkdb.InsertChatWakeupParams{
			Kind:            forkdb.ChatWakeupKindInterval,
			IntervalSeconds: sql.NullInt32{Int32: 60, Valid: true},
		}
		first := f.insertWakeup(t, chat, params)
		second := f.insertWakeup(t, chat, params)
		f.seedDeliveredRuns(t, first, maxChatWakeupRunsPerDay, recent)
		worker := f.newArchiveWorker(t, nil, nil, nil)
		useStoreEnqueuer(t, f, worker.server, quartz.NewReal())

		worker.wakeupOnce(ctx, now)
		for _, wakeup := range []forkdb.ChatWakeup{first, second} {
			got := f.wakeup(t, wakeup.ID)
			require.Equal(t, forkdb.ChatWakeupStatusPaused, got.Status)
			require.Equal(t, wakeupReasonDailyRunCap, got.StatusReason.String)
		}
		var rows int
		require.NoError(t, f.sqlDB.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM notification_messages WHERE user_id = $1 AND notification_template_id = $2",
			chat.OwnerID, notifications.TemplateCustomNotification).Scan(&rows))
		require.Equal(t, 2, rows, "one notification, stored once per delivery method")
		// The sent notification counts once toward the notify_user limit.
		require.NoError(t, f.sqlDB.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM chat_user_notifications WHERE chat_id = $1", chat.ID).Scan(&rows))
		require.Equal(t, 1, rows)
	})

	// The enqueuer can fail after it queued some deliveries of a
	// notification, so a failed pause notification still counts toward the
	// notify_user limit.
	t.Run("FailedPauseNotificationCounts", func(t *testing.T) {
		t.Parallel()
		f := newWorkerTestFixture(t)
		ctx := testutil.Context(t, testutil.WaitLong)
		chat := f.createWakeupChat(t)
		wakeup := f.insertWakeup(t, chat, forkdb.InsertChatWakeupParams{
			Kind:            forkdb.ChatWakeupKindInterval,
			IntervalSeconds: sql.NullInt32{Int32: 60, Valid: true},
		})
		f.seedDeliveredRuns(t, wakeup, maxChatWakeupRunsPerDay, recent)
		worker := f.newArchiveWorker(t, nil, nil, nil)
		enqueuer := &recordingEnqueuer{failAll: true}
		worker.server.chatWorker.opts.NotificationsEnqueuer = enqueuer

		worker.wakeupOnce(ctx, now)
		got := f.wakeup(t, wakeup.ID)
		require.Equal(t, forkdb.ChatWakeupStatusPaused, got.Status)
		require.Equal(t, []uuid.UUID{chat.OwnerID}, enqueuer.enqueuedOwners())
		var rows int
		require.NoError(t, f.sqlDB.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM chat_user_notifications WHERE chat_id = $1", chat.ID).Scan(&rows))
		require.Equal(t, 1, rows, "the failed send counts once")
	})
}

// requireWakeupPausedNotification asserts that sent is exactly one pause
// notification of chat for reason.
func requireWakeupPausedNotification(t *testing.T, sent []*notificationstest.FakeNotification, chat database.Chat, reason string) {
	t.Helper()
	require.Len(t, sent, 1)
	require.Equal(t, chat.OwnerID, sent[0].UserID)
	require.Equal(t, map[string]string{
		"custom_title":   wakeupPausedNotificationTitle,
		"custom_message": `A wake-up of chat "` + chat.Title + `" is paused: ` + defaultWakeupCaps.pauseText(reason) + ".",
	}, sent[0].Labels)
	require.Equal(t, map[string]any{"chat_id": chat.ID, "reason": reason}, sent[0].Data)
}

// useFakeEnqueuer routes the notifications of the server of worker to a fake
// enqueuer.
func useFakeEnqueuer(worker *chatWorker) *notificationstest.FakeEnqueuer {
	enqueuer := notificationstest.NewFakeEnqueuer()
	worker.server.chatWorker.opts.NotificationsEnqueuer = enqueuer
	return enqueuer
}

// useStoreEnqueuer routes the notifications of server to a real enqueuer that
// stores an email and an inbox message per notification, stamped by clock.
func useStoreEnqueuer(t *testing.T, f *workerTestFixture, server *Server, clock quartz.Clock) {
	t.Helper()
	enqueuer, err := notifications.NewStoreEnqueuer(codersdk.NotificationsConfig{
		Method: serpent.String(database.NotificationMethodSmtp),
		SMTP:   codersdk.NotificationsEmailConfig{Smarthost: serpent.String("localhost:1337")},
		Inbox:  codersdk.NotificationsInboxConfig{Enabled: serpent.Bool(true)},
	}, f.db, map[string]any{
		"base_url":     func() string { return "http://test.com" },
		"current_year": func() string { return "2026" },
		"logo_url":     func() string { return "https://coder.com/coder-logo-horizontal.png" },
		"app_name":     func() string { return "Coder" },
	}, testutil.Logger(t), clock)
	require.NoError(t, err)
	server.chatWorker.opts.NotificationsEnqueuer = enqueuer
}

// seedDeliveredRuns counts count delivered runs of wakeup in the hour bucket
// of createdAt.
func (f *workerTestFixture) seedDeliveredRuns(t *testing.T, wakeup forkdb.ChatWakeup, count int, createdAt time.Time) {
	t.Helper()
	_, err := f.sqlDB.ExecContext(testutil.Context(t, testutil.WaitShort), `
		INSERT INTO chat_wakeup_run_counts (chat_id, hour, organization_id, runs)
		SELECT w.chat_id, $2, w.organization_id, $3::int
		FROM chat_wakeups w
		WHERE w.id = $1
		ON CONFLICT (chat_id, hour) DO UPDATE SET runs = chat_wakeup_run_counts.runs + EXCLUDED.runs`,
		wakeup.ID, createdAt.UTC().Truncate(time.Hour), count)
	require.NoError(t, err)
}

// insertDoneWakeup inserts a completed wake-up of chat, which makes chat a
// wake-up chat of its organization without ever being due.
func (f *workerTestFixture) insertDoneWakeup(t *testing.T, chat database.Chat) forkdb.ChatWakeup {
	t.Helper()
	wakeup := f.insertWakeup(t, chat, forkdb.InsertChatWakeupParams{Kind: forkdb.ChatWakeupKindDelay})
	_, err := f.sqlDB.ExecContext(testutil.Context(t, testutil.WaitShort),
		"UPDATE chat_wakeups SET status = 'completed', next_run_at = NULL WHERE id = $1", wakeup.ID)
	require.NoError(t, err)
	return wakeup
}

// insertCostMessage inserts an assistant message of chat that cost
// costMicros at createdAt.
func (f *workerTestFixture) insertCostMessage(t *testing.T, chat database.Chat, costMicros sql.NullInt64, createdAt time.Time) {
	t.Helper()
	msg := dbgen.ChatMessage(t, f.db, database.ChatMessage{ChatID: chat.ID, Role: database.ChatMessageRoleAssistant})
	_, err := f.sqlDB.ExecContext(testutil.Context(t, testutil.WaitShort),
		"UPDATE chat_messages SET total_cost_micros = $1, created_at = $2 WHERE id = $3", costMicros, createdAt, msg.ID)
	require.NoError(t, err)
}

func TestCappedWakeupResume(t *testing.T) {
	t.Parallel()
	now := wakeupTestSlot.Add(time.Second)
	recent := wakeupTestSlot.Add(-time.Hour)
	// The run window at later starts after the hour bucket of recent.
	later := now.Add(wakeupCapWindow + time.Hour)

	// pauseAtCap fills the daily run cap of chat and lets the waker pause a
	// due wake-up of chat with arg.
	pauseAtCap := func(t *testing.T, f *workerTestFixture, worker *chatWorker, chat database.Chat, arg forkdb.InsertChatWakeupParams) forkdb.ChatWakeup {
		t.Helper()
		wakeup := f.insertWakeup(t, chat, arg)
		f.seedDeliveredRuns(t, wakeup, maxChatWakeupRunsPerDay, recent)
		worker.wakeupOnce(testutil.Context(t, testutil.WaitLong), now)
		got := f.wakeup(t, wakeup.ID)
		require.Equal(t, forkdb.ChatWakeupStatusPaused, got.Status)
		require.Equal(t, wakeupReasonDailyRunCap, got.StatusReason.String)
		require.False(t, got.NextRunAt.Valid)
		return got
	}

	t.Run("ResumesOnceTheCapWindowPasses", func(t *testing.T) {
		t.Parallel()
		f := newWorkerTestFixture(t)
		ctx := chatdTestContext(t)
		fdb, err := forkdb.From(f.db)
		require.NoError(t, err)
		chat := f.createWakeupChat(t)
		worker := f.newArchiveWorker(t, nil, nil, nil)
		useFakeEnqueuer(worker)
		wakeup := pauseAtCap(t, f, worker, chat, forkdb.InsertChatWakeupParams{Kind: forkdb.ChatWakeupKindDelay})

		// An hour later the runs still fill the window.
		require.NoError(t, worker.server.resumeCappedWakeups(ctx, fdb, now.Add(time.Hour)))
		require.Equal(t, forkdb.ChatWakeupStatusPaused, f.wakeup(t, wakeup.ID).Status)

		require.NoError(t, worker.server.resumeCappedWakeups(ctx, fdb, later))
		got := f.wakeup(t, wakeup.ID)
		require.Equal(t, forkdb.ChatWakeupStatusActive, got.Status)
		require.False(t, got.StatusReason.Valid)
		require.True(t, later.Equal(got.NextRunAt.Time), "a delay runs at once: %s", got.NextRunAt.Time)

		worker.wakeupOnce(ctx, later)
		require.Equal(t, 1, f.countPromptMessages(t, chat, wakeup.Prompt))
		got = f.wakeup(t, wakeup.ID)
		require.Equal(t, forkdb.ChatWakeupStatusCompleted, got.Status)
		require.Equal(t, "done", got.StatusReason.String)
	})

	// A pause older than the stale limit is stale: the pause predates every
	// run the caps can still count, so the resumer completes the wake-up
	// instead of delivering its prompt weeks late. The stale limit is two
	// cap windows, so a pause under it still resumes once the cap makes
	// room, however late the hour buckets free it.
	t.Run("StaleDelayCompletes", func(t *testing.T) {
		t.Parallel()
		f := newWorkerTestFixture(t)
		ctx := chatdTestContext(t)
		fdb, err := forkdb.From(f.db)
		require.NoError(t, err)
		chat := f.createWakeupChat(t)
		worker := f.newArchiveWorker(t, nil, nil, nil)
		useFakeEnqueuer(worker)
		wakeup := pauseAtCap(t, f, worker, chat, forkdb.InsertChatWakeupParams{Kind: forkdb.ChatWakeupKindDelay})

		// Just under the stale limit the cap has room at later, so the
		// wake-up still resumes.
		nearStale := now.Add(staleCappedWakeupAge - time.Minute)
		require.NoError(t, worker.server.resumeCappedWakeups(ctx, fdb, nearStale))
		got := f.wakeup(t, wakeup.ID)
		require.Equal(t, forkdb.ChatWakeupStatusActive, got.Status)
		require.False(t, got.StatusReason.Valid)
		require.True(t, nearStale.Equal(got.NextRunAt.Time), "a delay runs at once: %s", got.NextRunAt.Time)

		// Past the stale limit it completes as stale, even though the cap
		// still has room.
		_, err = fdb.UpdateChatWakeupStatus(ctx, forkdb.UpdateChatWakeupStatusParams{
			ID:           wakeup.ID,
			Status:       forkdb.ChatWakeupStatusPaused,
			StatusReason: sql.NullString{String: wakeupReasonDailyRunCap, Valid: true},
			NextRunAt:    sql.NullTime{},
			UpdatedAt:    wakeup.UpdatedAt,
		})
		require.NoError(t, err)
		require.NoError(t, worker.server.resumeCappedWakeups(ctx, fdb, now.Add(staleCappedWakeupAge+time.Hour)))
		got = f.wakeup(t, wakeup.ID)
		require.Equal(t, forkdb.ChatWakeupStatusCompleted, got.Status)
		require.Equal(t, "stale", got.StatusReason.String)
		require.False(t, got.NextRunAt.Valid)
		require.Zero(t, f.countPromptMessages(t, chat, wakeup.Prompt))
		require.Empty(t, f.wakeupRunStatuses(t, wakeup.ID))
	})

	// An interval wake-up whose pause went stale completes without a run,
	// so it never starts a fresh series.
	t.Run("StaleIntervalCompletes", func(t *testing.T) {
		t.Parallel()
		f := newWorkerTestFixture(t)
		ctx := chatdTestContext(t)
		fdb, err := forkdb.From(f.db)
		require.NoError(t, err)
		chat := f.createWakeupChat(t)
		worker := f.newArchiveWorker(t, nil, nil, nil)
		useFakeEnqueuer(worker)
		wakeup := pauseAtCap(t, f, worker, chat, forkdb.InsertChatWakeupParams{
			Kind:            forkdb.ChatWakeupKindInterval,
			IntervalSeconds: sql.NullInt32{Int32: 900, Valid: true},
			MaxRuns:         sql.NullInt32{Int32: 8, Valid: true},
		})
		require.Zero(t, wakeup.RunCount)

		require.NoError(t, worker.server.resumeCappedWakeups(ctx, fdb, now.Add(staleCappedWakeupAge+time.Hour)))
		got := f.wakeup(t, wakeup.ID)
		require.Equal(t, forkdb.ChatWakeupStatusCompleted, got.Status)
		require.Equal(t, "stale", got.StatusReason.String)
		require.False(t, got.NextRunAt.Valid)
		require.Zero(t, got.RunCount)
		require.Zero(t, f.countPromptMessages(t, chat, wakeup.Prompt))
		require.Empty(t, f.wakeupRunStatuses(t, wakeup.ID))
	})

	t.Run("ExpiredCompletesWhileCapped", func(t *testing.T) {
		t.Parallel()
		f := newWorkerTestFixture(t)
		ctx := chatdTestContext(t)
		fdb, err := forkdb.From(f.db)
		require.NoError(t, err)
		chat := f.createWakeupChat(t)
		worker := f.newArchiveWorker(t, nil, nil, nil)
		useFakeEnqueuer(worker)
		expiresAt := now.Add(time.Hour)
		wakeup := pauseAtCap(t, f, worker, chat, forkdb.InsertChatWakeupParams{
			Kind:      forkdb.ChatWakeupKindDelay,
			ExpiresAt: sql.NullTime{Time: expiresAt, Valid: true},
		})

		require.NoError(t, worker.server.resumeCappedWakeups(ctx, fdb, expiresAt.Add(-time.Minute)))
		require.Equal(t, forkdb.ChatWakeupStatusPaused, f.wakeup(t, wakeup.ID).Status)

		// The runs still fill the window at the expiry.
		require.NoError(t, worker.server.resumeCappedWakeups(ctx, fdb, expiresAt))
		got := f.wakeup(t, wakeup.ID)
		require.Equal(t, forkdb.ChatWakeupStatusCompleted, got.Status)
		require.Equal(t, "expired", got.StatusReason.String)
		require.False(t, got.NextRunAt.Valid)
		require.Zero(t, f.countPromptMessages(t, chat, wakeup.Prompt))
	})

	t.Run("ArchivedChatCanceled", func(t *testing.T) {
		t.Parallel()
		f := newWorkerTestFixture(t)
		ctx := chatdTestContext(t)
		fdb, err := forkdb.From(f.db)
		require.NoError(t, err)
		chat := f.createWakeupChat(t)
		worker := f.newArchiveWorker(t, nil, nil, nil)
		useFakeEnqueuer(worker)
		wakeup := pauseAtCap(t, f, worker, chat, forkdb.InsertChatWakeupParams{Kind: forkdb.ChatWakeupKindDelay})
		_, err = f.sqlDB.ExecContext(ctx, "UPDATE chats SET archived = true WHERE id = $1", chat.ID)
		require.NoError(t, err)

		require.NoError(t, worker.server.resumeCappedWakeups(ctx, fdb, now.Add(time.Hour)))
		got := f.wakeup(t, wakeup.ID)
		require.Equal(t, forkdb.ChatWakeupStatusCanceled, got.Status)
		require.Equal(t, wakeupReasonArchived, got.StatusReason.String)
	})

	// A wake-up its owner paused stays paused, also when the owner paused it
	// after a cap did.
	t.Run("OwnerPauseStays", func(t *testing.T) {
		t.Parallel()
		f := newWorkerTestFixture(t)
		ctx := chatdTestContext(t)
		fdb, err := forkdb.From(f.db)
		require.NoError(t, err)
		chat := f.createWakeupChat(t)
		worker := f.newArchiveWorker(t, nil, nil, nil)
		useFakeEnqueuer(worker)
		capped := pauseAtCap(t, f, worker, chat, forkdb.InsertChatWakeupParams{Kind: forkdb.ChatWakeupKindDelay})
		before, after, err := worker.server.SetChatWakeupStatus(ctx, chat, capped.ID, forkdb.ChatWakeupStatusPaused)
		require.NoError(t, err)
		require.Equal(t, wakeupReasonDailyRunCap, before.StatusReason.String)
		require.Equal(t, forkdb.ChatWakeupStatusPaused, after.Status)
		require.Equal(t, wakeupReasonPausedByUser, after.StatusReason.String)

		owned := f.insertWakeup(t, chat, forkdb.InsertChatWakeupParams{Kind: forkdb.ChatWakeupKindDelay})
		_, _, err = worker.server.SetChatWakeupStatus(ctx, chat, owned.ID, forkdb.ChatWakeupStatusPaused)
		require.NoError(t, err)

		require.NoError(t, worker.server.resumeCappedWakeups(ctx, fdb, later))
		for _, id := range []uuid.UUID{capped.ID, owned.ID} {
			got := f.wakeup(t, id)
			require.Equal(t, forkdb.ChatWakeupStatusPaused, got.Status)
			require.Equal(t, wakeupReasonPausedByUser, got.StatusReason.String)
		}
	})

	// The loop passes at start and then on every tick.
	t.Run("LoopResumesOnTick", func(t *testing.T) {
		t.Parallel()
		f := newWorkerTestFixture(t)
		ctx := testutil.Context(t, testutil.WaitLong)
		chat := f.createWakeupChat(t)
		worker := f.newArchiveWorker(t, nil, nil, nil)
		useFakeEnqueuer(worker)
		wakeup := pauseAtCap(t, f, worker, chat, forkdb.InsertChatWakeupParams{Kind: forkdb.ChatWakeupKindDelay})

		mClock := quartz.NewMock(t)
		mClock.Set(now)
		nowTrap := mClock.Trap().Now("chatd", "wakeups", "resume")
		defer nowTrap.Close()
		loopCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			worker.server.runCappedWakeupResumer(loopCtx, f.db, mClock)
		}()
		defer func() {
			cancel()
			<-done
		}()

		nowTrap.MustWait(ctx).MustRelease(ctx)
		mClock.Advance(cappedWakeupResumeInterval).MustWait(ctx)
		// The second pass reads the clock only after the first one ended.
		second := nowTrap.MustWait(ctx)
		require.Equal(t, forkdb.ChatWakeupStatusPaused, f.wakeup(t, wakeup.ID).Status, "the first pass finds the chat capped")
		_, err := f.sqlDB.ExecContext(ctx, "DELETE FROM chat_wakeup_run_counts WHERE chat_id = $1", chat.ID)
		require.NoError(t, err)
		second.MustRelease(ctx)

		testutil.Eventually(ctx, t, func(context.Context) bool {
			return f.wakeup(t, wakeup.ID).Status == forkdb.ChatWakeupStatusActive
		}, testutil.IntervalFast)
	})
}
