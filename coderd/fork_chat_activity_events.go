package coderd

// This file is fork code: it sends the new activity of chats to the chat
// watch sockets of their owner when the fork-chat-activity experiment is
// enabled.

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/pubsub"
	"github.com/coder/coder/v2/codersdk"
)

const (
	// forkChatActivityWindow is how long the first change of a family waits
	// for more, so that one read serves them all, for every open socket.
	forkChatActivityWindow = 500 * time.Millisecond
	// forkChatActivityBatch caps the chats of one event: Postgres takes less
	// than 8000 bytes in one notification.
	forkChatActivityBatch = 30
)

// forkChatActivityFeed holds the changed chats of each family that waits for
// its read.
type forkChatActivityFeed struct {
	mu      sync.Mutex
	pending map[uuid.UUID][]uuid.UUID
}

// watchForkChatActivity starts a read when event, which a watch socket got,
// can change a value. A root sends a status_change with each change that
// answers or drops its question: a message, a clear and the end of a compaction.
func (api *API) watchForkChatActivity(event codersdk.ChatWatchEvent) {
	switch event.Kind {
	case codersdk.ChatWatchEventKindForkChange:
		if change := event.ForkChange; change != nil && (slices.Contains(change.Facets, codersdk.ChatWatchForkFacetWakeups) ||
			slices.Contains(change.Facets, codersdk.ChatWatchForkFacetQuestions)) {
			api.refreshForkChatActivity(change.RootChatID, change.ChatID)
		}
	case codersdk.ChatWatchEventKindStatusChange, codersdk.ChatWatchEventKindActionRequired,
		codersdk.ChatWatchEventKindCreated, codersdk.ChatWatchEventKindDeleted:
		isChange := event.Chat.ParentChatID != nil || event.Kind == codersdk.ChatWatchEventKindStatusChange
		if isChange && event.Chat.RootChatID != nil {
			api.refreshForkChatActivity(*event.Chat.RootChatID, event.Chat.ID)
		}
	}
}

// refreshForkChatActivity reads the family of chatID after the window and
// publishes the activity of chatID and its ancestors to the owner. root only
// groups the changes. It is best effort: a failed read sends nothing, so
// clients keep their values until the next change or refetch.
func (api *API) refreshForkChatActivity(root, chatID uuid.UUID) {
	if !api.Experiments.Enabled(codersdk.ExperimentForkChatActivity) {
		return
	}
	feed := &api.forkChatActivity
	feed.mu.Lock()
	defer feed.mu.Unlock()
	if feed.pending == nil {
		feed.pending = make(map[uuid.UUID][]uuid.UUID)
	}
	changed, waiting := feed.pending[root]
	if !slices.Contains(changed, chatID) {
		feed.pending[root] = append(changed, chatID)
	}
	if waiting {
		return
	}
	api.Clock.AfterFunc(forkChatActivityWindow, func() {
		// A change from here on starts a read of its own.
		feed.mu.Lock()
		changed := feed.pending[root]
		delete(feed.pending, root)
		feed.mu.Unlock()
		if err := api.publishForkChatActivity(api.ctx, changed); err != nil && api.ctx.Err() == nil {
			api.Logger.Warn(api.ctx, "failed to publish chat activity", slog.F("root_chat_id", root), slog.Error(err))
		}
	}, "coderd", "fork-chat-activity")
}

func (api *API) publishForkChatActivity(ctx context.Context, changed []uuid.UUID) error {
	fdb, err := forkdb.From(api.Database)
	if err != nil {
		return xerrors.Errorf("fork queries: %w", err)
	}
	//nolint:gocritic // The result goes to the owner of every chat in it.
	rows, err := fdb.GetChatFamilyActivity(dbauthz.AsSystemRestricted(ctx), changed[0])
	if err != nil {
		return xerrors.Errorf("read the activity of a chat family: %w", err)
	}
	if len(rows) == 0 {
		return nil // The chat was deleted.
	}
	family := make([]*codersdk.Chat, len(rows))
	waits := make([]forkdb.GetChatActivityByChatIDsRow, len(rows))
	byID := make(map[uuid.UUID]*codersdk.Chat, len(rows))
	for i, row := range rows {
		// A root has the nil UUID as its parent here, which byID does not hold.
		chat := &codersdk.Chat{ID: row.ChatID, ParentChatID: &row.ParentChatID.UUID, Status: codersdk.ChatStatus(row.Status), Archived: row.Archived}
		family[i], byID[row.ChatID] = chat, chat
		waits[i] = forkdb.GetChatActivityByChatIDsRow{
			ChatID: row.ChatID, BackgroundCommands: row.BackgroundCommands,
			WaitsForEvents: row.WaitsForEvents, AsksQuestion: row.AsksQuestion,
		}
	}
	setForkChatActivity(family, waits)

	var updates []codersdk.ForkChatActivityUpdate
	for _, id := range changed {
		// Deleting a chat from byID ends the walk at an ancestor that an
		// earlier chat already added.
		for chat := byID[id]; chat != nil; chat = byID[*chat.ParentChatID] {
			updates = append(updates, codersdk.ForkChatActivityUpdate{ChatID: chat.ID, Activity: *chat.ForkActivity})
			delete(byID, chat.ID)
		}
	}
	for batch := range slices.Chunk(updates, forkChatActivityBatch) {
		payload, err := json.Marshal(codersdk.ChatWatchEvent{
			Kind: codersdk.ChatWatchEventKindForkChange,
			ForkChange: &codersdk.ChatWatchForkChange{
				ChatID: changed[0], RootChatID: rows[0].ChatID,
				Facets:   []codersdk.ChatWatchForkFacet{codersdk.ChatWatchForkFacetActivity},
				Activity: batch, ActivityReadAt: &rows[0].ReadAt,
			},
		})
		if err != nil {
			return xerrors.Errorf("encode chat activity: %w", err)
		}
		if err := api.Pubsub.Publish(pubsub.ChatWatchEventChannel(rows[0].OwnerID), payload); err != nil {
			return xerrors.Errorf("publish chat activity: %w", err)
		}
	}
	return nil
}
