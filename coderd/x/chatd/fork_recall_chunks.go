package chatd

// This file is fork code: it cuts the text of a chat into the excerpts of the
// recall index (fork-chat-recall experiment). See "Chat recall index" in
// ARCHITECTURE.md.

import (
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/coderd/x/chatd/chatprompt"
	"github.com/coder/coder/v2/coderd/x/forksecrets"
	"github.com/coder/coder/v2/codersdk"
)

const (
	// recallPieceRunes is the most text of one message that is embedded at
	// once. A longer message is cut into pieces.
	recallPieceRunes = 1500
	// recallChunkRunes is the most text of one excerpt.
	recallChunkRunes = 2400
	// recallMinChunkRunes is the text an excerpt needs before a topic shift
	// ends it, so a short exchange stays with what follows it.
	recallMinChunkRunes = 400
	// recallTopicDistance is the cosine distance between two neighboring
	// pieces that counts as a topic shift. It is the 85th percentile of the
	// distances that Qwen3-Embedding-0.6B gave on real chats. With a model
	// whose distances differ, excerpts get longer or shorter, up to
	// recallChunkRunes.
	recallTopicDistance = 0.55
	// recallSessionGap is the idle time that starts a new session in a chat.
	recallSessionGap = 2 * time.Hour
)

// recallPiece is a part of the text of one message.
type recallPiece struct {
	messageID int64
	// index counts the pieces of the message from 0.
	index int32
	role  database.ChatMessageRole
	at    time.Time
	text  string
}

// recallPieces returns the pieces of a message that belong in the index, with
// credentials redacted. It returns none for text that neither the user typed
// nor the assistant answered: messages of automations, other chats and
// wake-ups. wakeupPrompts are the prompts of the chat's wake-ups.
func recallPieces(msg database.ChatMessage, wakeupPrompts []string) []recallPiece {
	if msg.AutomationID.Valid || (msg.Role != database.ChatMessageRoleUser && msg.Role != database.ChatMessageRoleAssistant) {
		return nil
	}
	parts, err := chatprompt.ParseContent(msg)
	if err != nil {
		// The transcript cannot show such a message either.
		return nil
	}
	var texts []string
	for _, part := range parts {
		if part.Type != codersdk.ChatMessagePartTypeText || part.Audience == codersdk.ChatPartAudienceModel {
			continue
		}
		if msg.Role == database.ChatMessageRoleUser && part.Origin != "" && part.PartOrigin() != codersdk.ChatPartOriginUser {
			continue
		}
		if text := strings.TrimSpace(part.Text); text != "" {
			texts = append(texts, text)
		}
	}
	text := strings.Join(texts, "\n\n")
	if text == "" || (msg.Role == database.ChatMessageRoleUser && recallServerSent(text, wakeupPrompts)) {
		return nil
	}
	// Redact before cutting, so no credential is split between two pieces.
	runes := []rune(forksecrets.Redact(text))
	pieces := make([]recallPiece, 0, len(runes)/recallPieceRunes+1)
	for piece := range slices.Chunk(runes, recallPieceRunes) {
		pieces = append(pieces, recallPiece{
			messageID: msg.ID,
			index:     int32(len(pieces)), // #nosec G115 - a message has far fewer pieces.
			role:      msg.Role,
			at:        msg.CreatedAt,
			text:      string(piece),
		})
	}
	return pieces
}

// recallServerSent reports whether the server sent the text of a user message.
// Parts record that only with the fork-versioned-parts experiment, so this
// recognizes the text of older messages and of deployments without it.
func recallServerSent(text string, wakeupPrompts []string) bool {
	if strings.HasPrefix(text, familyMessageEnvelopePrefix) ||
		strings.HasPrefix(text, defaultPullRequestWaitPrompt) ||
		strings.HasPrefix(text, defaultWaitForEventsPrompt) {
		return true
	}
	return slices.ContainsFunc(wakeupPrompts, func(prompt string) bool {
		prompt = strings.TrimSpace(prompt)
		return prompt != "" && strings.HasPrefix(text, prompt)
	})
}

// recallChunk is an excerpt: neighboring pieces of one session.
type recallChunk struct {
	messageIDs       []int64
	firstPiece       int32
	sessionStartedAt time.Time
	startedAt        time.Time
	endedAt          time.Time
	content          string
}

// recallChunker groups pieces into excerpts, in order. An excerpt depends only
// on its own pieces and the one after it, so cutting can go on from the start
// of any earlier excerpt.
type recallChunker struct {
	// sessionStartedAt and lastAt are the session and the time of the last
	// piece. Set both to go on from an earlier excerpt.
	sessionStartedAt time.Time
	lastAt           time.Time

	open    *recallChunk
	content strings.Builder
	runes   int
	last    []float32
}

// add adds a piece with its embedding and returns the excerpt that it ended,
// if any.
func (c *recallChunker) add(piece recallPiece, embedding []float32) *recallChunk {
	newSession := c.lastAt.IsZero() || piece.at.Sub(c.lastAt) > recallSessionGap
	runes := utf8.RuneCountInString(piece.text)
	var done *recallChunk
	if c.open != nil && (newSession ||
		c.runes+runes > recallChunkRunes ||
		(c.runes >= recallMinChunkRunes && recallDistance(c.last, embedding) > recallTopicDistance)) {
		done = c.flush()
	}
	if newSession {
		c.sessionStartedAt = piece.at
	}
	if c.open == nil {
		c.open = &recallChunk{firstPiece: piece.index, sessionStartedAt: c.sessionStartedAt, startedAt: piece.at}
	}
	if !slices.Contains(c.open.messageIDs, piece.messageID) {
		c.open.messageIDs = append(c.open.messageIDs, piece.messageID)
	}
	if c.content.Len() > 0 {
		_ = c.content.WriteByte('\n')
	}
	_, _ = c.content.WriteString("[" + string(piece.role) + "] " + piece.text)
	c.runes += runes
	c.open.endedAt = piece.at
	c.last, c.lastAt = embedding, piece.at
	return done
}

// flush ends the open excerpt and returns it, or nil without one.
func (c *recallChunker) flush() *recallChunk {
	done := c.open
	if done != nil {
		done.content = c.content.String()
	}
	c.open, c.runes = nil, 0
	c.content.Reset()
	return done
}

// recallDistance is the cosine distance of two unit vectors.
func recallDistance(a, b []float32) float32 {
	var dot float32
	for i := range min(len(a), len(b)) {
		dot += a[i] * b[i]
	}
	return 1 - dot
}
