package chatd

// This file is fork code: the fork-child-defaults experiment. A general or
// explore child that no explicit model and no model override sets runs on the
// parent turn's model with the parent turn's reasoning effort. Upstream the
// child gets no effort, so it falls back to the model default even when the
// user picked another effort for the parent. The effort is copied only onto
// the parent turn's own model, so it never lands on a model it was not chosen
// for, and the model call still clamps it to the model's maximum.

import (
	"github.com/google/uuid"

	"github.com/coder/coder/v2/coderd/database"
	"github.com/coder/coder/v2/codersdk"
)

func (p *Server) childDefaultsEnabled() bool {
	return p.experiments.Enabled(codersdk.ExperimentForkChildDefaults)
}

// forkChildTurnDefaults returns the options of a general child that no
// explicit model and no model override sets: the parent turn's model and
// effort. With the experiment off it returns no options, so the child keeps
// the parent's last model and the model default effort.
func (p *Server) forkChildTurnDefaults(turnParent database.Chat, currentModelConfigID uuid.UUID) childSubagentChatOptions {
	if !p.childDefaultsEnabled() || currentModelConfigID == uuid.Nil {
		return childSubagentChatOptions{}
	}
	return childSubagentChatOptions{
		modelConfigIDOverride:   &currentModelConfigID,
		reasoningEffortOverride: chatRequestedEffort(turnParent),
	}
}

// forkExploreTurnEffort returns the effort of an explore child that no
// explicit model sets. A resolved model override keeps its own effort. With
// no override the child runs on the parent turn's model, so it takes the
// parent turn's effort.
func (p *Server) forkExploreTurnEffort(turnParent database.Chat, resolvedModelConfigID uuid.UUID, resolvedReasoningEffort *string) *string {
	if !p.childDefaultsEnabled() || resolvedModelConfigID != uuid.Nil {
		return resolvedReasoningEffort
	}
	return chatRequestedEffort(turnParent)
}
