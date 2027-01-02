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
	ExperimentForkMCPSchemaCompat,
	ExperimentForkChatScratch,
	ExperimentForkSecretWarnings,
	ExperimentForkVersionedParts,
	ExperimentForkModelPreferences,
	ExperimentForkDashboardGuide,
	ExperimentForkChatRecall,
	ExperimentForkChildDefaults,
	ExperimentForkSpawnFailures,
	ExperimentForkMCPAvailability,
	ExperimentForkChildMemory,
	ExperimentForkProjectTemplates,
	ExperimentForkCommandModelEnv,
	ExperimentForkChatStoredFiles,
	ExperimentForkWorkspaceReuse,
	ExperimentForkRunawayGuard,
	ExperimentForkChatActivity,
	ExperimentForkACPLaunch,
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

// ExperimentForkMCPSchemaCompat sends each MCP tool to the model with an
// input schema the provider accepts, with local $ref pointers inlined. A tool
// whose schema cannot be converted is left out of the step, and the user sees
// a notice that names it.
const ExperimentForkMCPSchemaCompat Experiment = "fork-mcp-schema-compat"

// ExperimentForkChatScratch gives each chat its own scratch directory in the
// workspace and points TMPDIR of the commands that the chat runs at it, so
// chats that share a workspace do not overwrite each other's temporary files.
const ExperimentForkChatScratch Experiment = "fork-chat-scratch"

// ExperimentForkSecretWarnings scans chat text in the browser for values that
// look like credentials, such as cloud keys, tokens and private keys. A match
// is highlighted, the draft is not saved, a large paste stays inline instead
// of becoming an attachment, and sending asks for Edit or Send anyway.
const ExperimentForkSecretWarnings Experiment = "fork-secret-warnings"

// ExperimentForkVersionedParts makes the server record the origin of every
// chat message part it inserts, such as the user, an automation or another
// chat, so the model prompt marks content that isn't the user's.
const ExperimentForkVersionedParts Experiment = "fork-versioned-parts"

// ExperimentForkModelPreferences lets a user favorite or hide models in the
// model picker, stored per user so the choice follows them across devices.
// It changes only what the picker shows, never which models a user may use
// or which model a chat runs on.
const ExperimentForkModelPreferences Experiment = "fork-model-preferences"

// ExperimentForkDashboardGuide adds the dashboard guide: a panel that answers
// how-to questions about the dashboard with a configured chat model, points
// at the real controls, and runs a flow only after the user confirms it.
const ExperimentForkDashboardGuide Experiment = "fork-dashboard-guide"

// ExperimentForkChatRecall indexes excerpts of each user's own chats with an
// embedding model, in the organizations that chose one, so that later chats
// can find them.
const ExperimentForkChatRecall Experiment = "fork-chat-recall"

// ExperimentForkChildDefaults runs a general or explore child that no
// explicit model and no model override sets on the parent turn's model and
// reasoning effort, so the child keeps an effort the user picked for the
// parent instead of falling back to the model's default effort.
const ExperimentForkChildDefaults Experiment = "fork-child-defaults"

// ExperimentForkSpawnFailures makes a failed spawn_agent call return JSON with
// a code, whether a retry can succeed and the next step, instead of a text.
const ExperimentForkSpawnFailures Experiment = "fork-spawn-failures"

// ExperimentForkMCPAvailability tells the user and the model which selected
// or required MCP servers did not connect for a turn, and why, while the
// tools of the healthy servers stay usable.
const ExperimentForkMCPAvailability Experiment = "fork-mcp-availability"

// ExperimentForkChildMemory lets a child agent use the memory of its root
// chat's project, unless the spawn or the agent definition opts out. A child
// can also change it, except in explore and plan mode. The experiment also
// gives every chat that can change memory, root chats included, edit_memory.
const ExperimentForkChildMemory Experiment = "fork-child-memory"

// ExperimentForkProjectTemplates applies the template limit and the default
// template of a chat project to the workspaces that its chats create.
const ExperimentForkProjectTemplates Experiment = "fork-project-templates"

// ExperimentForkCommandModelEnv puts the model, the provider type and the
// reasoning effort of a chat step in the environment of its commands.
const ExperimentForkCommandModelEnv Experiment = "fork-command-model-env"

// ExperimentForkChatStoredFiles lets the chat file upload accept files that
// the model cannot read: other media types, and files over 10 MiB up to a
// maximum that an admin sets. An agent can save such a file from a message into
// the workspace.
const ExperimentForkChatStoredFiles Experiment = "fork-chat-stored-files"

// ExperimentForkWorkspaceReuse lets a chat find the existing workspaces that
// it can use instead of a new one.
const ExperimentForkWorkspaceReuse Experiment = "fork-workspace-reuse"

// ExperimentForkRunawayGuard limits how many chats and workspaces agents and
// automations create in an hour, and counts repeated tool calls.
const ExperimentForkRunawayGuard Experiment = "fork-runaway-guard"

// ExperimentForkChatActivity reports what an idle chat still waits for: active
// child agents, background commands and questions of child agents.
const ExperimentForkChatActivity Experiment = "fork-chat-activity"

// ExperimentForkACPLaunch lets a request that creates a chat start an ACP
// agent as the first action. It needs chat-acp-subagents too.
const ExperimentForkACPLaunch Experiment = "fork-acp-launch"

// forkExperimentDisplayNames names the fork experiments whose title-cased
// names read wrong, such as "Html".
var forkExperimentDisplayNames = map[Experiment]string{
	ExperimentForkHTMLAttachments: "Fork HTML Attachments",
	ExperimentForkAPNsPush:        "Fork APNs Push",
	ExperimentForkMCPSchemaCompat: "Fork MCP Schema Compat",
	ExperimentForkMCPAvailability: "Fork MCP Availability",
	ExperimentForkACPLaunch:       "Fork ACP Launch",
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
