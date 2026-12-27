package coderd

// This file is fork code: it turns on the process events that workspace
// agents report for the fork-chat-wakeups experiment. Upstream does not
// have it.

import (
	"github.com/google/uuid"

	"github.com/coder/coder/v2/coderd/agentapi"
	"github.com/coder/coder/v2/coderd/x/chatd"
	"github.com/coder/coder/v2/codersdk"
)

// forkChatProcessEvents returns the agent API options of the process events
// that agents report, nil while the fork-chat-wakeups experiment is off. A
// replica without a chat daemon still records the events, which the
// wake-up sweep of another replica then finds. The output of an event is
// scrubbed of the secret answers of its chat before it is stored.
func (api *API) forkChatProcessEvents() *agentapi.ForkChatProcessEvents {
	if !api.Experiments.Enabled(codersdk.ExperimentForkChatWakeups) {
		return nil
	}
	events := &agentapi.ForkChatProcessEvents{Scrub: chatd.ForkSecretAnswerScrubber(api.Database)}
	if api.chatDaemon != nil {
		events.Poke = func(chatID uuid.UUID) {
			api.chatDaemon.ForkPokeChatWakeups(chatID)
			// A busy chat gets no wake-up yet, but its count changed.
			api.refreshForkChatActivity(chatID, chatID)
		}
	}
	return events
}
