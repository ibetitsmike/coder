package chatstate_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/xerrors"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbgen"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chatstate"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

// TestRetireDescendantQuestion checks that every event that answers or
// retires a descendant question stores it in the transaction of the event.
func TestRetireDescendantQuestion(t *testing.T) {
	t.Parallel()

	const (
		plain  = `[{"header": "DB"}]`
		hidden = `[{"header": "Token", "secret": true}]`
		async  = `[{"header": "DB", "async": true}]`
		plan   = `[{"header": "DB", "async": false}]`
	)
	answer := func(callID string) string {
		return chatstate.QuestionAnswerPrefix + callID + ":\nThe user gave a secret answer."
	}
	update := func(t *testing.T, f *testFixture, chatID uuid.UUID, fn func(*chatstate.Tx, database.Store, *chatstate.ChatSnapshot) error) {
		t.Helper()
		ctx := testutil.Context(t, testutil.WaitShort)
		_, err := chatstate.NewChatMachine(f.DB, f.Pub, chatID).Update(ctx, fn)
		require.NoError(t, err)
	}
	sendMessage := func(t *testing.T, f *testFixture, chatID uuid.UUID, msg chatstate.Message, behavior chatstate.BusyBehavior) {
		t.Helper()
		update(t, f, chatID, func(tx *chatstate.Tx, _ database.Store, _ *chatstate.ChatSnapshot) error {
			_, err := tx.SendMessage(chatstate.SendMessageInput{
				Message:      msg,
				BusyBehavior: behavior,
				MaxQueueSize: codersdk.DefaultChatMaxQueuedMessagesPerChat,
			})
			return err
		})
	}
	send := func(t *testing.T, f *testFixture, chatID uuid.UUID, text string, behavior chatstate.BusyBehavior) {
		t.Helper()
		sendMessage(t, f, chatID, userTextMessage(text, f.User.ID, f.Model.ID), behavior)
	}
	sendParts := func(t *testing.T, f *testFixture, chatID uuid.UUID, part codersdk.ChatMessagePart) {
		t.Helper()
		msg := userTextMessage("", f.User.ID, f.Model.ID)
		var err error
		msg.Content, err = chatprompt.MarshalParts([]codersdk.ChatMessagePart{part})
		require.NoError(t, err)
		sendMessage(t, f, chatID, msg, chatstate.BusyBehaviorQueue)
	}
	// sendFrom sends a user-role message with one text part that origin
	// sent.
	sendFrom := func(t *testing.T, f *testFixture, chatID uuid.UUID, origin codersdk.ChatPartOrigin, text string) {
		t.Helper()
		part := codersdk.ChatMessageText(text)
		part.Origin = origin
		sendParts(t, f, chatID, part)
	}
	// answerPart is a question-answer part from origin whose payload
	// names payloadCallID at version and whose text is text.
	answerPart := func(t *testing.T, origin codersdk.ChatPartOrigin, payloadCallID string, version int, text string) codersdk.ChatMessagePart {
		t.Helper()
		part, err := codersdk.NewChatQuestionAnswerPart(codersdk.ChatQuestionAnswerPayload{ToolCallID: payloadCallID, Secret: true})
		require.NoError(t, err)
		part.KindVersion = version
		part.Text = text
		part.Origin = origin
		return part
	}
	// sendPart sends a user message with one question-answer part whose
	// payload names payloadCallID at version and whose text is text.
	sendPart := func(t *testing.T, f *testFixture, chatID uuid.UUID, payloadCallID string, version int, text string) {
		t.Helper()
		sendParts(t, f, chatID, answerPart(t, codersdk.ChatPartOriginUser, payloadCallID, version, text))
	}

	finishTurn := func(t *testing.T, f *testFixture, chatID uuid.UUID) {
		t.Helper()
		update(t, f, chatID, func(tx *chatstate.Tx, _ database.Store, _ *chatstate.ChatSnapshot) error {
			_, err := tx.FinishTurn(chatstate.FinishTurnInput{})
			return err
		})
	}
	compact := func(t *testing.T, f *testFixture, chatID uuid.UUID) {
		t.Helper()
		summary := userTextMessage("summary", f.User.ID, f.Model.ID)
		summary.Visibility = database.ChatMessageVisibilityModel
		summary.Compressed = true
		update(t, f, chatID, func(tx *chatstate.Tx, _ database.Store, _ *chatstate.ChatSnapshot) error {
			_, err := tx.CommitStep(chatstate.CommitStepInput{Messages: []chatstate.Message{summary}})
			return err
		})
	}
	clearContext := func(t *testing.T, f *testFixture, chatID uuid.UUID) {
		t.Helper()
		update(t, f, chatID, func(tx *chatstate.Tx, _ database.Store, _ *chatstate.ChatSnapshot) error {
			_, err := tx.ClearContext(chatstate.ClearContextInput{Messages: clearBoundaryMessages(t)})
			return err
		})
	}
	// editLast edits the newest user message.
	editLast := func(t *testing.T, f *testFixture, chatID uuid.UUID) {
		t.Helper()
		update(t, f, chatID, func(tx *chatstate.Tx, store database.Store, _ *chatstate.ChatSnapshot) error {
			last, err := store.GetLastChatMessageByRole(context.Background(), database.GetLastChatMessageByRoleParams{ChatID: chatID, Role: database.ChatMessageRoleUser})
			if err != nil {
				return err
			}
			_, err = tx.EditMessage(chatstate.EditMessageInput{
				MessageID: last.ID, CreatedBy: f.User.ID, Content: userTextMessage("edited", f.User.ID, f.Model.ID).Content,
			})
			return err
		})
	}

	for _, tc := range []struct {
		name      string
		state     chatstate.ExecutionState
		questions string
		// steps run in order. The question must still be pending after
		// the first pending steps.
		steps      []func(t *testing.T, f *testFixture, chatID uuid.UUID)
		pending    int
		answeredBy string // empty: the question stays pending
	}{
		{
			name:      "VisibleMessage",
			state:     chatstate.StateW,
			questions: plain,
			steps: []func(*testing.T, *testFixture, uuid.UUID){
				func(t *testing.T, f *testFixture, chatID uuid.UUID) {
					send(t, f, chatID, "use postgres", chatstate.BusyBehaviorQueue)
				},
			},
			answeredBy: "message",
		},
		{
			name:      "PromotedQueuedMessage",
			state:     chatstate.StateR0,
			questions: plain,
			steps: []func(*testing.T, *testFixture, uuid.UUID){
				func(t *testing.T, f *testFixture, chatID uuid.UUID) {
					send(t, f, chatID, "use postgres", chatstate.BusyBehaviorQueue)
				},
				func(t *testing.T, f *testFixture, chatID uuid.UUID) {
					update(t, f, chatID, func(tx *chatstate.Tx, _ database.Store, _ *chatstate.ChatSnapshot) error {
						res, err := tx.FinishTurn(chatstate.FinishTurnInput{})
						if err == nil && len(res.PromotedMessages) != 1 {
							err = xerrors.Errorf("promoted %d messages, want 1", len(res.PromotedMessages))
						}
						return err
					})
				},
			},
			pending:    1,
			answeredBy: "message",
		},
		{
			name:      "SecretMessage",
			state:     chatstate.StateW,
			questions: hidden,
			steps: []func(*testing.T, *testFixture, uuid.UUID){
				func(t *testing.T, f *testFixture, chatID uuid.UUID) {
					send(t, f, chatID, "the token is hunter2", chatstate.BusyBehaviorQueue)
				},
			},
			pending: 1,
		},
		{
			name:      "SecretAnswer",
			state:     chatstate.StateW,
			questions: hidden,
			steps: []func(*testing.T, *testFixture, uuid.UUID){
				func(t *testing.T, f *testFixture, chatID uuid.UUID) {
					send(t, f, chatID, answer("call-other"), chatstate.BusyBehaviorQueue)
				},
				func(t *testing.T, f *testFixture, chatID uuid.UUID) {
					update(t, f, chatID, func(tx *chatstate.Tx, _ database.Store, _ *chatstate.ChatSnapshot) error {
						_, err := tx.FinishTurn(chatstate.FinishTurnInput{})
						return err
					})
				},
				func(t *testing.T, f *testFixture, chatID uuid.UUID) {
					send(t, f, chatID, answer("call-1"), chatstate.BusyBehaviorQueue)
				},
			},
			pending:    2,
			answeredBy: "secret_answer",
		},
		{
			// The payload of a question-answer part names the call it
			// answers, whatever its text says.
			name:      "SecretAnswerPart",
			state:     chatstate.StateW,
			questions: hidden,
			steps: []func(*testing.T, *testFixture, uuid.UUID){
				func(t *testing.T, f *testFixture, chatID uuid.UUID) {
					sendPart(t, f, chatID, "call-1", 1, "The user gave a secret answer.")
				},
			},
			answeredBy: "secret_answer",
		},
		{
			// A part at a version this build doesn't read answers from its
			// fallback text, as a legacy row does.
			name:      "UnknownVersionAnswerPart",
			state:     chatstate.StateW,
			questions: hidden,
			steps: []func(*testing.T, *testFixture, uuid.UUID){
				func(t *testing.T, f *testFixture, chatID uuid.UUID) {
					sendPart(t, f, chatID, "call-1", 2, "The user gave a secret answer.")
				},
				func(t *testing.T, f *testFixture, chatID uuid.UUID) {
					update(t, f, chatID, func(tx *chatstate.Tx, _ database.Store, _ *chatstate.ChatSnapshot) error {
						_, err := tx.FinishTurn(chatstate.FinishTurnInput{})
						return err
					})
				},
				func(t *testing.T, f *testFixture, chatID uuid.UUID) {
					sendPart(t, f, chatID, "call-other", 2, answer("call-1"))
				},
			},
			pending:    2,
			answeredBy: "secret_answer",
		},
		{
			// An answer the user sent answers a secret question.
			name:      "SecretAnswerFromUser",
			state:     chatstate.StateW,
			questions: hidden,
			steps: []func(*testing.T, *testFixture, uuid.UUID){
				func(t *testing.T, f *testFixture, chatID uuid.UUID) {
					sendFrom(t, f, chatID, codersdk.ChatPartOriginUser, answer("call-1"))
				},
			},
			answeredBy: "secret_answer",
		},
		{
			// Answer text from another chat doesn't answer a secret
			// question.
			name:      "SecretAnswerFromAgent",
			state:     chatstate.StateW,
			questions: hidden,
			steps: []func(*testing.T, *testFixture, uuid.UUID){
				func(t *testing.T, f *testFixture, chatID uuid.UUID) {
					sendFrom(t, f, chatID, codersdk.ChatPartOriginAgent, answer("call-1"))
				},
			},
			pending: 1,
		},
		{
			name:      "SecretAnswerFromExternal",
			state:     chatstate.StateW,
			questions: hidden,
			steps: []func(*testing.T, *testFixture, uuid.UUID){
				func(t *testing.T, f *testFixture, chatID uuid.UUID) {
					sendFrom(t, f, chatID, codersdk.ChatPartOriginExternal, answer("call-1"))
				},
			},
			pending: 1,
		},
		{
			// An origin this build doesn't know isn't the user.
			name:      "SecretAnswerFromUnknownOrigin",
			state:     chatstate.StateW,
			questions: hidden,
			steps: []func(*testing.T, *testFixture, uuid.UUID){
				func(t *testing.T, f *testFixture, chatID uuid.UUID) {
					sendFrom(t, f, chatID, "robot", answer("call-1"))
				},
			},
			pending: 1,
		},
		{
			// A question-answer part that an agent sent doesn't answer a
			// secret question either.
			name:      "SecretAnswerPartFromAgent",
			state:     chatstate.StateW,
			questions: hidden,
			steps: []func(*testing.T, *testFixture, uuid.UUID){
				func(t *testing.T, f *testFixture, chatID uuid.UUID) {
					sendParts(t, f, chatID, answerPart(t, codersdk.ChatPartOriginAgent, "call-1", 1, answer("call-1")))
				},
			},
			pending: 1,
		},
		{
			// Any visible message retires a question that is not secret,
			// whoever sent it.
			name:      "VisibleMessageFromAgent",
			state:     chatstate.StateW,
			questions: plain,
			steps: []func(*testing.T, *testFixture, uuid.UUID){
				func(t *testing.T, f *testFixture, chatID uuid.UUID) {
					sendFrom(t, f, chatID, codersdk.ChatPartOriginAgent, answer("call-1"))
				},
			},
			answeredBy: "message",
		},
		{
			name:      "ClearContext",
			state:     chatstate.StateW,
			questions: hidden,
			steps: []func(*testing.T, *testFixture, uuid.UUID){
				clearContext,
			},
			answeredBy: "context_boundary",
		},
		{
			name:      "Compaction",
			state:     chatstate.StateR0,
			questions: hidden,
			steps: []func(*testing.T, *testFixture, uuid.UUID){
				compact,
			},
			answeredBy: "context_boundary",
		},
		{
			// Only an answer from the user that names the call closes an
			// async question. A wake-up and a child agent send as an agent or
			// as an automation.
			name:      "AsyncOtherMessages",
			state:     chatstate.StateW,
			questions: async,
			steps: []func(*testing.T, *testFixture, uuid.UUID){
				func(t *testing.T, f *testFixture, chatID uuid.UUID) {
					for _, message := range []struct {
						origin codersdk.ChatPartOrigin
						text   string
					}{
						{codersdk.ChatPartOriginUser, "use postgres"},
						{codersdk.ChatPartOriginUser, answer("call-other")},
						{codersdk.ChatPartOriginAgent, "The child agent is done."},
						{codersdk.ChatPartOriginAgent, answer("call-1")},
						{codersdk.ChatPartOriginAutomation, "The loop runs again."},
						{codersdk.ChatPartOriginExternal, "The process exited."},
					} {
						sendFrom(t, f, chatID, message.origin, message.text)
						compact(t, f, chatID)
						finishTurn(t, f, chatID)
					}
				},
				func(t *testing.T, f *testFixture, chatID uuid.UUID) {
					sendFrom(t, f, chatID, codersdk.ChatPartOriginUser, answer("call-1"))
				},
			},
			pending:    1,
			answeredBy: "message",
		},
		{
			// A late answer to an earlier async question leaves the plan mode
			// question of a root chat open.
			name:      "PlanModeOtherAnswer",
			state:     chatstate.StateW,
			questions: plan,
			steps: []func(*testing.T, *testFixture, uuid.UUID){
				func(t *testing.T, f *testFixture, chatID uuid.UUID) {
					send(t, f, chatID, answer("call-other"), chatstate.BusyBehaviorQueue)
					finishTurn(t, f, chatID)
				},
				func(t *testing.T, f *testFixture, chatID uuid.UUID) {
					send(t, f, chatID, "use postgres", chatstate.BusyBehaviorQueue)
				},
			},
			pending:    1,
			answeredBy: "message",
		},
		{
			// One insert holds both messages. The first one closes the
			// question, although the last one answers another call.
			name:      "PlanModeMessageBeforeOtherAnswer",
			state:     chatstate.StateR0,
			questions: plan,
			steps: []func(*testing.T, *testFixture, uuid.UUID){
				func(t *testing.T, f *testFixture, chatID uuid.UUID) {
					update(t, f, chatID, func(tx *chatstate.Tx, _ database.Store, _ *chatstate.ChatSnapshot) error {
						_, err := tx.CommitStep(chatstate.CommitStepInput{Messages: []chatstate.Message{
							userTextMessage("use postgres", f.User.ID, f.Model.ID),
							userTextMessage(answer("call-other"), f.User.ID, f.Model.ID),
						}})
						return err
					})
				},
			},
			answeredBy: "message",
		},
		{
			name:      "DescendantOtherAnswer",
			state:     chatstate.StateW,
			questions: plain,
			steps: []func(*testing.T, *testFixture, uuid.UUID){
				func(t *testing.T, f *testFixture, chatID uuid.UUID) {
					send(t, f, chatID, answer("call-other"), chatstate.BusyBehaviorQueue)
				},
			},
			answeredBy: "message",
		},
		{
			name:       "AsyncClearContext",
			state:      chatstate.StateW,
			questions:  async,
			steps:      []func(*testing.T, *testFixture, uuid.UUID){clearContext},
			answeredBy: "context_boundary",
		},
		{
			// The edit takes the question out of the history.
			name:       "AsyncEditBeforeQuestion",
			state:      chatstate.StateW,
			questions:  async,
			steps:      []func(*testing.T, *testFixture, uuid.UUID){editLast},
			answeredBy: "context_boundary",
		},
		{
			name:      "AsyncEditAfterQuestion",
			state:     chatstate.StateW,
			questions: async,
			steps: []func(*testing.T, *testFixture, uuid.UUID){
				func(t *testing.T, f *testFixture, chatID uuid.UUID) {
					send(t, f, chatID, "go on", chatstate.BusyBehaviorQueue)
					finishTurn(t, f, chatID)
					editLast(t, f, chatID)
				},
			},
			pending: 1,
		},
		{
			name:      "ModelOnlyMessage",
			state:     chatstate.StateR0,
			questions: plain,
			steps: []func(*testing.T, *testFixture, uuid.UUID){
				func(t *testing.T, f *testFixture, chatID uuid.UUID) {
					note := userTextMessage("note", f.User.ID, f.Model.ID)
					note.Visibility = database.ChatMessageVisibilityModel
					update(t, f, chatID, func(tx *chatstate.Tx, _ database.Store, _ *chatstate.ChatSnapshot) error {
						_, err := tx.CommitStep(chatstate.CommitStepInput{Messages: []chatstate.Message{note}})
						return err
					})
				},
			},
			pending: 1,
		},
		{
			name:      "RolledBackMessage",
			state:     chatstate.StateW,
			questions: plain,
			steps: []func(*testing.T, *testFixture, uuid.UUID){
				func(t *testing.T, f *testFixture, chatID uuid.UUID) {
					ctx := testutil.Context(t, testutil.WaitShort)
					rollback := xerrors.New("roll back")
					_, err := chatstate.NewChatMachine(f.DB, f.Pub, chatID).Update(ctx, func(tx *chatstate.Tx, _ database.Store, _ *chatstate.ChatSnapshot) error {
						if _, err := tx.SendMessage(chatstate.SendMessageInput{
							Message:      userTextMessage("use postgres", f.User.ID, f.Model.ID),
							BusyBehavior: chatstate.BusyBehaviorQueue,
							MaxQueueSize: codersdk.DefaultChatMaxQueuedMessagesPerChat,
						}); err != nil {
							return err
						}
						return rollback
					})
					require.ErrorIs(t, err, rollback)
				},
			},
			pending: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f, sqlDB := newDescendantQuestionFixture(t)
			ctx := testutil.Context(t, testutil.WaitShort)
			fdb, err := forkdb.From(f.DB)
			require.NoError(t, err)
			chatID := seedState(t, f, tc.state).chatID
			_, err = fdb.UpsertChatDescendantQuestion(ctx, forkdb.UpsertChatDescendantQuestionParams{
				ChatID:     chatID,
				ToolCallID: "call-1",
				Questions:  json.RawMessage(tc.questions),
			})
			require.NoError(t, err)

			for i, step := range tc.steps {
				step(t, f, chatID)
				answeredBy, answered := descendantQuestionAnswer(ctx, t, sqlDB, chatID)
				if i < tc.pending {
					require.False(t, answered, "pending after step %d", i)
					continue
				}
				require.Equal(t, tc.answeredBy != "", answered, "answered after step %d", i)
				require.Equal(t, tc.answeredBy, answeredBy)
			}

			if tc.answeredBy == "" {
				return
			}
			// A new question of the chat is pending again.
			_, err = fdb.UpsertChatDescendantQuestion(ctx, forkdb.UpsertChatDescendantQuestionParams{
				ChatID:     chatID,
				ToolCallID: "call-2",
				Questions:  json.RawMessage(plain),
			})
			require.NoError(t, err)
			_, answered := descendantQuestionAnswer(ctx, t, sqlDB, chatID)
			require.False(t, answered)
		})
	}
}

// ForkUnwrap and ForkWrap let forkdb.From reach the fork queries of the
// wrapped stores, which retire a question when a user message is inserted.
func (s *queueDeleteCountStore) ForkUnwrap() database.Store { return s.Store }

func (*queueDeleteCountStore) ForkWrap(s forkdb.Store) forkdb.Store { return s }

func (s *modelConfigErrorStore) ForkUnwrap() database.Store { return s.Store }

func (*modelConfigErrorStore) ForkWrap(s forkdb.Store) forkdb.Store { return s }

// newDescendantQuestionFixture is newTestFixture with the raw connection,
// which reads the stored answer.
func newDescendantQuestionFixture(t *testing.T) (*testFixture, *sql.DB) {
	t.Helper()
	db, _, sqlDB := dbtestutil.NewDBWithSQLDB(t)
	user := dbgen.User(t, db, database.User{})
	org := dbgen.Organization(t, db, database.Organization{})
	dbgen.OrganizationMember(t, db, database.OrganizationMember{
		UserID:         user.ID,
		OrganizationID: org.ID,
	})
	dbgen.ChatProvider(t, db, database.ChatProvider{
		Provider:    "openai",
		DisplayName: "openai",
		BaseUrl:     "http://example.invalid",
	})
	model := dbgen.ChatModelConfig(t, db, database.ChatModelConfig{
		OrganizationID: org.ID,
		IsDefault:      true,
	})
	return &testFixture{
		DB:    db,
		Pub:   newRecordingPubsub(),
		User:  user,
		Org:   org,
		Model: model,
	}, sqlDB
}

// descendantQuestionAnswer returns what answered the question of chatID,
// and whether it is answered.
func descendantQuestionAnswer(ctx context.Context, t *testing.T, sqlDB *sql.DB, chatID uuid.UUID) (string, bool) {
	t.Helper()
	var (
		answeredAt sql.NullTime
		answeredBy sql.NullString
	)
	err := sqlDB.QueryRowContext(ctx, "SELECT answered_at, answered_by FROM chatd.chat_descendant_questions WHERE chat_id = $1", chatID).
		Scan(&answeredAt, &answeredBy)
	require.NoError(t, err)
	require.Equal(t, answeredAt.Valid, answeredBy.Valid)
	return answeredBy.String, answeredAt.Valid
}
