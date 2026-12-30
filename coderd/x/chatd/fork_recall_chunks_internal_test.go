package chatd

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/codersdk"
)

func TestRecallPieces(t *testing.T) {
	t.Parallel()

	origin := func(text string, origin codersdk.ChatPartOrigin) codersdk.ChatMessagePart {
		parts := []codersdk.ChatMessagePart{codersdk.ChatMessageText(text)}
		codersdk.StampChatPartOrigin(parts, origin)
		return parts[0]
	}
	forModel := codersdk.ChatMessageText("only the model sees this")
	forModel.Audience = codersdk.ChatPartAudienceModel
	// Built at run time so no complete token shape sits in the repository.
	token := "ghp" + "_" + strings.Repeat("aB3", 12)

	for _, tc := range []struct {
		name  string
		role  database.ChatMessageRole
		parts []codersdk.ChatMessagePart
		auto  bool
		want  []string
	}{
		{name: "User", role: database.ChatMessageRoleUser, parts: []codersdk.ChatMessagePart{codersdk.ChatMessageText(" use tabs "), codersdk.ChatMessageText("not spaces")}, want: []string{"use tabs\n\nnot spaces"}},
		{name: "Assistant", role: database.ChatMessageRoleAssistant, parts: []codersdk.ChatMessagePart{codersdk.ChatMessageReasoning("hm"), codersdk.ChatMessageText("done")}, want: []string{"done"}},
		{name: "Tool", role: database.ChatMessageRoleTool, parts: []codersdk.ChatMessagePart{codersdk.ChatMessageText("output")}},
		{name: "Automation", role: database.ChatMessageRoleUser, parts: []codersdk.ChatMessagePart{codersdk.ChatMessageText("nightly report")}, auto: true},
		{name: "FamilyMessage", role: database.ChatMessageRoleUser, parts: []codersdk.ChatMessagePart{codersdk.ChatMessageText(familyMessageEnvelopePrefix + `x">hi</agent-message>`)}},
		{name: "DefaultWakeup", role: database.ChatMessageRoleUser, parts: []codersdk.ChatMessagePart{codersdk.ChatMessageText(defaultWaitForEventsPrompt + "\n\nevent")}},
		{name: "WakeupPrompt", role: database.ChatMessageRoleUser, parts: []codersdk.ChatMessagePart{codersdk.ChatMessageText("check the deploy\n\nevent")}},
		{name: "AssistantRepeatsWakeupPrompt", role: database.ChatMessageRoleAssistant, parts: []codersdk.ChatMessagePart{codersdk.ChatMessageText("check the deploy is what I did")}, want: []string{"check the deploy is what I did"}},
		{name: "Origins", role: database.ChatMessageRoleUser, parts: []codersdk.ChatMessagePart{origin("typed", codersdk.ChatPartOriginUser), origin("from an agent", codersdk.ChatPartOriginAgent), origin("from a trigger", codersdk.ChatPartOriginExternal)}, want: []string{"typed"}},
		{name: "ModelOnlyPart", role: database.ChatMessageRoleAssistant, parts: []codersdk.ChatMessagePart{forModel}},
		{name: "Credential", role: database.ChatMessageRoleUser, parts: []codersdk.ChatMessagePart{codersdk.ChatMessageText("log in with " + token + " please")}, want: []string{"log in with [redacted] please"}},
		{name: "CredentialAcrossCut", role: database.ChatMessageRoleUser, parts: []codersdk.ChatMessagePart{codersdk.ChatMessageText(strings.Repeat("é", recallPieceRunes-5) + " " + token)}, want: []string{strings.Repeat("é", recallPieceRunes-5) + " [red", "acted]"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			content, err := chatprompt.MarshalParts(tc.parts)
			require.NoError(t, err)
			msg := database.ChatMessage{
				ID:             7,
				Role:           tc.role,
				Content:        content,
				ContentVersion: chatprompt.CurrentContentVersion,
				AutomationID:   uuid.NullUUID{UUID: uuid.New(), Valid: tc.auto},
			}
			var got []string
			for i, piece := range recallPieces(msg, []string{" ", "check the deploy"}) {
				require.EqualValues(t, 7, piece.messageID)
				require.EqualValues(t, i, piece.index)
				got = append(got, piece.text)
			}
			require.Equal(t, tc.want, got)
		})
	}
}

func TestRecallChunker(t *testing.T) {
	t.Parallel()

	var (
		cats  = []float32{1, 0}
		boats = []float32{0, 1}
		start = time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)
	)
	type step struct {
		message int64
		index   int32
		minute  int
		runes   int
		topic   []float32
	}
	steps := []step{
		{message: 1, minute: 0, runes: 100, topic: cats},
		{message: 2, minute: 1, runes: 100, topic: boats}, // Too early for a topic shift to cut.
		{message: 3, minute: 2, runes: 300, topic: boats},
		{message: 4, minute: 3, runes: 200, topic: cats},             // Topic shift.
		{message: 5, minute: 4, runes: 1500, topic: cats},            // Fits.
		{message: 5, index: 1, minute: 4, runes: 1500, topic: cats},  // Too long.
		{message: 5, index: 2, minute: 4, runes: 10, topic: cats},    // Fits.
		{message: 6, minute: 4 + 120, runes: 10, topic: cats},        // Exactly the gap.
		{message: 7, minute: 4 + 120 + 121, runes: 10, topic: cats},  // A new session.
		{message: 8, minute: 4 + 120 + 122, runes: 10, topic: boats}, // Same session.
	}
	cut := func(c *recallChunker, steps []step) []recallChunk {
		var chunks []recallChunk
		for _, s := range steps {
			if done := c.add(recallPiece{
				messageID: s.message,
				index:     s.index,
				role:      database.ChatMessageRoleUser,
				at:        start.Add(time.Duration(s.minute) * time.Minute),
				text:      strings.Repeat("x", s.runes),
			}, s.topic); done != nil {
				chunks = append(chunks, *done)
			}
		}
		if done := c.flush(); done != nil {
			chunks = append(chunks, *done)
		}
		require.Nil(t, c.flush())
		return chunks
	}

	chunks := cut(&recallChunker{}, steps)
	var ids [][]int64
	for _, chunk := range chunks {
		ids = append(ids, chunk.messageIDs)
	}
	require.Equal(t, [][]int64{{1, 2, 3}, {4, 5}, {5, 6}, {7, 8}}, ids)
	require.Equal(t, "[user] "+strings.Repeat("x", 10)+"\n[user] "+strings.Repeat("x", 10), chunks[3].content)
	require.EqualValues(t, 1, chunks[2].firstPiece)
	require.Equal(t, start, chunks[2].sessionStartedAt)
	require.Equal(t, start.Add(4*time.Minute), chunks[2].startedAt)
	require.Equal(t, start.Add(124*time.Minute), chunks[2].endedAt)
	require.Equal(t, chunks[3].startedAt, chunks[3].sessionStartedAt)

	// A pass goes on from the start of the last stored excerpt, which must
	// cut the rest the same way.
	for i, chunk := range chunks {
		var rest []step
		for _, s := range steps {
			if s.message > chunk.messageIDs[0] || (s.message == chunk.messageIDs[0] && s.index >= chunk.firstPiece) {
				rest = append(rest, s)
			}
		}
		require.Equal(t, chunks[i:], cut(&recallChunker{sessionStartedAt: chunk.sessionStartedAt, lastAt: chunk.startedAt}, rest), "from excerpt %d", i)
	}
}
