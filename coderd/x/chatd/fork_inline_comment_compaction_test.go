package chatd_test

import (
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/database/dbtestutil"
	"github.com/coder/coder/v2/coderd/x/chatd"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/chatd/chattest"
	"github.com/coder/coder/v2/codersdk"
	"github.com/coder/coder/v2/testutil"
)

// TestForkInlineCommentSurvivesCompaction checks that compaction summarizes
// an inline comment from its fallback, which quotes the span itself, and
// keeps the stored comment with its exact quote, so it stays readable once
// its source reply is gone from the model's context.
func TestForkInlineCommentSurvivesCompaction(t *testing.T) {
	t.Parallel()

	ctx := testutil.Context(t, testutil.WaitLong)
	db, ps := dbtestutil.NewDB(t)
	var compactionCalls atomic.Int32
	var compactionBody atomic.Value
	anthropicURL := chattest.NewAnthropic(t, func(req *chattest.AnthropicRequest) chattest.AnthropicResponse {
		body := anthropicRequestBody(t, *req)
		if strings.Contains(body, "You are performing a context compaction") {
			compactionCalls.Add(1)
			compactionBody.Store(body)
			return anthropicCompactionResponse(t, req, "inline comment compaction summary")
		}
		if !req.Stream {
			return chattest.AnthropicNonStreamingResponse("title")
		}
		return chattest.AnthropicStreamingResponse(chattest.AnthropicTextChunksWithCacheUsage(chattest.AnthropicUsage{
			InputTokens:  10,
			OutputTokens: 5,
		}, "assistant answer")...)
	})
	user, org, model := seedAnthropicChatDependencies(t, db, anthropicURL)
	model = updateChatModelCompressionThreshold(t, db, model, 100, 70)
	server := newActiveTestServer(t, db, ps, func(cfg *chatd.Config) {
		cfg.AIBridgeTransportFactory = chatAIGatewayTransportFactoryPointer(chattest.NewMockAIBridgeTransport(t, anthropicURL, chattest.WithPreservePath()))
		cfg.Experiments = codersdk.Experiments{codersdk.ExperimentForkVersionedParts}
	})

	// No message of the chat has this ID, so the source is absent.
	payload := codersdk.ChatInlineCommentPayload{
		SourceMessageID: 999_999,
		SourcePartIndex: 0,
		Occurrence:      1,
		Quote:           "  if err != nil {\n    return err\n",
		Comment:         "Wrap this error.",
	}
	comment, err := codersdk.NewChatInlineCommentPart(payload)
	require.NoError(t, err)
	chat, err := server.CreateChat(ctx, chatd.CreateOptions{
		OrganizationID:     org.ID,
		OwnerID:            user.ID,
		Title:              "test chat",
		InitialUserContent: []codersdk.ChatMessagePart{comment, codersdk.ChatMessageText("hello")},
		ModelConfigID:      model.ID,
	})
	require.NoError(t, err)
	chat = waitForChatStatus(ctx, t, db, chat.ID, database.ChatStatusWaiting)

	_, err = server.CompactChat(ctx, chat)
	require.NoError(t, err)
	chat = waitForChatStatus(ctx, t, db, chat.ID, database.ChatStatusWaiting)
	require.False(t, chat.LastError.Valid)
	require.Equal(t, int32(1), compactionCalls.Load())

	fallback, err := json.Marshal(comment.Text)
	require.NoError(t, err)
	body, _ := compactionBody.Load().(string)
	require.Contains(t, body, strings.Trim(string(fallback), `"`), "the summary is made from the fallback with the quote")

	promptMessages, err := db.GetChatMessagesForPromptByChatID(ctx, chat.ID)
	require.NoError(t, err)
	require.Len(t, compressedChatSummarizedMessages(t, promptMessages).summaries, 1)
	for _, msg := range promptMessages {
		parts, err := chatprompt.ParseContent(msg)
		require.NoError(t, err)
		for _, part := range parts {
			_, ok := codersdk.DecodeChatInlineComment(part)
			require.False(t, ok, "the model reads the summary in place of the comment")
		}
	}

	var found bool
	for _, msg := range chatMessages(ctx, t, db, chat.ID) {
		if msg.Role != database.ChatMessageRoleUser || msg.Compressed {
			continue
		}
		parts, err := chatprompt.ParseContent(msg)
		require.NoError(t, err)
		for _, part := range parts {
			decoded, ok := codersdk.DecodeChatInlineComment(part)
			if !ok {
				continue
			}
			found = true
			require.Equal(t, payload, decoded, "the stored comment keeps its exact quote")
			require.Equal(t, comment.Text, part.Text, "the stored fallback quotes the span without the source")
		}
	}
	require.True(t, found, "the comment is still stored after compaction")
}
