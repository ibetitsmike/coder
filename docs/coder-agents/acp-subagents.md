---
title: Configure ACP subagents
description: Configure external coding agents in your workspace and delegate Coder Agents tasks to them through ACP.
state: [early access]
---

As a developer, you can use Agent Client Protocol (ACP) subagents to delegate parts of a Coder Agents task to external coding agents in your workspace.
A harness, such as Codex or Claude Code, is a program that runs an external coding agent.
An ACP adapter launches the harness and connects it to Coder through the [Agent Client Protocol](https://agentclientprotocol.com/).

## Prerequisites

ACP subagents are experimental.
Your deployment administrator must include `chat-acp-subagents` in the `CODER_EXPERIMENTS` environment variable or the `coder server --experiments` list.

You need a running workspace attached to your chat.
ACP subagents are available in the main chat in execute mode.
They aren't available in plan mode or to Coder Agents subagents.

## Configure a harness

Configure harnesses inside the workspace where you want the subagents to run.
This example uses Claude Code, but the steps for other harnesses are similar.
Visit the [ACP registry](https://agentclientprotocol.com/registry) to explore other available harnesses.

1. Install the harness and its ACP adapter in your workspace.

   For Claude Code, use the [Claude Agent SDK ACP adapter](https://github.com/zed-industries/claude-agent-acp) and its installation instructions.
   The example configuration uses the adapter's `claude-agent-acp` executable.

1. Authenticate the harness in the workspace using its own authentication instructions.

   ACP subagents use the harness's credentials, independently of the providers configured for Coder Agents.
   The workspace needs network access to the harness's model provider.

1. Create the `~/.coder/acp` directory in the workspace user's home directory.
1. Add a file named `claude.json` to that directory with the following content:

   ```json
   {
     "display_name": "Claude Code",
     "command": "claude-agent-acp"
   }
   ```

   The command must start the ACP adapter, which launches the harness.
   The adapter executable must be available to the workspace agent.
   Use an absolute executable path if the adapter isn't on the workspace agent's `PATH`.

Each `.json` file directly inside `~/.coder/acp/` configures one harness.
The filename without `.json` is the harness identifier (for example, `claude`).
Files in subdirectories aren't loaded.

| Field          | Description                                                                   |
|----------------|-------------------------------------------------------------------------------|
| `command`      | Required shell command that starts the ACP adapter.                           |
| `display_name` | Optional name shown in subagent activity. Defaults to the harness identifier. |
| `enabled`      | Optional switch. Defaults to `true`. Set to `false` to turn off the harness.  |

ACP subagents use the harness's own tools and configuration.
They don't inherit the chat's Model Context Protocol (MCP) servers.
Coder automatically approves tool permission requests received through the adapter.

## Check the context popup

You can find the harnesses available to your agent in the context popup.
Open the context usage indicator in the chat composer.
The **ACP** section lists available harnesses by identifier, grouped under their configuration directory.

![Chat message box with the agents-workspace workspace attached and an open context popup listing the claude-code and codex harnesses under ACP.](../images/guides/ai-agents/acp-context-popup.png)

Coder discovers harnesses after workspace startup scripts finish and checks for configuration changes every 30&nbsp;seconds.
The harness list updates automatically in existing chats when Coder detects a change.
You don't need to restart the workspace after you edit a harness configuration.

## Delegate a task

In execute mode, send a message that names the harness and the task you want to delegate.
For example:

```txt
Use the claude ACP subagent to review the authentication changes.
```

![Chat showing expanded ACP spawn and wait entries for Claude Code, including the delegated task, subagent messages, and tool activity.](../images/guides/ai-agents/acp-delegation.png)

## Start a chat with an ACP agent

A request that creates a chat can start an ACP agent as the first action.
The server makes the call, so no model decides whether to use the agent.

Your deployment administrator must turn on the `fork-acp-launch` experiment in addition to `chat-acp-subagents`.
A fork experiment isn't safe for production use and can change or be removed at any time.

Send `acp_launch` to `POST /api/v2/chats` with the ID of a running workspace:

```sh
curl -X POST https://coder.example.com/api/v2/chats \
  -H "Coder-Session-Token: $CODER_SESSION_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{
    "organization_id": "<organization-id>",
    "workspace_id": "<workspace-id>",
    "acp_launch": {
      "version": 1,
      "agent": "claude",
      "prompt": "Review the authentication changes.",
      "wait": "result"
    }
  }'
```

| Field               | Description                                                                                |
|---------------------|--------------------------------------------------------------------------------------------|
| `version`           | Required. Must be `1`.                                                                     |
| `agent`             | Required harness identifier.                                                               |
| `prompt`            | Required task, up to 32&nbsp;KiB of text. It becomes the first message of the chat.        |
| `wait`              | Required. `none` or `result`.                                                              |
| `config`            | Optional harness options, such as `{"model": "<model>"}`.                                  |
| `working_directory` | Optional absolute path in the workspace. Defaults to the directory of the workspace agent. |

Leave `content` empty.
The request fails if `content` has text, files, or images.

The request returns when the chat exists, before the agent starts:

- With `none`, the turn ends after the launch and no model runs.
  Nothing tells you when the agent finishes.
  Send a message to ask for the result.
- With `result`, the chat waits up to 30 minutes for the agent, and then the model answers from the result.
  If the agent fails or the time runs out, the model answers from that.
  A message that you send during the wait doesn't end it, and the model gets that message after the agent finishes.
- If the agent doesn't start, the chat ends in an error that says why.

### When the request is refused

A refused request creates no chat and starts no agent.

| Status | Cause                                                                                                                                                   | What to do                                                                     |
|--------|---------------------------------------------------------------------------------------------------------------------------------------------------------|--------------------------------------------------------------------------------|
| `400`  | A field is wrong, the chat has no workspace that you can use, it is in plan mode, its agent type has no ACP tools, or the harness is unknown or broken. | Correct the request. The error lists the harness identifiers that you can use. |
| `403`  | One of the two experiments is off.                                                                                                                      | Ask your deployment administrator.                                             |
| `409`  | The workspace is stopped or building, its agent isn't connected, its startup scripts still run, or it hasn't reported its harnesses yet.                | Start the workspace or wait, then send the request again.                      |

A harness that you turned off with `enabled` looks the same as an unknown one, because the workspace doesn't report it.
The server doesn't queue the request, and each repeated request creates another chat.

### Limits of a launch

- If you stop the chat, the ACP agent can keep running in the workspace.
  If you stop it during the launch, the chat doesn't show the session ID.
- If you edit the first message, the edit removes the launch.
  The new turn goes to the model and starts no ACP agent.
- If the server and the workspace agent both restart before the chat stores the result of the launch, a second session can start.
  The first one ends with its workspace agent.
- A stop hook that returns context for the model can add a model step, also with `none`.
- The limits on how many chats and workspaces agents create don't count ACP sessions.

## ACP subagent tools

The main agent can use these tools when an ACP harness is available in the workspace attached to your chat.

### `acp_spawn_agent`

Starts a subagent with a configured harness in your workspace and sends it the delegated task.
Adapters usually expose options that the main agent can configure, such as the model or operating mode.
The available options depend on the harness and ACP adapter.

### `acp_wait_agent`

Waits for a subagent's current turn to finish and returns its text reply to the main agent.
While it waits, the chat streams the subagent's messages and tool activity.
A timeout or canceled wait leaves the subagent running.

### `acp_message_agent`

Sends a follow-up message to an idle subagent, starting another turn in the same session.
Subagents that are still working reject new messages.

### `acp_interrupt_agent`

Requests cancellation of a subagent's current turn.
The main agent uses `acp_wait_agent` to confirm when the subagent stops.

## Troubleshooting

If a harness doesn't load as expected, check the [workspace agent logs](../admin/monitoring/logs.md#workspace-logs) for errors.
