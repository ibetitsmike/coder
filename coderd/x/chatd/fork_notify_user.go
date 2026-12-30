package chatd

// This file is fork code: it holds the notify_user chat tool of the
// fork-chat-wakeups experiment. appendForkTools adds the tool to a turn.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"golang.org/x/xerrors"

	"cdr.dev/slog/v3"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/notifications"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/workspacesdk"
)

const (
	notifyUserToolName              = "notify_user"
	maxChatUserNotificationsPerHour = 10
	// maxNotificationTitleBytes is the title limit of
	// codersdk.CustomNotificationContent.Validate.
	maxNotificationTitleBytes = 120
)

type notifyUserArgs struct {
	Message string `json:"message" description:"The notification text."`
	Title   string `json:"title,omitempty" description:"The notification title. Defaults to the chat title."`
}

type notifyUserResult struct {
	Sent bool `json:"sent"`
}

// notifyUserTool returns the notify_user tool, which sends a Coder
// notification to the owner of chat.
func (p *Server) notifyUserTool(chat database.Chat) fantasy.AgentTool {
	return serialNotifyUserTool{AgentTool: fantasy.NewAgentTool(
		notifyUserToolName,
		"Send a notification to the user who owns this chat through Coder "+
			"notifications (inbox, and email, webhook or push where configured). "+
			"Use it sparingly, for results or blockers the user must see while "+
			"they are away from this chat. "+
			fmt.Sprintf("At most %d notifications per chat per hour.", maxChatUserNotificationsPerHour),
		func(ctx context.Context, args notifyUserArgs, _ fantasy.ToolCall) (fantasy.ToolResponse, error) {
			if err := p.notifyChatOwner(ctx, chat, args); err != nil {
				return fantasy.NewTextErrorResponse(err.Error()), nil
			}
			return toolJSONResponse(notifyUserResult{Sent: true}), nil
		},
	)}
}

// serialNotifyUserTool runs the notify_user calls of a step one at a time, so
// each call counts the notifications of the calls before it. A chat runs one
// turn at a time, so this keeps the hourly limit.
type serialNotifyUserTool struct {
	fantasy.AgentTool
}

func (serialNotifyUserTool) SerialToolCalls() bool { return true }

// notifyChatOwner sends a custom notification to the owner of chat, at most
// maxChatUserNotificationsPerHour per chat in the rolling hour. The limit
// counts the rows of chat_user_notifications, so it holds across replicas and
// restarts.
//
// Each call needs the deterministic tool-call ID of chattool.ToolCallIDs, so
// a replay of the call after a restart finds its row. Only the run that
// inserted the row enqueues. A replay neither counts against the limit nor
// adds a row, and it never enqueues. When the row is marked sent, the replay
// returns sent. When it is not, an earlier run stopped or is still running
// between the insert and the mark and may have queued the notification, so
// the replay returns errNotifyUserOutcomeUnknown. The enqueuer stores its
// messages through its own store, so the enqueue and the mark cannot share a
// transaction. Rows of tool calls stay until their chat is deleted, because a
// call can replay for as long as its chat exists.
func (p *Server) notifyChatOwner(ctx context.Context, chat database.Chat, args notifyUserArgs) error {
	content := codersdk.CustomNotificationContent{
		Title:   strings.TrimSpace(args.Title),
		Message: strings.TrimSpace(args.Message),
	}
	if content.Message == "" {
		return xerrors.New("message is required")
	}
	if content.Title == "" {
		content.Title = truncateUTF8Bytes(chat.Title, maxNotificationTitleBytes)
	}
	if err := content.Validate(); err != nil {
		return err
	}
	// A call without an ID has an empty or repeated provider ID, and a
	// replay of it could not be told from a new call.
	toolCallID, ok := workspacesdk.ToolCallIDFromContext(ctx)
	if !ok {
		return xerrors.Errorf("%s requires a deterministic tool-call ID", notifyUserToolName)
	}

	// System users cannot receive custom notifications, as in
	// postCustomNotification.
	owner, err := p.chatOwnerSubject(ctx, chat.OwnerID)
	if err != nil {
		return err
	}
	//nolint:gocritic // The chat owner reads its own user.
	user, err := p.db.GetUserByID(dbauthz.As(ctx, owner), chat.OwnerID)
	if err != nil {
		return xerrors.Errorf("get chat owner: %w", err)
	}
	if user.IsSystem {
		return xerrors.New("chats owned by a system user cannot send notifications")
	}

	//nolint:gocritic // Notifications are enqueued and counted as the notifier subject.
	notifierCtx := dbauthz.AsNotifier(ctx)
	fdb, err := forkdb.From(p.db)
	if err != nil {
		return xerrors.Errorf("fork queries: %w", err)
	}
	if p.chatWorker == nil {
		return xerrors.New("notifications are unavailable")
	}
	now := p.clock.Now().UTC()
	recorded, ownsSend, err := recordNotifyUserCall(notifierCtx, fdb, chat.ID, toolCallID, now)
	if err != nil {
		return err
	}
	if !ownsSend {
		if recorded.SentAt.Valid {
			return nil
		}
		return errNotifyUserOutcomeUnknown
	}
	// The tool call ID in the payload makes two calls with the same content
	// both send.
	data := map[string]any{"chat_id": chat.ID, "tool_call_id": toolCallID}
	_, err = p.chatWorker.opts.NotificationsEnqueuer.EnqueueWithData(
		notifierCtx,
		chat.OwnerID,
		notifications.TemplateCustomNotification,
		map[string]string{
			"custom_title":   content.Title,
			"custom_message": content.Message,
		},
		data,
		notifyUserToolName,
	)
	if err != nil {
		// The enqueuer may have queued some deliveries before it failed,
		// so a replay of this call reports an unknown outcome.
		return xerrors.Errorf("send notification: %w", err)
	}
	if err := fdb.MarkChatUserNotificationSent(notifierCtx, forkdb.MarkChatUserNotificationSentParams{
		SentAt:     now,
		ToolCallID: toolCallID,
	}); err != nil {
		// The notification is queued, so this call sent it. Only a replay
		// of the call sees the missing mark, as an unknown outcome.
		p.logger.Warn(ctx, "mark chat notification sent",
			slog.F("chat_id", chat.ID), slog.F("tool_call_id", toolCallID), slog.Error(err))
	}
	return nil
}

// errNotifyUserOutcomeUnknown is the result of a replayed notify_user call
// whose earlier run recorded the call and did not mark it sent. That run may
// have queued the notification, so the replay sends nothing and does not
// claim it was sent.
var errNotifyUserOutcomeUnknown = xerrors.New("notify_user outcome unknown: an earlier run of this call may have sent the notification, so it was not sent again")

// recordNotifyUserCall returns the row of a notify_user call, and whether
// this run inserted it and so owns the send. A new call must pass the hourly
// limit and gets a row, recorded before the send so a send that fails after
// it queued some of its deliveries still counts. A replay, or a run that lost
// the insert to a concurrent run of the same call, gets the existing row
// without a limit check.
func recordNotifyUserCall(
	ctx context.Context,
	fdb forkdb.Store,
	chatID, toolCallID uuid.UUID,
	now time.Time,
) (forkdb.ChatUserNotification, bool, error) {
	row, err := fdb.GetChatUserNotificationByToolCallID(ctx, toolCallID)
	if err == nil {
		return row, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return forkdb.ChatUserNotification{}, false, xerrors.Errorf("get chat notification: %w", err)
	}
	sent, err := fdb.CountChatUserNotificationsSince(ctx, forkdb.CountChatUserNotificationsSinceParams{
		ChatID: chatID,
		Since:  now.Add(-time.Hour),
	})
	if err != nil {
		return forkdb.ChatUserNotification{}, false, xerrors.Errorf("count chat notifications: %w", err)
	}
	if sent >= maxChatUserNotificationsPerHour {
		return forkdb.ChatUserNotification{}, false, xerrors.Errorf("notification limit reached: at most %d per chat per hour", maxChatUserNotificationsPerHour)
	}
	inserted, err := fdb.InsertChatUserNotificationForToolCall(ctx, forkdb.InsertChatUserNotificationForToolCallParams{
		ChatID:     chatID,
		CreatedAt:  now,
		ToolCallID: toolCallID,
	})
	if err != nil {
		return forkdb.ChatUserNotification{}, false, xerrors.Errorf("record chat notification: %w", err)
	}
	if inserted == 0 {
		row, err = fdb.GetChatUserNotificationByToolCallID(ctx, toolCallID)
		if err != nil {
			return forkdb.ChatUserNotification{}, false, xerrors.Errorf("get chat notification: %w", err)
		}
		return row, false, nil
	}
	return forkdb.ChatUserNotification{ChatID: chatID, CreatedAt: now}, true, nil
}

// truncateUTF8Bytes cuts s to at most maxBytes bytes without splitting a rune.
func truncateUTF8Bytes(s string, maxBytes int) string {
	for len(s) > maxBytes {
		_, size := utf8.DecodeLastRuneInString(s)
		s = s[:len(s)-size]
	}
	return s
}
