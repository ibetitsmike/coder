package coderd_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/sqlc-dev/pqtype"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/codersdk/toolsdk"
	"github.com/coder/coder/v2/testutil"
)

// safetyPauseFixture has a user with two clients: owner has the key of a
// login, and script an API token.
type safetyPauseFixture struct {
	db            database.Store
	sqlDB         *sql.DB
	owner, script *codersdk.ExperimentalClient
	user          codersdk.CreateFirstUserResponse
	model         uuid.UUID
}

func newSafetyPauseFixture(ctx context.Context, t *testing.T, experiments ...codersdk.Experiment) safetyPauseFixture {
	t.Helper()
	db, ps, sqlDB := dbtestutil.NewDBWithSQLDB(t)
	owner := newChatClient(t, withChatWorkerDisabled, func(opts *coderdtest.Options) {
		opts.Database, opts.Pubsub = db, ps
		for _, experiment := range experiments {
			opts.DeploymentValues.Experiments = append(opts.DeploymentValues.Experiments, string(experiment))
		}
	})
	f := safetyPauseFixture{db: db, sqlDB: sqlDB, owner: owner, user: coderdtest.CreateFirstUser(t, owner.Client)}
	f.model = createChatModel(t, owner).ID
	token, err := owner.CreateToken(ctx, codersdk.Me, codersdk.CreateTokenRequest{})
	require.NoError(t, err)
	f.script = f.withKey(token.Key)
	return f
}

func (f safetyPauseFixture) withKey(key string) *codersdk.ExperimentalClient {
	return codersdk.NewExperimentalClient(codersdk.New(f.owner.URL, codersdk.WithSessionToken(key)))
}

// chat returns a chat in error with one user message and one answer.
func (f safetyPauseFixture) chat(ctx context.Context, t *testing.T, kind codersdk.ChatErrorKind) (database.Chat, int64) {
	t.Helper()
	chat := dbgen.Chat(t, f.db, database.Chat{OrganizationID: f.user.OrganizationID, OwnerID: f.user.UserID, LastModelConfigID: f.model})
	var first int64
	for _, role := range []database.ChatMessageRole{database.ChatMessageRoleUser, database.ChatMessageRoleAssistant} {
		message := dbgen.ChatMessage(t, f.db, database.ChatMessage{
			ChatID: chat.ID, Role: role, Visibility: database.ChatMessageVisibilityBoth,
			ModelConfigID: uuid.NullUUID{UUID: f.model, Valid: true},
		})
		if first == 0 {
			first = message.ID
		}
	}
	lastError, err := json.Marshal(codersdk.ChatError{Message: "Paused.", Kind: kind})
	require.NoError(t, err)
	chat, err = f.db.UpdateChatStatus(ctx, database.UpdateChatStatusParams{
		ID: chat.ID, Status: database.ChatStatusError, LastError: pqtype.NullRawMessage{RawMessage: lastError, Valid: true},
	})
	require.NoError(t, err)
	fdb, err := forkdb.From(f.db)
	require.NoError(t, err)
	require.NoError(t, fdb.InsertChatSafetyPause(ctx, forkdb.InsertChatSafetyPauseParams{ChatID: chat.ID, Rule: "same_result", ToolName: "bash", Repeats: 31, Threshold: 30}))
	return chat, first
}

// requireState checks the status, how many messages wait, and the end reason of
// the pause, which is empty while it is open.
func (f safetyPauseFixture) requireState(ctx context.Context, t *testing.T, chatID uuid.UUID, status database.ChatStatus, waiting int, endReason string) {
	t.Helper()
	chat, err := f.db.GetChatByID(ctx, chatID)
	require.NoError(t, err)
	require.Equal(t, status, chat.Status)
	require.Equal(t, status == database.ChatStatusError, chat.LastError.Valid)
	queued, err := f.db.GetChatQueuedMessages(ctx, chatID)
	require.NoError(t, err)
	require.Len(t, queued, waiting)
	var reason sql.NullString
	require.NoError(t, f.sqlDB.QueryRowContext(ctx, "SELECT end_reason FROM chatd.chat_safety_pauses WHERE chat_id = $1", chatID).Scan(&reason))
	require.Equal(t, endReason, reason.String)
}

func (f safetyPauseFixture) queue(ctx context.Context, t *testing.T, chatID uuid.UUID) {
	insertTestChatQueuedMessage(ctx, t, f.db, chatID, json.RawMessage(`[{"type": "text", "text": "waits"}]`), f.model)
}

func textMessage(text string) codersdk.CreateChatMessageRequest {
	return codersdk.CreateChatMessageRequest{
		Content:      []codersdk.ChatInputPart{{Type: codersdk.ChatInputPartTypeText, Text: text}},
		BusyBehavior: codersdk.ChatBusyBehaviorQueue,
	}
}

// TestForkSafetyPauseUserEnds ends the pause in every way that the user has. A
// script cannot do the same: its messages wait, and the rest gets 409.
func TestForkSafetyPauseUserEnds(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	f := newSafetyPauseFixture(ctx, t, codersdk.ExperimentForkRunawayGuard, codersdk.ExperimentForkNestedSubagents)
	fdb, err := forkdb.From(f.db)
	require.NoError(t, err)
	type action func(ctx context.Context, c *codersdk.ExperimentalClient, chatID uuid.UUID, message int64) error
	send := func(text string) action {
		return func(ctx context.Context, c *codersdk.ExperimentalClient, chatID uuid.UUID, _ int64) error {
			_, err := c.CreateChatMessage(ctx, chatID, textMessage(text))
			return err
		}
	}
	for name, tc := range map[string]struct {
		do        action
		question  string
		queued    int
		waits     bool // from the script
		endReason string
	}{
		"Message": {do: send("Continue."), waits: true, endReason: "continued"},
		"Answer": {
			do:       send("Answer to ask_user_question call call-1:\nPostgres"),
			question: `[{"header": "DB", "question": "Which?", "options": [{"label": "Postgres"}]}]`,
			waits:    true, endReason: "continued",
		},
		"SecretAnswer": {
			do: func(ctx context.Context, c *codersdk.ExperimentalClient, chatID uuid.UUID, _ int64) error {
				return c.AnswerChatSecretQuestion(ctx, chatID, codersdk.ChatSecretAnswerRequest{ToolCallID: "call-1", Value: "secret-value-1"})
			},
			question: `[{"header": "Token", "question": "Paste it.", "secret": true}]`,
			waits:    true, endReason: "continued",
		},
		"SendNow": {
			do: func(ctx context.Context, c *codersdk.ExperimentalClient, chatID uuid.UUID, _ int64) error {
				queued, err := f.db.GetChatQueuedMessages(ctx, chatID)
				if err != nil {
					return err
				}
				res, err := c.Request(ctx, http.MethodPost, fmt.Sprintf("/api/v2/chats/%s/queue/%d/promote", chatID, queued[0].ID), nil)
				if err != nil {
					return err
				}
				defer res.Body.Close()
				if res.StatusCode != http.StatusAccepted {
					return codersdk.ReadBodyAsError(res)
				}
				return nil
			},
			queued: 1, endReason: "continued",
		},
		"Edit": {
			do: func(ctx context.Context, c *codersdk.ExperimentalClient, chatID uuid.UUID, message int64) error {
				_, err := c.EditChatMessage(ctx, chatID, message, codersdk.EditChatMessageRequest{Content: textMessage("Do it another way.").Content})
				return err
			},
			endReason: "edited",
		},
		"Clear": {
			do: func(ctx context.Context, c *codersdk.ExperimentalClient, chatID uuid.UUID, _ int64) error {
				_, err := c.ClearChat(ctx, chatID)
				return err
			},
			endReason: "cleared",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// The context of the parent can end while this test waits for its turn.
			ctx := testutil.Context(t, testutil.WaitLong)
			for _, byUser := range []bool{false, true} {
				chat, message := f.chat(ctx, t, codersdk.ChatErrorKindSafetyPause)
				for range tc.queued {
					f.queue(ctx, t, chat.ID)
				}
				if tc.question != "" {
					_, err := fdb.UpsertChatDescendantQuestion(ctx, forkdb.UpsertChatDescendantQuestionParams{ChatID: chat.ID, ToolCallID: "call-1", Questions: json.RawMessage(tc.question)})
					require.NoError(t, err)
				}
				switch {
				case byUser:
					status := database.ChatStatusRunning
					if name == "Clear" {
						status = database.ChatStatusWaiting
					}
					require.NoError(t, tc.do(ctx, f.owner, chat.ID, message))
					f.requireState(ctx, t, chat.ID, status, 0, tc.endReason)
				case tc.waits:
					require.NoError(t, tc.do(ctx, f.script, chat.ID, message))
					f.requireState(ctx, t, chat.ID, database.ChatStatusError, 1, "")
				default:
					err := requireSDKError(t, tc.do(ctx, f.script, chat.ID, message), http.StatusConflict)
					require.Contains(t, err.Message, "is paused because it repeated the same tool calls")
					f.requireState(ctx, t, chat.ID, database.ChatStatusError, tc.queued, "")
				}
			}
		})
	}
}

// TestForkSafetyPauseHeldMessages sends to paused chats with keys that are not
// the user's, and then as the user.
func TestForkSafetyPauseHeldMessages(t *testing.T) {
	t.Parallel()
	ctx := testutil.Context(t, testutil.WaitLong)
	f := newSafetyPauseFixture(ctx, t, codersdk.ExperimentForkRunawayGuard)
	const held = "Only the user can continue it"
	const unknown = "could not tell whether the user sent this message"

	chat, _ := f.chat(ctx, t, codersdk.ChatErrorKindSafetyPause)
	sent, err := f.script.CreateChatMessage(ctx, chat.ID, textMessage("from a script"))
	require.NoError(t, err)
	require.True(t, sent.Queued)
	require.Len(t, sent.Warnings, 1)
	require.Contains(t, sent.Warnings[0], held)
	require.NotContains(t, sent.Warnings[0], unknown)

	// The server does not know this kind of key.
	_, odd := dbgen.APIKey(t, f.db, database.APIKey{UserID: f.user.UserID, LoginType: database.LoginTypeNone})
	sent, err = f.withKey(odd).CreateChatMessage(ctx, chat.ID, textMessage("from an odd key"))
	require.NoError(t, err)
	require.True(t, sent.Queued)
	require.Len(t, sent.Warnings, 1)
	require.Contains(t, sent.Warnings[0], unknown)
	require.Contains(t, sent.Warnings[0], held)

	// The MCP tool passes the warning on.
	deps, err := toolsdk.NewDeps(f.script.Client)
	require.NoError(t, err)
	tool, err := toolsdk.SendChatMessage.Handler(ctx, deps, toolsdk.SendChatMessageArgs{ChatID: chat.ID.String(), Text: "from an agent"})
	require.NoError(t, err)
	require.True(t, tool.Queued)
	require.Len(t, tool.Warnings, 1)
	require.Contains(t, tool.Warnings[0], held)
	f.requireState(ctx, t, chat.ID, database.ChatStatusError, 3, "")

	_, err = f.owner.CompactChat(ctx, chat.ID)
	require.Contains(t, requireSDKError(t, err, http.StatusConflict).Message, "is paused because")

	// The user's message goes out with the steer message that waited.
	sent, err = f.owner.CreateChatMessage(ctx, chat.ID, textMessage("from the user"))
	require.NoError(t, err)
	require.False(t, sent.Queued)
	require.Empty(t, sent.Warnings)
	require.Len(t, sent.Messages, 2)
	require.Equal(t, "from an agent", sent.Messages[0].Content[0].Text)
	require.Equal(t, "from the user", sent.Messages[1].Content[0].Text)
	f.requireState(ctx, t, chat.ID, database.ChatStatusRunning, 2, "continued")

	// A steer message under edit holds the user's message back, so the chat
	// stays paused.
	edited, _ := f.chat(ctx, t, codersdk.ChatErrorKindSafetyPause)
	f.queue(ctx, t, edited.ID)
	_, err = f.sqlDB.ExecContext(ctx, "UPDATE chatd.chat_queued_messages SET editing_since = now(), busy_behavior = 'steer' WHERE chat_id = $1", edited.ID)
	require.NoError(t, err)
	sent, err = f.owner.CreateChatMessage(ctx, edited.ID, textMessage("from the user"))
	require.NoError(t, err)
	require.True(t, sent.Queued)
	require.Empty(t, sent.Warnings)
	f.requireState(ctx, t, edited.ID, database.ChatStatusError, 2, "")
	sent, err = f.script.CreateChatMessage(ctx, edited.ID, textMessage("from a script"))
	require.NoError(t, err)
	require.Len(t, sent.Warnings, 1)
	f.requireState(ctx, t, edited.ID, database.ChatStatusError, 3, "")

	full, _ := f.chat(ctx, t, codersdk.ChatErrorKindSafetyPause)
	for range codersdk.DefaultChatMaxQueuedMessagesPerChat {
		f.queue(ctx, t, full.ID)
	}
	_, err = f.script.CreateChatMessage(ctx, full.ID, textMessage("one more"))
	requireSDKError(t, err, http.StatusTooManyRequests)

	// Of two messages at once, one ends the pause and the other one waits for
	// the turn.
	twice, _ := f.chat(ctx, t, codersdk.ChatErrorKindSafetyPause)
	var group errgroup.Group
	for range 2 {
		group.Go(func() error {
			_, err := f.owner.CreateChatMessage(ctx, twice.ID, textMessage("Continue."))
			return err
		})
	}
	require.NoError(t, group.Wait())
	f.requireState(ctx, t, twice.ID, database.ChatStatusRunning, 1, "continued")
}

// TestForkSafetyPauseOtherErrors sends as a script to a chat with another
// error, and to a paused chat while the experiment is off.
func TestForkSafetyPauseOtherErrors(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		experiments []codersdk.Experiment
		kind        codersdk.ChatErrorKind
	}{
		"OtherError":    {[]codersdk.Experiment{codersdk.ExperimentForkRunawayGuard}, codersdk.ChatErrorKindGeneric},
		"ExperimentOff": {nil, codersdk.ChatErrorKindSafetyPause},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := testutil.Context(t, testutil.WaitLong)
			f := newSafetyPauseFixture(ctx, t, tc.experiments...)
			chat, _ := f.chat(ctx, t, tc.kind)
			sent, err := f.script.CreateChatMessage(ctx, chat.ID, textMessage("from a script"))
			require.NoError(t, err)
			require.False(t, sent.Queued)
			require.Empty(t, sent.Warnings)
			f.requireState(ctx, t, chat.ID, database.ChatStatusRunning, 0, "")
			chat, _ = f.chat(ctx, t, tc.kind)
			_, err = f.script.CompactChat(ctx, chat.ID)
			require.NoError(t, err)
			f.requireState(ctx, t, chat.ID, database.ChatStatusRunning, 0, "")
		})
	}
}
