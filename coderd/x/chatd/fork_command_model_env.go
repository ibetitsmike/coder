package chatd

// This file is fork code: behind the fork-command-model-env experiment each
// command that a chat runs gets the model of its step in the environment. The
// two places that build an execute tool call forkCommandModelEnv: the bash
// call of a CLI turn, and the flat tools of a computer-use chat or a legacy
// flat step.

import (
	"github.com/coder/coder/v2/coderd/x/chatd/chatloop"
	"github.com/coder/coder/v2/codersdk"
)

const (
	forkEnvChatModel           = "CODER_CHAT_MODEL"
	forkEnvChatModelProvider   = "CODER_CHAT_MODEL_PROVIDER"
	forkEnvChatReasoningEffort = "CODER_CHAT_REASONING_EFFORT"
)

// forkCommandModelEnvText tells the model about the variables. It names no
// values, so a model switch does not change the prompt.
const forkCommandModelEnvText = "Each command gets the model ID, the provider type and the reasoning effort of the step that started it in " +
	forkEnvChatModel + ", " + forkEnvChatModelProvider + " and " + forkEnvChatReasoningEffort + ". " +
	"The effort is empty when the step uses none. " +
	"Read them, for example for a commit trailer, instead of guessing your model."

// forkCommandModelEnv returns the environment that names the model of a
// step, or nil while the experiment is off. The provider is the type of the
// configured provider, a fixed word such as anthropic, and never its name,
// endpoint or credentials. A step without an effort sets the variable to the
// empty string, so a command never sees a value from the environment of the
// workspace agent.
func (p *Server) forkCommandModelEnv(model chatloop.StageModel) map[string]string {
	if !p.experiments.Enabled(codersdk.ExperimentForkCommandModelEnv) {
		return nil
	}
	return map[string]string{
		forkEnvChatModel:           model.Model,
		forkEnvChatModelProvider:   model.ProviderType,
		forkEnvChatReasoningEffort: model.Effort,
	}
}

// forkCommandModelEnvGuidance returns the text about the variables for a CLI
// turn whose bash runs commands, or "".
func (p *Server) forkCommandModelEnvGuidance(turn *forkCLITurn) string {
	if !p.experiments.Enabled(codersdk.ExperimentForkCommandModelEnv) ||
		turn.snap == nil || turn.shell != forkCLIShellReady || !turn.snap.permitsShell() {
		return ""
	}
	return forkCommandModelEnvText
}
