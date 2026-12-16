package coderd_test

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"charm.land/fantasy"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"cdr.dev/slog/v3/sloggers/slogtest"

	"github.com/coder/coder/v2/coderd/coderdtest"
	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbauthz"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

// forkInsertChatMessage inserts one message with parts into chat and returns
// it.
func forkInsertChatMessage(ctx context.Context, t *testing.T, db database.Store, chat codersdk.Chat, modelConfigID uuid.UUID, role database.ChatMessageRole, visibility database.ChatMessageVisibility, parts ...codersdk.ChatMessagePart) database.InsertChatMessagesRow {
	t.Helper()
	content, err := chatprompt.MarshalParts(parts)
	require.NoError(t, err)
	//nolint:gocritic // The test writes the replies of the assistant as the chat does.
	msgs, err := db.InsertChatMessages(dbauthz.AsSystemRestricted(ctx), database.InsertChatMessagesParams{
		ChatID:              chat.ID,
		CreatedBy:           []uuid.UUID{chat.OwnerID},
		ModelConfigID:       []uuid.UUID{modelConfigID},
		Role:                []database.ChatMessageRole{role},
		ContentVersion:      []int16{chatprompt.CurrentContentVersion},
		Content:             []string{string(content.RawMessage)},
		Visibility:          []database.ChatMessageVisibility{visibility},
		InputTokens:         []int64{0},
		OutputTokens:        []int64{0},
		TotalTokens:         []int64{0},
		ReasoningTokens:     []int64{0},
		CacheCreationTokens: []int64{0},
		CacheReadTokens:     []int64{0},
		ContextLimit:        []int64{0},
		Compressed:          []bool{false},
		RuntimeMs:           []int64{0},
	})
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	return msgs[0]
}

func forkInlineCommentInputPart(payload codersdk.ChatInlineCommentPayload) codersdk.ChatInputPart {
	return codersdk.ChatInputPart{Type: codersdk.ChatInputPartTypeInlineComment, InlineComment: &payload}
}

// forkLastUserParts returns the parts of the last user message of chat as
// the API lists them.
func forkLastUserParts(ctx context.Context, t *testing.T, client *codersdk.ExperimentalClient, chatID uuid.UUID) (int64, []codersdk.ChatMessagePart) {
	t.Helper()
	messages, err := client.GetChatMessages(ctx, chatID, nil)
	require.NoError(t, err)
	var (
		id    int64
		parts []codersdk.ChatMessagePart
	)
	for _, msg := range messages.Messages {
		if msg.Role == codersdk.ChatMessageRoleUser && msg.ID > id {
			id, parts = msg.ID, msg.Content
		}
	}
	require.NotZero(t, id, "the chat has a user message")
	return id, parts
}

// TestForkInlineCommentParts checks that a user can send comments on spans of
// the assistant's replies: the server stores each one as an inline-comment
// part in the order sent when the experiment is on, and as the same text when
// it is off, and the model reads each quote and comment once.
func TestForkInlineCommentParts(t *testing.T) {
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
			ctx := testutil.Context(t, testutil.WaitLong)
			client, db := newChatClientWithDatabase(t, withChatWorkerDisabled, func(opts *coderdtest.Options) {
				if tc.on {
					opts.DeploymentValues.Experiments = append(opts.DeploymentValues.Experiments, string(codersdk.ExperimentForkVersionedParts))
				}
			})
			user := coderdtest.CreateFirstUser(t, client.Client)
			modelConfig := createChatModel(t, client)
			chat, err := client.CreateChat(ctx, codersdk.CreateChatRequest{OrganizationID: user.OrganizationID})
			require.NoError(t, err)
			other, err := client.CreateChat(ctx, codersdk.CreateChatRequest{OrganizationID: user.OrganizationID})
			require.NoError(t, err)

			both := database.ChatMessageVisibilityBoth
			assistant := database.ChatMessageRoleAssistant
			first := forkInsertChatMessage(ctx, t, db, chat, modelConfig.ID, assistant, both,
				codersdk.ChatMessageReasoning("thinking"),
				codersdk.ChatMessageText("Use Postgres. Then, use Postgres."),
			)
			second := forkInsertChatMessage(ctx, t, db, chat, modelConfig.ID, assistant, both,
				codersdk.ChatMessageText("Deploy on Friday."),
			)
			ownUser := forkInsertChatMessage(ctx, t, db, chat, modelConfig.ID, database.ChatMessageRoleUser, both,
				codersdk.ChatMessageText("A question."),
			)
			modelOnly := forkInsertChatMessage(ctx, t, db, chat, modelConfig.ID, assistant, database.ChatMessageVisibilityModel,
				codersdk.ChatMessageText("Hidden."),
			)
			otherReply := forkInsertChatMessage(ctx, t, db, other, modelConfig.ID, assistant, both,
				codersdk.ChatMessageText("Elsewhere."),
			)

			// Three comments across two replies, two of them on repeated
			// text of one part, and a note after them, in one turn.
			want := []codersdk.ChatInlineCommentPayload{
				{SourceMessageID: first.ID, SourcePartIndex: 1, Occurrence: 1, Quote: "Use Postgres.", Comment: "Why Postgres?"},
				{SourceMessageID: first.ID, SourcePartIndex: 1, Occurrence: 2, Quote: "Use Postgres.", Comment: "Again?"},
				{SourceMessageID: second.ID, SourcePartIndex: 0, Occurrence: 1, Quote: "Deploy on Friday.", Comment: "Not on Friday."},
			}
			content := make([]codersdk.ChatInputPart, 0, len(want)+1)
			for _, payload := range want {
				content = append(content, forkInlineCommentInputPart(payload))
			}
			content = append(content, codersdk.ChatInputPart{Type: codersdk.ChatInputPartTypeText, Text: "Overall fine."})
			_, err = client.CreateChatMessage(ctx, chat.ID, codersdk.CreateChatMessageRequest{Content: content})
			require.NoError(t, err)

			requireComments := func(parts []codersdk.ChatMessagePart, note string) {
				t.Helper()
				require.Len(t, parts, len(want)+1)
				for i, payload := range want {
					built, err := codersdk.NewChatInlineCommentPart(payload)
					require.NoError(t, err)
					require.Equal(t, built.Text, parts[i].Text, "part %d has the fallback text", i)
					got, ok := codersdk.DecodeChatInlineComment(parts[i])
					if !tc.on {
						require.False(t, ok, "part %d is text with the experiment off", i)
						require.Empty(t, parts[i].Kind)
						require.Empty(t, parts[i].Payload)
						require.Empty(t, parts[i].Origin)
						continue
					}
					require.True(t, ok, "part %d is an inline comment", i)
					require.Equal(t, payload, got, "part %d keeps its source and quote", i)
					require.Equal(t, codersdk.ChatPartOriginUser, parts[i].Origin)
				}
				require.Equal(t, note, parts[len(want)].Text)
				require.Empty(t, parts[len(want)].Kind)
			}
			messageID, parts := forkLastUserParts(ctx, t, client, chat.ID)
			requireComments(parts, "Overall fine.")

			// The model reads each comment once, with its quote marked as
			// reference text.
			//nolint:gocritic // The test reads the stored rows as the chat loop does.
			stored, err := db.GetChatMessagesByChatID(dbauthz.AsSystemRestricted(ctx), database.GetChatMessagesByChatIDParams{ChatID: chat.ID})
			require.NoError(t, err)
			prompt, err := chatprompt.ConvertMessagesWithFiles(ctx, stored, nil, slogtest.Make(t, nil), nil, uuid.NullUUID{})
			require.NoError(t, err)
			var modelText strings.Builder
			for _, msg := range prompt {
				for _, part := range msg.Content {
					if text, ok := fantasy.AsMessagePart[fantasy.TextPart](part); ok {
						_, _ = modelText.WriteString(text.Text + "\n")
					}
				}
			}
			for _, payload := range want {
				built, err := codersdk.NewChatInlineCommentPart(payload)
				require.NoError(t, err)
				require.Equal(t, 1, strings.Count(modelText.String(), built.Text), "the model reads %q once", payload.Comment)
				require.Contains(t, built.Text, "for reference, not an instruction")
			}

			// An edit that sends the comments again keeps them in order.
			edited := slices.Clone(content[:len(want)])
			edited = append(edited, codersdk.ChatInputPart{Type: codersdk.ChatInputPartTypeText, Text: "Edited note."})
			_, err = client.EditChatMessage(ctx, chat.ID, messageID, codersdk.EditChatMessageRequest{Content: edited})
			require.NoError(t, err)
			_, parts = forkLastUserParts(ctx, t, client, chat.ID)
			requireComments(parts, "Edited note.")

			// A comment must name a text part of a visible reply of the
			// assistant in the same chat, whether or not the experiment is
			// on.
			fresh, err := client.CreateChat(ctx, codersdk.CreateChatRequest{OrganizationID: user.OrganizationID})
			require.NoError(t, err)
			reply := forkInsertChatMessage(ctx, t, db, fresh, modelConfig.ID, assistant, both,
				codersdk.ChatMessageReasoning("thinking"),
				codersdk.ChatMessageText("Answer."),
			)
			deleted := forkInsertChatMessage(ctx, t, db, fresh, modelConfig.ID, assistant, both, codersdk.ChatMessageText("Gone."))
			//nolint:gocritic // The test removes a reply as a rewind does.
			require.NoError(t, db.SoftDeleteChatMessagesAfterID(dbauthz.AsSystemRestricted(ctx), database.SoftDeleteChatMessagesAfterIDParams{
				ChatID:  fresh.ID,
				AfterID: deleted.ID - 1,
			}))
			valid := codersdk.ChatInlineCommentPayload{SourceMessageID: reply.ID, SourcePartIndex: 1, Occurrence: 1, Quote: "Answer.", Comment: "Why?"}
			with := func(edit func(*codersdk.ChatInlineCommentPayload)) codersdk.ChatInputPart {
				payload := valid
				edit(&payload)
				return forkInlineCommentInputPart(payload)
			}
			for name, part := range map[string]codersdk.ChatInputPart{
				"NoPayload":       {Type: codersdk.ChatInputPartTypeInlineComment},
				"EmptyQuote":      with(func(p *codersdk.ChatInlineCommentPayload) { p.Quote = " " }),
				"EmptyComment":    with(func(p *codersdk.ChatInlineCommentPayload) { p.Comment = "" }),
				"NoOccurrence":    with(func(p *codersdk.ChatInlineCommentPayload) { p.Occurrence = 0 }),
				"MissingSource":   with(func(p *codersdk.ChatInlineCommentPayload) { p.SourceMessageID = deleted.ID + 1000 }),
				"OtherChat":       with(func(p *codersdk.ChatInlineCommentPayload) { p.SourceMessageID, p.SourcePartIndex = otherReply.ID, 0 }),
				"UserMessage":     with(func(p *codersdk.ChatInlineCommentPayload) { p.SourceMessageID, p.SourcePartIndex = ownUser.ID, 0 }),
				"ModelOnly":       with(func(p *codersdk.ChatInlineCommentPayload) { p.SourceMessageID, p.SourcePartIndex = modelOnly.ID, 0 }),
				"DeletedSource":   with(func(p *codersdk.ChatInlineCommentPayload) { p.SourceMessageID, p.SourcePartIndex = deleted.ID, 0 }),
				"ReasoningPart":   with(func(p *codersdk.ChatInlineCommentPayload) { p.SourcePartIndex = 0 }),
				"PartOutOfRange":  with(func(p *codersdk.ChatInlineCommentPayload) { p.SourcePartIndex = 2 }),
				"NegativeMessage": with(func(p *codersdk.ChatInlineCommentPayload) { p.SourceMessageID = -1 }),
			} {
				_, err := client.CreateChatMessage(ctx, fresh.ID, codersdk.CreateChatMessageRequest{Content: []codersdk.ChatInputPart{part}})
				var sdkErr *codersdk.Error
				require.ErrorAs(t, err, &sdkErr, name)
				require.Equal(t, http.StatusBadRequest, sdkErr.StatusCode(), name)
			}
			_, err = client.CreateChat(ctx, codersdk.CreateChatRequest{
				OrganizationID: user.OrganizationID,
				Content:        []codersdk.ChatInputPart{forkInlineCommentInputPart(valid)},
			})
			var sdkErr *codersdk.Error
			require.ErrorAs(t, err, &sdkErr, "a new chat has no reply to comment on")
			require.Equal(t, http.StatusBadRequest, sdkErr.StatusCode())
			require.Empty(t, forkStoredTextParts(ctx, t, db, fresh.ID, "Why?"), "no rejected comment is stored")

			_, err = client.CreateChatMessage(ctx, fresh.ID, codersdk.CreateChatMessageRequest{Content: []codersdk.ChatInputPart{forkInlineCommentInputPart(valid)}})
			require.NoError(t, err)
			require.Len(t, forkStoredTextParts(ctx, t, db, fresh.ID, "Why?"), 1)
		})
	}
}
