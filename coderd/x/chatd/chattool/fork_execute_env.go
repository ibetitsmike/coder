package chattool

// This file is fork code for the fork-command-model-env experiment: it puts
// the model of the turn in the environment of each command that the execute
// tool starts. execute.go calls forkExecuteDescription and
// forkAddModelEnv. Upstream does not have it.

// The environment variables that name the model of the turn that started a
// command.
const (
	ForkEnvChatModel           = "CODER_CHAT_MODEL"
	ForkEnvChatModelProvider   = "CODER_CHAT_MODEL_PROVIDER"
	ForkEnvChatReasoningEffort = "CODER_CHAT_REASONING_EFFORT"
)

// forkModelEnvGuidance tells the model about the variables. It names no
// values, so the tool description stays the same across model switches.
const forkModelEnvGuidance = "Each command gets the model of the turn that starts it in " +
	ForkEnvChatModel + " (the model ID), " +
	ForkEnvChatModelProvider + " (the provider family, such as anthropic or openai) and " +
	ForkEnvChatReasoningEffort + " (the reasoning effort, empty when the turn uses none). " +
	"A background command keeps the values it started with. " +
	"Read them, for example in a commit trailer, instead of guessing the model."

// ForkCommandModelEnv returns the environment that names model, provider and
// reasoning effort. An empty effort stays in the map, so a command sees the
// variable set to the empty string rather than a value from elsewhere.
func ForkCommandModelEnv(model, provider, effort string) map[string]string {
	return map[string]string{
		ForkEnvChatModel:           model,
		ForkEnvChatModelProvider:   provider,
		ForkEnvChatReasoningEffort: effort,
	}
}

// forkExecuteDescription adds the guidance to description when options carry
// a model environment.
func forkExecuteDescription(description string, options ExecuteOptions) string {
	if options.ForkModelEnv == nil {
		return description
	}
	return description + " " + forkModelEnvGuidance
}

// forkAddModelEnv copies the model environment of options into env.
func forkAddModelEnv(env map[string]string, options ExecuteOptions) {
	for key, value := range options.ForkModelEnv {
		env[key] = value
	}
}
