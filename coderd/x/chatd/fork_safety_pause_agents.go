package chatd

// This file is what other agents hear of a chat in the safety pause. They
// cannot continue it, so no text asks them to. Without the experiment they hear
// the same as of any other error.

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/codersdk"
)

const (
	// safetyPauseAdvice ends the last error of a paused chat. It is for the
	// user.
	safetyPauseAdvice = " Send a message to say how to go on."
	safetyPauseAgents = " Only the user can continue it, in its own chat. A message from you waits in its queue until then. " +
		"Do not wait for it or repeat its task: tell the user that it is paused, and do other work or end your turn."
)

// safetyPauseReason returns the last error of a paused chat without the advice
// for the user, or "" for a chat that has another error.
func safetyPauseReason(chat database.Chat) string {
	var lastError codersdk.ChatError
	if json.Unmarshal(chat.LastError.RawMessage, &lastError) != nil || lastError.Kind != codersdk.ChatErrorKindSafetyPause {
		return ""
	}
	return strings.TrimSuffix(lastError.Message, safetyPauseAdvice)
}

// safetyPauseNotice tells another agent why chat is paused and what to do, or
// is "" when chat is not paused.
func (p *Server) safetyPauseNotice(chat database.Chat) string {
	if !p.safetyPaused(chat) {
		return ""
	}
	return safetyPauseReason(chat) + safetyPauseAgents
}

// forkAwaitErrorResult is the wait_agent result for a child in error.
func (p *Server) forkAwaitErrorResult(statusErr *subagentStatusError) subagentAwaitResult {
	result := subagentAwaitStatusErrorResult(statusErr)
	if notice := p.safetyPauseNotice(statusErr.chat); notice != "" {
		result.LastError = notice
	}
	return result
}

// forkMessageAgentResult is subagentChatResult with a notice for a message that
// waits for the user. The fields are in sorted JSON key order.
func (p *Server) forkMessageAgentResult(chat database.Chat) any {
	notice := p.safetyPauseNotice(chat)
	if notice == "" {
		return subagentChatResult(chat)
	}
	return struct {
		ChatID string `json:"chat_id"`
		Notice string `json:"notice"`
		Status string `json:"status"`
		Title  string `json:"title"`
		Type   string `json:"type"`
	}{chat.ID.String(), notice, string(chat.Status), chat.Title, subagentTypeFromChat(chat)}
}

// childDoneText is the event of a child that wait_for_events watched.
func (p *Server) childDoneText(child database.Chat) string {
	if notice := p.safetyPauseNotice(child); notice != "" {
		return fmt.Sprintf("Child agent %q (%s) did not finish. %s", child.Title, child.ID, notice)
	}
	return fmt.Sprintf("Child agent %q (%s) is done with status %s.", child.Title, child.ID, child.Status)
}

// stepFailureReason says why the chat of a workflow step failed. The user
// cannot message a step, so a paused one fails like after any other error.
func (p *Server) stepFailureReason(statusErr *subagentStatusError) string {
	if reason := safetyPauseReason(statusErr.chat); p.runawayGuard != nil && reason != "" {
		return reason
	}
	return statusErr.reason
}
