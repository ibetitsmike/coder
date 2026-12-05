package chatd

// This file is fork code: it holds the daily budget caps of the
// fork-chat-wakeups experiment and the notification that tells a chat owner a
// wake-up paused. The wake-up worker checks the caps right before each send.

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/dbtime"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/notifications"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/quartz"
)

// Default daily caps of wake-ups, over the rolling 24 hours before a send. An
// organization can replace each one in chat_organization_wakeup_caps. Runs
// count in hour buckets of chat_wakeup_run_counts, so the run window starts at
// the start of the hour 24 hours back and can hold up to an hour more. Spend
// counts the total_cost_micros of chat messages, which is NULL and counts as
// zero for models without prices.
const (
	wakeupCapWindow = 24 * time.Hour
	// How long the spend of an organization's wake-up chats is reused before
	// the next send reads it again.
	wakeupSpendCacheTTL = time.Minute
	// A 5-minute loop around the clock.
	maxChatWakeupRunsPerDay                = 288
	maxOrganizationWakeupRunsPerDay        = 2880
	maxChatWakeupSpendMicrosPerDay         = 20_000_000
	maxOrganizationWakeupSpendMicrosPerDay = 200_000_000

	wakeupReasonDailyRunCap       = "daily_run_cap"
	wakeupReasonOrgDailyRunCap    = "org_daily_run_cap"
	wakeupReasonDailySpendCap     = "daily_spend_cap"
	wakeupReasonOrgDailySpendCap  = "org_daily_spend_cap"
	wakeupPausedNotificationTitle = "Chat wake-up paused"

	// How often the resumer looks for capped wake-ups that may run again,
	// and how many it reads at a time.
	cappedWakeupResumeInterval = 5 * time.Minute
	cappedWakeupResumeBatch    = 100

	// A paused wake-up goes stale only after this age, measured from
	// updated_at. Two cap windows leave the full window plus the hour
	// bucket that run caps can count up to an hour more of, and the
	// resume passes, for a cap to make room before a pause turns stale.
	staleCappedWakeupAge = 2 * wakeupCapWindow
)

// wakeupCapReasons are the reasons pauseCappedWakeup pauses a wake-up for.
// The resumer resumes only wake-ups paused for one of them.
var wakeupCapReasons = []string{
	wakeupReasonDailyRunCap,
	wakeupReasonOrgDailyRunCap,
	wakeupReasonDailySpendCap,
	wakeupReasonOrgDailySpendCap,
}

// wakeupPauseReasonText explains each reason the worker pauses a wake-up for
// that is not a cap.
var wakeupPauseReasonText = map[string]string{
	"hook_denied":    "a prompt hook denied the wake-up prompt",
	"invalid_cron":   "its cron schedule is invalid",
	"invalid_events": "its events are invalid",
}

// wakeupCaps are the daily wake-up caps in force in an organization.
type wakeupCaps codersdk.ForkWakeupCapValues

var defaultWakeupCaps = wakeupCaps(EffectiveWakeupCaps(forkdb.ChatOrganizationWakeupCap{}))

// EffectiveWakeupCaps returns the default wake-up caps, replaced by each cap
// that row sets.
func EffectiveWakeupCaps(row forkdb.ChatOrganizationWakeupCap) codersdk.ForkWakeupCapValues {
	caps := codersdk.ForkWakeupCapValues{
		MaxChatRunsPerDay:                maxChatWakeupRunsPerDay,
		MaxOrganizationRunsPerDay:        maxOrganizationWakeupRunsPerDay,
		MaxChatSpendMicrosPerDay:         maxChatWakeupSpendMicrosPerDay,
		MaxOrganizationSpendMicrosPerDay: maxOrganizationWakeupSpendMicrosPerDay,
	}
	if row.MaxChatRunsPerDay.Valid {
		caps.MaxChatRunsPerDay = int64(row.MaxChatRunsPerDay.Int32)
	}
	if row.MaxOrganizationRunsPerDay.Valid {
		caps.MaxOrganizationRunsPerDay = int64(row.MaxOrganizationRunsPerDay.Int32)
	}
	if row.MaxChatSpendMicrosPerDay.Valid {
		caps.MaxChatSpendMicrosPerDay = row.MaxChatSpendMicrosPerDay.Int64
	}
	if row.MaxOrganizationSpendMicrosPerDay.Valid {
		caps.MaxOrganizationSpendMicrosPerDay = row.MaxOrganizationSpendMicrosPerDay.Int64
	}
	return caps
}

// organizationWakeupCaps returns the wake-up caps in force in the
// organization.
func organizationWakeupCaps(ctx context.Context, fdb forkdb.Store, organizationID uuid.UUID) (wakeupCaps, error) {
	//nolint:gocritic // Chat owners cannot read organization config, so chatd reads it.
	row, err := fdb.GetChatOrganizationWakeupCaps(dbauthz.AsChatd(ctx), organizationID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return wakeupCaps{}, xerrors.Errorf("get wake-up caps of organization %s: %w", organizationID, err)
	}
	return wakeupCaps(EffectiveWakeupCaps(row)), nil
}

// pauseText explains reason with the caps in force.
func (caps wakeupCaps) pauseText(reason string) string {
	switch reason {
	case wakeupReasonDailyRunCap:
		return fmt.Sprintf("it reached the daily limit of %d runs", caps.MaxChatRunsPerDay)
	case wakeupReasonOrgDailyRunCap:
		return fmt.Sprintf("the organization reached its daily limit of %d wake-up runs", caps.MaxOrganizationRunsPerDay)
	case wakeupReasonDailySpendCap:
		return "the chat reached its daily spend limit of " + formatWakeupSpend(caps.MaxChatSpendMicrosPerDay)
	case wakeupReasonOrgDailySpendCap:
		return "the organization reached its daily wake-up spend limit of " + formatWakeupSpend(caps.MaxOrganizationSpendMicrosPerDay)
	}
	return cmp.Or(wakeupPauseReasonText[reason], reason)
}

// formatWakeupSpend formats micros as dollars, with cents only when the
// amount has them.
func formatWakeupSpend(micros int64) string {
	if micros%1_000_000 == 0 {
		return fmt.Sprintf("$%d", micros/1_000_000)
	}
	return fmt.Sprintf("$%.2f", float64(micros)/1_000_000)
}

// wakeupCapReached returns the reason of the first daily cap that chat or its
// organization reached at now, or "" when a wake-up of chat may run. It checks
// the chat runs, the organization runs, the chat spend and the organization
// spend in that order. The check does not hold the chat lock, so concurrent
// replicas can overshoot the organization caps by a few runs. The organization
// spend comes from a cache that can lag by up to wakeupSpendCacheTTL.
func (p *Server) wakeupCapReached(ctx context.Context, fdb forkdb.Store, chat database.Chat, now time.Time) (string, wakeupCaps, error) {
	caps, err := organizationWakeupCaps(ctx, fdb, chat.OrganizationID)
	if err != nil {
		return "", caps, err
	}
	since := now.Add(-wakeupCapWindow)
	runsSince := since.UTC().Truncate(time.Hour)
	runs, err := fdb.SumChatWakeupRunCountsSince(ctx, forkdb.SumChatWakeupRunCountsSinceParams{
		ChatID:         chat.ID,
		OrganizationID: chat.OrganizationID,
		Since:          runsSince,
	})
	if err != nil {
		return "", caps, xerrors.Errorf("sum wake-up runs: %w", err)
	}
	if runs.ChatRuns >= caps.MaxChatRunsPerDay {
		return wakeupReasonDailyRunCap, caps, nil
	}
	if runs.OrganizationRuns >= caps.MaxOrganizationRunsPerDay {
		return wakeupReasonOrgDailyRunCap, caps, nil
	}
	spend, err := fdb.SumChatCostMicrosSince(ctx, forkdb.SumChatCostMicrosSinceParams{ChatID: chat.ID, Since: since})
	if err != nil {
		return "", caps, xerrors.Errorf("sum chat spend: %w", err)
	}
	if spend >= caps.MaxChatSpendMicrosPerDay {
		return wakeupReasonDailySpendCap, caps, nil
	}
	spend, err = p.forkWakeupSpend.organizationSpend(ctx, fdb, chat.OrganizationID, now, caps.MaxOrganizationSpendMicrosPerDay)
	if err != nil {
		return "", caps, err
	}
	if spend >= caps.MaxOrganizationSpendMicrosPerDay {
		return wakeupReasonOrgDailySpendCap, caps, nil
	}
	return "", caps, nil
}

// wakeupSpendCache holds the wake-up spend of each organization for
// wakeupSpendCacheTTL. Its zero value is ready to use.
type wakeupSpendCache struct {
	mu    sync.Mutex
	spend map[uuid.UUID]cachedWakeupSpend
}

type cachedWakeupSpend struct {
	micros int64
	readAt time.Time
}

// organizationSpend returns the spend over the cap window before now of the
// chats of the organization that had a delivered wake-up run in that window.
// It reads the database again when the cached value is wakeupSpendCacheTTL
// old, was read after now, or reached limit, so a pause never rests on a
// cached value.
func (c *wakeupSpendCache) organizationSpend(ctx context.Context, fdb forkdb.Store, organizationID uuid.UUID, now time.Time, limit int64) (int64, error) {
	c.mu.Lock()
	cached, ok := c.spend[organizationID]
	c.mu.Unlock()
	if ok && cached.micros < limit && !now.Before(cached.readAt) && now.Sub(cached.readAt) < wakeupSpendCacheTTL {
		return cached.micros, nil
	}
	since := now.Add(-wakeupCapWindow)
	micros, err := fdb.SumOrganizationWakeupChatCostMicrosSince(ctx, forkdb.SumOrganizationWakeupChatCostMicrosSinceParams{
		OrganizationID: organizationID,
		RunsSince:      since.UTC().Truncate(time.Hour),
		Since:          since,
	})
	if err != nil {
		return 0, xerrors.Errorf("sum organization wake-up spend: %w", err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.spend == nil {
		c.spend = make(map[uuid.UUID]cachedWakeupSpend)
	}
	c.spend[organizationID] = cachedWakeupSpend{micros: micros, readAt: now}
	return micros, nil
}

// pauseCappedWakeup pauses wakeup when chat or its organization reached a
// daily cap, and reports whether it did. It records no run.
func (p *Server) pauseCappedWakeup(ctx context.Context, fdb forkdb.Store, chat database.Chat, wakeup forkdb.ChatWakeup, now time.Time) (bool, error) {
	reason, caps, err := p.wakeupCapReached(ctx, fdb, chat, now)
	if err != nil || reason == "" {
		return false, err
	}
	return true, p.finishWakeup(ctx, chat, wakeup, now, wakeupFinish{status: forkdb.ChatWakeupStatusPaused, reason: reason, pauseText: caps.pauseText(reason)})
}

// runCappedWakeupResumer runs resumeCappedWakeups at start and then every
// cappedWakeupResumeInterval until ctx ends.
func (p *Server) runCappedWakeupResumer(ctx context.Context, store database.Store, clock quartz.Clock) {
	//nolint:gocritic // The resumer reads the wake-ups of every chat.
	ctx = dbauthz.AsChatd(ctx)
	fdb, err := forkdb.From(store)
	if err != nil {
		p.logger.Warn(ctx, "capped wake-up resumer fork queries unavailable", slogError(err))
		return
	}
	ticker := clock.NewTicker(cappedWakeupResumeInterval, "chatd", "wakeups", "resume")
	defer ticker.Stop("chatd", "wakeups", "resume")
	for {
		err := p.resumeCappedWakeups(ctx, fdb, dbtime.Time(clock.Now("chatd", "wakeups", "resume")).UTC())
		if err != nil && ctx.Err() == nil {
			p.logger.Warn(ctx, "failed to resume capped chat wake-ups", slogError(err))
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// resumeCappedWakeups ends the pause of each wake-up that a daily cap paused
// once it may run again. A wake-up past its expiry completes as expired, a
// wake-up whose pause is older than the stale limit completes as stale, a
// wake-up of an archived chat is canceled, and a wake-up whose chat and
// organization are under every cap at now resumes as a resume by its owner
// would. The others stay paused for a later pass. A wake-up paused by its
// owner or for any other reason is not touched.
func (p *Server) resumeCappedWakeups(ctx context.Context, fdb forkdb.Store, now time.Time) error {
	// A pass records no run, so the cap check of a chat holds for the
	// whole pass.
	capped := make(map[uuid.UUID]bool)
	after := uuid.Nil
	for ctx.Err() == nil {
		wakeups, err := fdb.ListPausedChatWakeupsByReasons(ctx, forkdb.ListPausedChatWakeupsByReasonsParams{
			Reasons:    wakeupCapReasons,
			AfterID:    after,
			LimitCount: cappedWakeupResumeBatch,
		})
		if err != nil {
			return xerrors.Errorf("list capped wake-ups: %w", err)
		}
		for _, wakeup := range wakeups {
			if err := p.resumeCappedWakeup(ctx, fdb, wakeup, now, capped); err != nil {
				p.logger.Warn(ctx, "failed to resume a capped chat wake-up",
					slog.F("wakeup_id", wakeup.ID),
					slog.F("chat_id", wakeup.ChatID),
					slog.Error(err),
				)
			}
		}
		if len(wakeups) < cappedWakeupResumeBatch {
			return nil
		}
		after = wakeups[len(wakeups)-1].ID
	}
	return ctx.Err()
}

// resumeCappedWakeup decides the capped wakeup for resumeCappedWakeups.
// capped caches whether the chat of each wake-up is still capped. It writes
// nothing when the wake-up changed since it was listed.
func (p *Server) resumeCappedWakeup(ctx context.Context, fdb forkdb.Store, wakeup forkdb.ChatWakeup, now time.Time, capped map[uuid.UUID]bool) error {
	var finish wakeupFinish
	switch {
	case wakeup.ExpiresAt.Valid && !wakeup.ExpiresAt.Time.After(now):
		finish = wakeupFinish{status: forkdb.ChatWakeupStatusCompleted, reason: "expired"}
	case now.Sub(wakeup.UpdatedAt) > staleCappedWakeupAge:
		// A pause older than the stale limit predates every run the caps can
		// still count, so the wake-up would only deliver its stale prompt
		// once the caps made room. It completes instead. Two cap windows
		// leave the full window plus the hour bucket for a cap to make room.
		// Nothing writes a paused row while it waits, so updated_at is the
		// time of the pause.
		finish = wakeupFinish{status: forkdb.ChatWakeupStatusCompleted, reason: "stale"}
	default:
		chat, err := p.db.GetChatByID(ctx, wakeup.ChatID)
		if err != nil {
			return xerrors.Errorf("load chat: %w", err)
		}
		if chat.Archived {
			finish = wakeupFinish{status: forkdb.ChatWakeupStatusCanceled, reason: wakeupReasonArchived}
		} else {
			isCapped, ok := capped[chat.ID]
			if !ok {
				reason, _, err := p.wakeupCapReached(ctx, fdb, chat, now)
				if err != nil {
					return err
				}
				isCapped = reason != ""
				capped[chat.ID] = isCapped
			}
			if isCapped {
				return nil
			}
			finish = resumedWakeupRun(wakeup, now)
		}
	}

	var chat database.Chat
	changed := false
	err := forkdb.InTx(p.db, func(tx database.Store, ftx forkdb.Store) error {
		var err error
		chat, err = tx.GetChatByIDForUpdate(ctx, wakeup.ChatID)
		if err != nil {
			return xerrors.Errorf("lock chat: %w", err)
		}
		locked, err := ftx.GetChatWakeupByIDForUpdate(ctx, wakeup.ID)
		if err != nil {
			return xerrors.Errorf("lock wake-up: %w", err)
		}
		if locked.Status != forkdb.ChatWakeupStatusPaused || !locked.UpdatedAt.Equal(wakeup.UpdatedAt) {
			return nil
		}
		_, err = ftx.UpdateChatWakeupStatus(ctx, forkdb.UpdateChatWakeupStatusParams{
			ID:           wakeup.ID,
			Status:       finish.status,
			StatusReason: sql.NullString{String: finish.reason, Valid: finish.reason != ""},
			NextRunAt:    finish.nextRunAt,
			UpdatedAt:    now,
		})
		changed = err == nil
		return err
	}, nil)
	if err != nil || !changed {
		return err
	}
	if finish.status == forkdb.ChatWakeupStatusActive {
		p.forkWaker().poke(chat.ID)
	}
	p.publishForkChange(chat, codersdk.ChatWatchForkFacetWakeups, nil)
	return nil
}

// notifyWakeupPaused tells the chat owner that a wake-up of chat paused for
// reason. The payload has no dedupe bypass, so the enqueuer sends at most one
// notification per chat and reason a day, however many wake-ups pause. A sent
// or failed notification counts toward the notify_user limit of the chat. A
// failure only logs: it must not change the outcome of the wake-up.
func (p *Server) notifyWakeupPaused(ctx context.Context, chat database.Chat, finish wakeupFinish) {
	if p.chatWorker == nil {
		return
	}
	reason := finish.reason
	message := fmt.Sprintf("A wake-up of chat %q is paused: %s.", chat.Title, cmp.Or(finish.pauseText, defaultWakeupCaps.pauseText(reason)))
	//nolint:gocritic // Background wake-up notifications run as the notifier subject.
	notifierCtx := dbauthz.AsNotifier(ctx)
	ids, err := p.chatWorker.opts.NotificationsEnqueuer.EnqueueWithData(
		notifierCtx,
		chat.OwnerID,
		notifications.TemplateCustomNotification,
		map[string]string{
			"custom_title":   wakeupPausedNotificationTitle,
			"custom_message": message,
		},
		map[string]any{
			"chat_id": chat.ID,
			"reason":  reason,
		},
		"chat_wakeups",
	)
	if err != nil {
		p.logger.Warn(ctx, "failed to notify the owner of a paused chat wake-up",
			slog.F("chat_id", chat.ID),
			slog.F("reason", reason),
			slog.Error(err),
		)
	}
	// A deduped or undeliverable notification enqueues nothing and does not
	// count. A failed send may have queued some of its deliveries before the
	// error, so it counts.
	if err == nil && len(ids) == 0 {
		return
	}
	fdb, err := forkdb.From(p.db)
	if err == nil {
		err = fdb.InsertChatUserNotification(notifierCtx, forkdb.InsertChatUserNotificationParams{
			ChatID:    chat.ID,
			CreatedAt: p.clock.Now().UTC(),
		})
	}
	if err != nil {
		p.logger.Warn(ctx, "failed to record the notification of a paused chat wake-up",
			slog.F("chat_id", chat.ID),
			slog.F("reason", reason),
			slog.Error(err),
		)
	}
}
