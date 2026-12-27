package chatstate

// This file is fork code: it keeps messages in the queue while a chat is in
// the safety pause of the fork-runaway-guard experiment.

import (
	"github.com/coder/coder/v2/coderd/database"
)

// forkHoldMessage queues the message of input and leaves chat, which must be
// in error, as it is. Nothing starts a turn for the queue of a chat in error.
func (tx *Tx) forkHoldMessage(chat database.Chat, queuedCount int64, input SendMessageInput) (SendMessageResult, error) {
	if queuedCount >= int64(input.MaxQueueSize) {
		return SendMessageResult{}, &MessageQueueFullError{Max: int64(input.MaxQueueSize)}
	}
	return tx.queueMessage(chat, input)
}
