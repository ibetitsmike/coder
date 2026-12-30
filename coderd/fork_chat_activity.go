package coderd

// This file is fork code: it reports in chat responses what an idle chat
// still waits for when the fork-chat-activity experiment is enabled.

import (
	"context"
	"database/sql"

	"github.com/google/uuid"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database/db2sdk"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/codersdk"
)

// fillForkChatActivity sets ForkActivity on chats and their embedded children
// with one query. It counts only chats that were read with the authorization
// of the requester, so a descendant that the requester may not read changes no
// count. It is best effort: a failed read leaves the field absent.
func (api *API) fillForkChatActivity(ctx context.Context, chats []codersdk.Chat) {
	if !api.Experiments.Enabled(codersdk.ExperimentForkChatActivity) || len(chats) == 0 {
		return
	}
	var family []*codersdk.Chat
	for i := range chats {
		family = append(family, &chats[i])
		for j := range chats[i].Children {
			family = append(family, &chats[i].Children[j])
		}
	}
	if chats[0].ParentChatID != nil {
		// The GET of a child chat embeds no descendants. A list has only roots.
		rows, err := api.forkEmbeddedChildChats(ctx, []uuid.UUID{chats[0].ID}, sql.NullBool{Bool: false, Valid: true})
		if err != nil {
			api.Logger.Error(ctx, "failed to get the descendants of a chat for its activity", slog.Error(err))
			return
		}
		descendants := db2sdk.ChildChatRows(rows, nil)
		for i := range descendants {
			family = append(family, &descendants[i])
		}
	}
	ids := make([]uuid.UUID, len(family))
	for i, chat := range family {
		ids[i] = chat.ID
	}
	fdb, err := forkdb.From(api.Database)
	if err != nil {
		api.Logger.Error(ctx, "fork queries unavailable for chat activity", slog.Error(err))
		return
	}
	//nolint:gocritic // Batch lookup of chats the caller is authorized to read.
	rows, err := fdb.GetChatActivityByChatIDs(dbauthz.AsSystemRestricted(ctx), ids)
	if err != nil {
		api.Logger.Error(ctx, "failed to get chat activity", slog.Error(err))
		return
	}
	setForkChatActivity(family, rows)
}

// setForkChatActivity sets ForkActivity on every chat of family. Each
// unarchived chat counts for each of its ancestors in family.
func setForkChatActivity(family []*codersdk.Chat, rows []forkdb.GetChatActivityByChatIDsRow) {
	byID := make(map[uuid.UUID]*codersdk.Chat, len(family))
	for _, chat := range family {
		chat.ForkActivity = &codersdk.ForkChatActivity{}
		byID[chat.ID] = chat
	}
	waits := make(map[uuid.UUID]forkdb.GetChatActivityByChatIDsRow, len(rows))
	for _, row := range rows {
		waits[row.ChatID] = row
	}
	for _, chat := range family {
		if chat.Archived {
			continue
		}
		wait := waits[chat.ID]
		chat.ForkActivity.BackgroundCommands = wait.BackgroundCommands
		chat.ForkActivity.WaitsForAnswer = wait.AsksQuestion
		working := wait.BackgroundCommands > 0
		chat.ForkActivity.Working = chat.ForkActivity.Working || working

		// A child that waits for the user is not active, unless it runs.
		active := wait.WaitsForEvents && !wait.AsksQuestion
		switch chat.Status {
		case codersdk.ChatStatusRunning, codersdk.ChatStatusInterrupting:
			active, working = true, true
		case codersdk.ChatStatusRequiresAction, codersdk.ChatStatusPaused:
			active = true
		}
		chat.ForkActivity.Active = active
		// The depth limit ends the walk if the hierarchy has a cycle.
		ancestor := chat
		for range forkMaxEmbeddedChatDepth {
			if ancestor.ParentChatID == nil || byID[*ancestor.ParentChatID] == nil {
				break
			}
			ancestor = byID[*ancestor.ParentChatID]
			activity := ancestor.ForkActivity
			activity.Working = activity.Working || working
			if active {
				activity.ActiveSubagents++
			}
			if wait.AsksQuestion {
				activity.UnansweredQuestions++
			}
		}
	}
}
