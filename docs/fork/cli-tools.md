# Bash and `coder tool` in Coder Agents chats

This page documents the bash and `coder tool` turns of this fork's `main`.
It is for a user who runs Coder Agents chats, or writes skills and agent instructions for them, and wants to know how a model calls tools in such a turn and what it sees when a call fails.
Like the other pages in `docs/fork`, it isn't in `docs/manifest.json`.

Every chat runs bash turns, except a computer-use chat, which keeps the flat list of tools.
A step that a server from before this mode wrote with a flat tool call runs that call once with the flat tools, and the next step is a bash turn.
Provider web search isn't offered in root chats or child chats, and there is no opt-out.

## What the model sees

In a bash turn, the model gets at most these tools:

| Tool                         | What it does                                                                           |
|------------------------------|----------------------------------------------------------------------------------------|
| `bash`                       | Runs a command. It takes `command` and `description`, and optionally `async_after_ms`. |
| `attach_file`                | Sends a workspace file to the user, or shows the model an image a command rendered.    |
| The provider's computer tool | Stays a tool of its own when the provider runs one for the chat.                       |

The `description` is the label of the call in the chat.
For clients that don't know `bash`, such as an older mobile app, the server also sends it as `model_intent` in the call's `args`.
The stored message and the model's view don't have that field.

Every other tool the chat can use is a `coder tool` command that the model runs inside `bash`.
The chat keeps the same tools as before: agent rules, plan mode, read-only agents and denied tools decide what `coder tool list` lists.
The `execute` tool becomes `bash`, and its `run_in_background` becomes `async_after_ms` 0.
When a model still calls `execute` or a listed tool by its own name, the call doesn't run and no hook fires.
The error names the `bash` form to use instead.

A few tools are not commands:

- `find_tools` is not needed, because `coder tool list` lists every tool, deferred ones included.
- The provider's native web search isn't offered, and a function tool named `web_search` or `computer` isn't a command either.
- A provider tool that the server can't run isn't offered.

## Commands, flags and JSON

`coder tool` is a hidden command of the `coder` binary.
It works only inside a bash call of a chat, through the bridge that the workspace agent opens for that call.
It never uses a Coder login.

- `coder tool list` lists the tools this call can use.
- `coder tool whoami` shows the grant of this call.
- `coder tool <name> --help` shows the flags of one tool.
- `coder tool read_file --path <file>` calls a tool.

Each flag sets one input field.
A repeated flag fills a list, and a boolean field has a `--x` and a `--no-x` flag.
The help lists the required fields, the allowed values of each enum and a section of fields that only `--json` can set.

`--json` sets the whole input, as in `coder tool read_file --json '{"path":"/home/coder/plan.md"}'`.
`--json @file` reads the input from a file, and `--json -` reads it from stdin.
A field flag overrides the same field of `--json`.
`--output json` prints the whole result, as in `coder tool read_file --path <file> --output json`, and `--no-attach` saves the files a tool stores to the chat without showing them to the model.

Results go to stdout. Notices, attachments and errors go to stderr.

| Exit code | Meaning                                                             |
|----------:|---------------------------------------------------------------------|
|         0 | The tool completed.                                                 |
|         1 | The tool failed, was denied or canceled, or its outcome is unknown. |
|         2 | The command line or its input was wrong.                            |

File tools need absolute paths, because a tool doesn't see a `cd` in the script.
Only `--json @file` reads from the script's current directory.

## Scripts and whole calls

When the chat has a workspace that runs, a bash call is a script.
It can call most tools many times, with pipes, variables and loops.

Tools that ask, wait, change the workspace or act beyond the chat run only as a whole bash call.
They include questions, plans, waits, workspace lifecycle, other chats, notifications, project memory, workflows and client tools.
A whole call is one literal `coder tool` command with inline flags, in the foreground, as in `coder tool wait_agent --chat_id <id>`.
It returns the tool's own result, not an exit code.

The server reads a whole call without a shell, so it takes no heredoc, pipe, variable, comment, redirection, `&`, `!` or second command.
A long value goes in single quotes, and an apostrophe inside them is written `'\''`.
To start several children at once, the model sends several bash calls in one step, such as `coder tool spawn_agent --type general --title <title> --prompt <task>`.

A script that runs such a tool fails with `standalone_required`.
A tool the parser can't see in the script, such as one in a variable, fails when it runs, with a message that it must be called on its own.

## Where a script starts

A script starts in the directory of the chat: its git worktree when it has one, else the directory of the workspace agent, or the home directory when the agent has none or it doesn't exist.

When the worktree doesn't exist any more, the script starts in the chat's [scratch directory](./chat-scratch.md) instead, so that a relative path or a `git` command can't reach another checkout.
The first line of the output names both directories:

```text
[coder] The working directory "<worktree>" does not exist, so this command ran in "<scratch directory>".
```

For a command that starts in the background, the same line is in the `note` of the bash result.
Coder Agents doesn't create the worktree again.
Each call checks the directory, so once it exists again, the next script starts there.

A worktree path that exists but isn't a directory, or that the workspace user can't enter, fails the call with an error that names it.
An older workspace agent fails both calls without naming the directory, and a restart of the workspace updates it.

## Files and images

`attach_file` stays a tool of its own, and in a script `coder tool attach_file --path <file>` does the same.

- One bash call stores at most 8 files, from all of its `coder tool` calls.
  A call past that stores no file, and its error says to store the rest from another bash call.
- The bash result names each file that its calls stored.
- An attached image is shown to the model.
  When the image can't be shown, the bash result says why.
- A whole call of a tool that returns an image shows the image to the model.
  A script gets only a notice that the tool returned an image, which says to run the tool as a whole bash call to see it.

## Turns without a shell

A turn has no shell when the chat has no workspace, when the workspace is stopped, building or failed to build, or when the agent can't run `execute`, as with a read-only agent.
`bash` then runs only one literal `coder tool` command, and its description says so.
The server runs that command itself.
It takes no pipe, variable, `--json -`, `@file` or `async_after_ms`.

A chat without a workspace can still pick a template and create one:

1. `coder tool list_templates --query <terms>` lists the templates.
1. `coder tool read_template --template_id <id>` shows one.
1. `coder tool create_workspace --template_id <id>` creates the workspace.

The next turn has a shell once the workspace runs.

## Long commands, wakes and `async_after_ms`

A bash call runs in the foreground for 60&nbsp;seconds by default.
With `async_after_ms`, a command that runs longer moves to the background, keeps running and returns its process ID.
`async_after_ms` 0 starts the command in the background at once.
A whole call always runs in the foreground, and `async_after_ms` 0 on one is refused.

To follow a background process:

- `coder tool process_output --process_id <id>` reads its output.
- `coder tool wait_for_events --process_ids <id>` wakes the chat when it exits, so the model ends its turn after it.
- In a chat that gets no wake-ups, `coder tool process_output --process_id <id> --wait_timeout <duration>` waits for it.

A script's tool access ends when its bash call returns.
A command that moved to the background keeps running, but its later `coder tool` calls fail, and the bash result says so.

## Waits that time out

A wait that times out still completes.
`coder tool wait_agent --chat_id <id> --timeout_seconds 30` completes when the child doesn't finish in time, and its result has `timed_out: true` and the child's status.
A `wait_agent` or `Task` call fails only when the child ended with an error.
A `run_workflow` or `await_workflow` call fails when the workflow failed, was interrupted or was stopped.
The failure carries the tool's full result.

## Live output of `acp_wait_agent`

`acp_wait_agent` waits for an [Agent Client Protocol (ACP)](../coder-agents/acp-subagents.md) agent, and it runs only as a whole call.
While the call runs, the agent's messages appear in the chat.
A script that calls `acp_wait_agent` is refused with `standalone_required` and runs nothing.

## Old workspace agents

The bridge needs a workspace agent from this fork's `main`.
An agent that is too old, that speaks another bridge version or that runs on a platform without the bridge still runs bash, but `coder tool` fails inside its scripts.
The bash result says why.
For an old agent, or one that speaks another bridge version, it also says that a restart of the workspace updates the agent.

On such an agent the server still runs one literal `coder tool` command without a pipe or `async_after_ms`.
That covers a tool call with inline flags or `--json '<object>'`, `coder tool list`, `coder tool whoami` and `--help`.
Input from `@file` or `--json -` needs a script, so it doesn't work there.

When the workspace agent reports macOS or Windows, the model's guidance and the bash description say so before the first call.
They ask for one `coder tool` command per bash call and show no `coder tool` inside a script, a pipe or `@file`.
An agent that reports no platform keeps the usual guidance, and the bash result note still says why a script failed.

## Hooks

Tool use hooks see a bash call as an `execute` call with the same call ID.
A bash call that names one tool, such as `coder tool read_file --path <file>`, also fires the hooks of that tool, under the tool's name and the same `tool_use_id`.
So a hook gets two pre tool use events for one call.
Key a decision on `tool_use_id` and `tool_name` together.
A hook that keys on `tool_use_id` alone and answers the `execute` event with input meant for the tool breaks the rewrite, and the call fails closed: the turn ends with a hook failure and nothing runs.
The tool calls that a script makes fire their own hooks, once per call.

## Failure recovery

`coder tool` sends a call that the bridge didn't run up to 3 times, with a wait that starts at 250&nbsp;ms and doubles.
Every attempt carries the same request ID, so the server runs the tool once.

When the connection drops after the call was sent, the CLI can't know what happened.
It doesn't send the call again.
It exits 1 and says the outcome is unknown, and the model checks whether the call took effect before it runs it again.

When the server loses a call while it runs, for example in a restart, and the CLI sends it again:

- A replay safe call runs again under the same tool call ID and returns what the first run created.
  Read-only tools, idempotent tools and tools that dedupe by the call ID are replay safe, such as `write_file`, `edit_files` and `run_workflow`.
  `spawn_agent` and `message_agent` are replay safe only while nested subagents or the `Task` tool are on.
  A call runs again only when it was replay safe at its first run and still is at the retry.
  Pre tool use hooks run again, and the first effect wins.
- A workspace lifecycle call says it is safe to run again: it reads the chat's workspace first and redoes nothing that is done.
- Any other call ends uncertain.
  Its message says the command might have taken effect and that running it again repeats it.
- A script is never started twice.
  The next server takes the process over and returns its output and exit code.
  The bash result can say that the server lost its first connection to the command, so its later `coder tool` calls failed.
  When the workspace agent doesn't know the process, for example because the agent restarted too, or can't be reached, the result says the outcome is unknown, with exit code -1.
  The command might have run, so the model checks what it did before it runs it again.

The server keeps a lost replay safe call for 15&nbsp;minutes after its lease ends, while the chat runs the same turn, so a retry after a restart still finds it.

When the server stops gracefully, as in a deploy, while a literal `coder tool` call runs, the chat records no bash result, and the next server runs the step again:

- A replay safe call, such as `wait_agent`, gives up its claim with no outcome.
  The next server runs it again under the same tool call ID, so a wait waits again.
  The tool's pre tool use hooks run again, and its post hooks run only on the run that finishes.
  The bash pre hooks ran when the step was recorded, and they don't run again.
  Each run bills only its own time.
- Any other call keeps the outcome it had when it stopped: canceled if it hadn't started, uncertain if it had.
  The next server returns that outcome and doesn't run the call again.
- A call inside a script keeps its outcome too, because a script call is never replay safe.
- When the chat is interrupted after the stop and before the next server takes it, the bash call shows the interrupted result.
  The server ends the call uncertain about a minute later.
- When one call of a step loses its claim to another worker, the other literal calls of the step are canceled and keep that outcome.

## Secret answers

An answer to a secret question reaches a tool as `{{secret:<call ID>}}`.
Only `write_file` and `edit_files` take one, and only in a string value.
When a script passes them the clear value, the server turns it into its placeholder before it records the call, and the tool gets the value back when it runs.
Any other tool refuses a clear value with `invalid_input`, and gets placeholder text as it is.
A value shorter than 8&nbsp;bytes isn't checked, so it stays in clear text in the call record and in hook payloads.

## Limits

| Limit                                          |           Value |
|------------------------------------------------|----------------:|
| Size of a literal command                      |    256&nbsp;KiB |
| Words in a literal command                     |             256 |
| Size of one tool request or result in a script |      1&nbsp;MiB |
| Tool calls that one script runs at once        |               4 |
| Files that one bash call stores                |               8 |
| Time of one tool call in a script              |  5&nbsp;minutes |
| Foreground time of a bash call by default      | 60&nbsp;seconds |

A command longer than the limit is refused with `too_large` before it runs.
A call that runs past its time limit gets 10&nbsp;more seconds, and then the CLI cancels it.

## Refusals

A refused bash call runs nothing and returns one of these codes:

| Code                  | Cause                                                                   |
|-----------------------|-------------------------------------------------------------------------|
| `usage`               | The command isn't one literal `coder tool` command, or a flag is wrong. |
| `unknown_tool`        | The chat has no tool of that name.                                      |
| `standalone_required` | A whole call tool was in a script, or was set to run in the background. |
| `invalid_input`       | The input doesn't match the tool's schema.                              |
| `unavailable`         | The tool can't run in this turn, such as a tool that needs a shell.     |
| `too_large`           | The command is over the size limit.                                     |

The message names the place in the command and says what to run instead, such as `coder tool <name> --help`.
