package codersdk

// ForkACPLaunchVersion is the value of ForkACPLaunch.Version that the server
// accepts.
const ForkACPLaunchVersion = 1

// ForkACPLaunchWait says whether a chat waits for the ACP agent it launched.
type ForkACPLaunchWait string

const (
	// ForkACPLaunchWaitNone ends the turn after the launch.
	ForkACPLaunchWaitNone ForkACPLaunchWait = "none"
	// ForkACPLaunchWaitResult waits up to 30 minutes for the agent, and then
	// the model answers from the result.
	ForkACPLaunchWaitResult ForkACPLaunchWait = "result"
)

// ForkACPLaunch starts an ACP agent as the first action of a new chat,
// without a model that chooses it.
type ForkACPLaunch struct {
	// Version is the version of this object. It must be 1.
	Version int `json:"version" example:"1"`
	// Agent is the ID of an ACP agent that is configured in the workspace.
	Agent string `json:"agent" example:"codex"`
	// Prompt is the task of the agent, up to 32 KiB. It becomes the first
	// user message of the chat, so `content` must be empty.
	Prompt string `json:"prompt" example:"Review the authentication changes."`
	// Wait is `none` to end the turn after the launch, or `result` to wait
	// for the agent and let the model answer from its result.
	Wait ForkACPLaunchWait `json:"wait" enums:"none,result"`
	// Config sets options that the agent offers, such as its model.
	Config map[string]string `json:"config,omitempty"`
	// WorkingDirectory is an absolute directory in the workspace. It defaults
	// to the directory of the workspace agent.
	WorkingDirectory string `json:"working_directory,omitempty" example:"/home/coder/project"`
}
