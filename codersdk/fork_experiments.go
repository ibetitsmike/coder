package codersdk

// This file is fork code: it registers the fork-only experiments so upstream
// files never need to list them. Add a fork experiment here instead of editing
// ExperimentsKnown in deployment.go.

// ForkExperiments are the experiments that exist only in this fork. Each one
// is named "fork-<feature>", which keeps a fork experiment from colliding with
// an upstream experiment name now or after a sync. Every fork feature sits
// behind one of these experiments, so a deployment with no fork experiment
// enabled behaves exactly like upstream.
var ForkExperiments = Experiments{
	ExperimentForkChatTodos,
	ExperimentForkNestedSubagents,
	ExperimentForkAgentDefinitions,
	ExperimentForkSubagentIsolation,
	ExperimentForkChatWakeups,
	ExperimentForkPluginPacks,
	ExperimentForkPinnedSkills,
	ExperimentForkWorkflows,
	ExperimentForkFamilyMessages,
	ExperimentForkHTMLAttachments,
	ExperimentForkTokenBudget,
	ExperimentForkViewImage,
	ExperimentForkContextCache,
	ExperimentForkContextHashRows,
	ExperimentForkCursorSkills,
	ExperimentForkAPNsPush,
	ExperimentForkSandboxProvisioner,
	ExperimentForkCompactionRecovery,
	ExperimentForkTaskTool,
	ExperimentForkToolOrdering,
	ExperimentForkChatScratch,
	ExperimentForkSpawnFailures,
	ExperimentForkChildDefaults,
	ExperimentForkChildMemory,
	ExperimentForkCommandModelEnv,
}

// ExperimentForkChatTodos enables the todo_write and todo_read chat tools and
// the chat todo list.
const ExperimentForkChatTodos Experiment = "fork-chat-todos"

// ExperimentForkNestedSubagents lets general subagents spawn their own
// subagents up to the maximum subagent depth.
const ExperimentForkNestedSubagents Experiment = "fork-nested-subagents"

// ExperimentForkAgentDefinitions lets spawn_agent use the custom agent types
// that workspace agent definition files declare.
const ExperimentForkAgentDefinitions Experiment = "fork-agent-definitions"

// ExperimentForkSubagentIsolation lets spawn_agent run a child in its own git
// worktree.
const ExperimentForkSubagentIsolation Experiment = "fork-subagent-isolation"

// ExperimentForkChatWakeups lets chats schedule their own wake-ups: the
// schedule_wakeup and wait_for_events tools, /loop, and the wake-up worker.
const ExperimentForkChatWakeups Experiment = "fork-chat-wakeups"

// ExperimentForkPluginPacks enables plugin packs: workspace pack discovery with
// manifest-honored skills and agents, installed packs, and (in later PRs)
// their rules and surfacing controls.
const ExperimentForkPluginPacks Experiment = "fork-plugin-packs"

// ExperimentForkPinnedSkills lets a user pin skills to a chat, so chatd puts
// their bodies in the prompt of every turn until they are unpinned.
const ExperimentForkPinnedSkills Experiment = "fork-pinned-skills"

// ExperimentForkWorkflows enables the run_workflow and await_workflow tools
// for root chats: a Starlark script runs sub-agent steps and combines their
// results (fork PR 1a ships the report tool and step plumbing).
const ExperimentForkWorkflows Experiment = "fork-workflows"

// ExperimentForkFamilyMessages lets a chat message its parent, siblings and
// other chats in its family with the message_family_chat tool.
const ExperimentForkFamilyMessages Experiment = "fork-family-messages"

// ExperimentForkHTMLAttachments renders an HTML file that a chat attaches in
// a sandboxed viewer, from which a click can send a message to the chat.
const ExperimentForkHTMLAttachments Experiment = "fork-html-attachments"

// ExperimentForkTokenBudget gives chats token-budget context windows: the
// notes tool keeps a checkpoint, and a chat starts a new context window from
// it instead of summarizing its history.
const ExperimentForkTokenBudget Experiment = "fork-token-budget"

// ExperimentForkViewImage enables the view_image chat tool, which loads a PNG,
// JPEG, GIF or WebP file from the workspace into the model's context.
const ExperimentForkViewImage Experiment = "fork-view-image"

// ExperimentForkContextCache lets workspace agents reuse a resolved context
// snapshot across reconnects while their file watcher proves that nothing
// changed, instead of resolving the context in full on every reconnect.
const ExperimentForkContextCache Experiment = "fork-context-cache"

// ExperimentForkContextHashRows lets workspace agents send a context resource
// whose body coderd already stores as a digest only, so a push after one file
// changed carries one body instead of every body.
const ExperimentForkContextHashRows Experiment = "fork-context-hash-rows"

// ExperimentForkCursorSkills lets workspace agents discover skills under the
// Cursor convention .cursor/skills of each scan root, alongside the other
// skill container conventions.
const ExperimentForkCursorSkills Experiment = "fork-cursor-skills"

// ExperimentForkAPNsPush sends the chat pushes that web push sends to the
// iOS app over APNs too, and serves the routes that register its devices.
// It needs the --chat-apns-* key options.
const ExperimentForkAPNsPush Experiment = "fork-apns-push"

// ExperimentForkSandboxProvisioner enables the experimental native sandbox
// provisioner: template versions with the sandbox provisioner type and the
// built-in sandbox daemon.
const ExperimentForkSandboxProvisioner Experiment = "fork-sandbox-provisioner"

// ExperimentForkCompactionRecovery lets compaction recover when the summary
// stream spends its whole output cap on reasoning and returns no summary
// text: the summary call retries once with reasoning at low effort.
const ExperimentForkCompactionRecovery Experiment = "fork-compaction-recovery"

// ExperimentForkTaskTool adds the Task tool, a Cursor Task alias that maps
// onto spawn_agent, wait_agent and message_agent, when the chat has
// spawn_agent.
const ExperimentForkTaskTool Experiment = "fork-task-tool"

// ExperimentForkToolOrdering runs the subagent tool calls of one step that
// name the same child in call order, so wait_agent after message_agent waits
// for the reply to that message, and a failed message is reported as a
// failure.
const ExperimentForkToolOrdering Experiment = "fork-tool-ordering"

// ExperimentForkChatScratch gives each chat its own scratch directory in the
// workspace and points TMPDIR of the commands that the chat runs at it, so
// chats that share a workspace do not overwrite each other's temporary files.
const ExperimentForkChatScratch Experiment = "fork-chat-scratch"

// ExperimentForkSpawnFailures makes a failed builtin spawn_agent call return a
// structured JSON error to the model: a stable code, a safe message, whether a
// retry can succeed, the field or limit at fault and a next step.
const ExperimentForkSpawnFailures Experiment = "fork-spawn-failures"

// ExperimentForkChildDefaults runs a general or explore child that no
// explicit model and no model override sets on the parent turn's model and
// reasoning effort, so the child keeps an effort the user picked for the
// parent instead of falling back to the model's default effort.
const ExperimentForkChildDefaults Experiment = "fork-child-defaults"

// ExperimentForkChildMemory gives a child chat read-only access to the root
// chat's project memory: the memory index and read_memory, when the child's
// owner can use the project and no spawn, agent type or ancestor opted out.
const ExperimentForkChildMemory Experiment = "fork-child-memory"

// ExperimentForkCommandModelEnv sets the model name, provider and reasoning
// effort of the turn in the environment of each command that the execute
// tool starts, so a hook or script can attribute work to the model.
const ExperimentForkCommandModelEnv Experiment = "fork-command-model-env"

// forkExperimentDisplayNames names the fork experiments whose title-cased
// names read wrong, such as "Html".
var forkExperimentDisplayNames = map[Experiment]string{
	ExperimentForkHTMLAttachments: "Fork HTML Attachments",
	ExperimentForkAPNsPush:        "Fork APNs Push",
}

// forkExperimentDisplayName returns the display name of a fork experiment
// that has one. Experiment.DisplayName calls it first.
func forkExperimentDisplayName(e Experiment) (string, bool) {
	name, ok := forkExperimentDisplayNames[e]
	return name, ok
}

// init adds the fork experiments to the known list so the CLI flag, the
// deployment config and the experiment evaluator accept them the same way they
// accept upstream experiments. Package variables initialize before init
// functions, so ExperimentsKnown is already populated here.
func init() {
	ExperimentsKnown = append(ExperimentsKnown, ForkExperiments...)
}
