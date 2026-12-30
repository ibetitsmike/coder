package coderd_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/database/forkdb"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

// forkStoredTextParts returns each text part that contains marker, from the
// chat's messages and queued messages.
func forkStoredTextParts(ctx context.Context, t *testing.T, db database.Store, chatID uuid.UUID, marker string) []codersdk.ChatMessagePart {
	t.Helper()
	//nolint:gocritic // The test reads the stored rows to check the parts.
	sysCtx := dbauthz.AsSystemRestricted(ctx)
	var parts []codersdk.ChatMessagePart
	messages, err := db.GetChatMessagesByChatID(sysCtx, database.GetChatMessagesByChatIDParams{ChatID: chatID})
	require.NoError(t, err)
	for _, msg := range messages {
		msgParts, err := chatprompt.ParseContent(msg)
		require.NoError(t, err)
		parts = append(parts, msgParts...)
	}
	queued, err := db.GetChatQueuedMessages(sysCtx, chatID)
	require.NoError(t, err)
	for _, q := range queued {
		var qParts []codersdk.ChatMessagePart
		require.NoError(t, json.Unmarshal(q.Content, &qParts))
		parts = append(parts, qParts...)
	}
	var out []codersdk.ChatMessagePart
	for _, part := range parts {
		if part.Type == codersdk.ChatMessagePartTypeText && strings.Contains(part.Text, marker) {
			out = append(out, part)
		}
	}
	return out
}

// TestForkQuestionAnswerParts checks that the server stores the user's
// answers to ask_user_question calls as question-answer parts when the
// experiment is on, and as the same text when it is off. No client field
// makes an answer secret, and a secret value reaches no message.
func TestForkQuestionAnswerParts(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		on   bool
	}{
		{name: "On", on: true},
		{name: "Off", on: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			const secret = "synthetic-secret-value-597"
			ctx := testutil.Context(t, testutil.WaitLong)
			client, db := newChatClientWithDatabase(t, withChatWorkerDisabled, func(opts *coderdtest.Options) {
				opts.DeploymentValues.Experiments = append(opts.DeploymentValues.Experiments, string(codersdk.ExperimentForkNestedSubagents))
				if tc.on {
					opts.DeploymentValues.Experiments = append(opts.DeploymentValues.Experiments, string(codersdk.ExperimentForkVersionedParts))
				}
			})
			user := coderdtest.CreateFirstUser(t, client.Client)
			modelConfig := createChatModel(t, client)
			root, child, grandchild := forkChatFamily(t, db, user.OrganizationID, user.UserID, modelConfig.ID)
			_, declined, _ := forkChatFamily(t, db, user.OrganizationID, user.UserID, modelConfig.ID)
			//nolint:gocritic // The test records questions as the chat does.
			sysCtx := dbauthz.AsSystemRestricted(ctx)
			fdb, err := forkdb.From(db)
			require.NoError(t, err)
			ask := func(c database.Chat, callID string, hidden bool) {
				questions := fmt.Sprintf(`[{"header": "Q", "question": "Which one?", "secret": %t}]`, hidden)
				_, err := fdb.UpsertChatDescendantQuestion(sysCtx, forkdb.UpsertChatDescendantQuestionParams{
					ChatID: c.ID, ToolCallID: callID, Questions: json.RawMessage(questions),
				})
				require.NoError(t, err)
			}
			ask(child, "call-secret", true)
			ask(grandchild, "call-normal", false)
			ask(declined, "call-decline", true)
			onlyPart := func(chatID uuid.UUID, callID string) codersdk.ChatMessagePart {
				t.Helper()
				parts := forkStoredTextParts(ctx, t, db, chatID, codersdk.ChatQuestionAnswerPrefix+callID+":")
				require.Len(t, parts, 1, "answers to %s", callID)
				return parts[0]
			}
			// requireAnswer checks a stored answer part: a question-answer
			// part with want when the experiment is on, and text with no
			// kind, payload or origin when it is off.
			requireAnswer := func(part codersdk.ChatMessagePart, want codersdk.ChatQuestionAnswerPayload) {
				t.Helper()
				if !tc.on {
					require.Empty(t, part.Kind)
					require.Empty(t, part.Payload)
					require.Empty(t, part.Origin)
					return
				}
				got, ok := codersdk.DecodeChatQuestionAnswer(part)
				require.True(t, ok, "part %+v is a question-answer part", part)
				require.Equal(t, want, got)
				require.Equal(t, codersdk.ChatPartOriginUser, part.Origin)
			}

			// A secret answer stores the value outside the chat and reports
			// it with the server's text.
			require.NoError(t, client.AnswerChatSecretQuestion(ctx, child.ID, codersdk.ChatSecretAnswerRequest{ToolCallID: "call-secret", Value: secret}))
			report := onlyPart(child.ID, "call-secret")
			require.Equal(t, codersdk.ChatQuestionAnswerPrefix+"call-secret:\n"+codersdk.ChatSecretAnswerReport("call-secret"), report.Text)
			requireAnswer(report, codersdk.ChatQuestionAnswerPayload{
				ToolCallID: "call-secret",
				Body:       codersdk.ChatSecretAnswerReport("call-secret"),
				Secret:     true,
			})
			messages, err := db.GetChatMessagesByChatID(sysCtx, database.GetChatMessagesByChatIDParams{ChatID: child.ID})
			require.NoError(t, err)
			for _, msg := range messages {
				require.NotContains(t, string(msg.Content.RawMessage), secret)
			}
			listedMessages, err := client.GetChatMessages(ctx, child.ID, nil)
			require.NoError(t, err)
			rawListed, err := json.Marshal(listedMessages)
			require.NoError(t, err)
			require.NotContains(t, string(rawListed), secret)
			require.Contains(t, string(rawListed), "call-secret")

			// A decline is the server's text too.
			require.NoError(t, client.AnswerChatSecretQuestion(ctx, declined.ID, codersdk.ChatSecretAnswerRequest{ToolCallID: "call-decline", Declined: true}))
			requireAnswer(onlyPart(declined.ID, "call-decline"), codersdk.ChatQuestionAnswerPayload{
				ToolCallID: "call-decline",
				Body:       codersdk.ChatSecretAnswerDeclineReport(),
				Declined:   true,
			})

			// A typed answer keeps the user's text as its body.
			_, err = client.CreateChatMessage(ctx, grandchild.ID, codersdk.CreateChatMessageRequest{Content: []codersdk.ChatInputPart{{
				Type: codersdk.ChatInputPartTypeText,
				Text: codersdk.ChatQuestionAnswerPrefix + "call-normal:\nPostgres",
			}}})
			require.NoError(t, err)
			requireAnswer(onlyPart(grandchild.ID, "call-normal"), codersdk.ChatQuestionAnswerPayload{ToolCallID: "call-normal", Body: "Postgres"})

			listed, err := client.ChatDescendantQuestions(ctx, root.ID)
			require.NoError(t, err)
			require.Empty(t, listed, "every answer retires its question")

			// A client cannot send a versioned part: the server drops its
			// kind and payload, so it cannot claim a secret answer.
			idle, err := client.CreateChat(ctx, codersdk.CreateChatRequest{OrganizationID: user.OrganizationID})
			require.NoError(t, err)
			forkRawChatRequest(ctx, t, client, http.MethodPost, fmt.Sprintf("/api/v2/chats/%s/messages", idle.ID), map[string]any{
				"content": []map[string]any{{
					"type":         "text",
					"text":         codersdk.ChatQuestionAnswerPrefix + "call-spoof:\nspoofed body",
					"kind":         string(codersdk.ChatPartKindQuestionAnswer),
					"kind_version": 1,
					"payload":      map[string]any{"tool_call_id": "call-spoof", "secret": true, "body": secret},
					"origin":       string(codersdk.ChatPartOriginAutomation),
				}},
			}, http.StatusOK)
			spoofed := onlyPart(idle.ID, "call-spoof")
			require.NotContains(t, string(spoofed.Payload), secret)
			requireAnswer(spoofed, codersdk.ChatQuestionAnswerPayload{ToolCallID: "call-spoof", Body: "spoofed body"})
		})
	}
}
