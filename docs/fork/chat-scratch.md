# Chat scratch directories

This page documents the chat scratch directories of this fork's `main`.
It is for a user who runs several Coder Agents chats on one workspace, such as a parent chat and its child chats, and wants each chat to keep its temporary files apart from the others.
Like the other pages in `docs/fork`, it isn't in `docs/manifest.json`.

Chat scratch directories exist only with the `fork-chat-scratch` experiment.
Start the server with `--experiments=fork-chat-scratch` or set `CODER_EXPERIMENTS` to include `fork-chat-scratch`.
A fork experiment is not safe for production use and can change or be removed at any time.

## What a chat gets

Each chat that has a workspace gets its own directory in the home directory of the workspace user:

```text
~/.coder/chats/<chat ID>/tmp
```

A child chat has its own chat ID, so it gets its own directory, even when it works in its parent's workspace.

The workspace agent creates the directory the first time the chat runs a command, with mode `0700`.
It also sets mode `0700` on `~/.coder/chats` and `~/.coder/chats/<chat ID>`.
The directory stays after the chat ends or is archived, until someone removes it.

## Commands of the chat

A command that the chat starts with the `execute` tool, in the foreground or the background, runs with `TMPDIR` set to the chat's directory.
Programs that honor `TMPDIR`, such as `mktemp`, write their temporary files there.

A command that sets `TMPDIR` itself keeps its own value.
When the agent can't create the directory, the command runs with the workspace's usual `TMPDIR`, and the agent logs a warning.
An agent built without this fork ignores the experiment, so commands on it run with the workspace's usual `TMPDIR`.

## When the worktree of a chat is missing

A `bash` script of a chat whose git worktree doesn't exist any more runs in the chat's scratch directory, as [Where a script starts](./cli-tools.md#where-a-script-starts) describes.
The agent creates the directory for that even when the experiment is off, but it then doesn't set `TMPDIR`.
For such a script, the agent sets `GIT_CEILING_DIRECTORIES`, so `git` doesn't use a repository in the home directory.

## What the model is told

Before a step, Coder Agents adds a message that only the model sees.
It names the chat's directory, tells the model that the chat's commands get it as `TMPDIR`, and asks the model to write temporary files such as drafts and saved command output to `"$TMPDIR"` instead of fixed names in `/tmp`.
It also tells the model that files the user asked for, or that belong in the project, go where they belong, and that the directory isn't private.

The message is sent one time per prompt.
When compaction drops it from the prompt, the next step sends it again.
Like the todo list snapshot, it is appended after the history, so the cached part of the prompt stays the same.

## Built-in tools

The built-in tools that write files of their own to the workspace already use a place per chat:

- Files the user uploads to the chat go to `~/.coder/chats/<chat ID>/files`.
- The plan file of a chat is `~/.coder/plans/PLAN-<chat ID>.md`.
- A desktop recording of a computer use chat is named after that chat's ID.

The built-in file tools, such as `write_file` and `edit_files`, write the path they are given, because that path is a destination that the model or the user chose.
The message above asks the model to choose a path in the chat's scratch directory for temporary files.

## What is still shared

The chat scratch directory separates temporary files only.
Chats on one workspace still share the working directory, the git repository and its checkout, the home directory, the network ports, the running processes, and every file outside their scratch directories.

These writes don't go to the scratch directory:

- A command that writes to a fixed path, such as `/tmp/out.txt`, instead of using `TMPDIR`.
- A path the model or the user names on purpose.
- Terminals, SSH sessions, and IDE sessions that the user opens on the workspace.
- The built-in file tools, such as `write_file` and `edit_files`, which write the path they are given.

The directory isn't an access-control boundary.
Every process of the workspace user, including the other chats on the workspace, can read and write it.

For separate files, give each child its own git worktree with [worktree isolation](./pstack/worktree-isolation.md).
For a separate machine, give it its own workspace with [workspace isolation](./pstack/workspace-isolation.md).
Both need the `fork-subagent-isolation` experiment.

## Shared workspace warning

When you pick a workspace that another active chat already uses, the composer shows a warning.
A new chat checks the workspace you select.
An existing chat checks a workspace when you switch it to that workspace.
A chat counts as active while it is running, interrupting, waiting for your action, or paused, and the chat you're in doesn't count.

The warning explains what the chats share and suggests a separate workspace for unrelated work.
It doesn't name, link, or describe the other chats, so it reveals nothing about chats you can't read.
While the first check for a workspace runs, the composer says it is checking.
When the check fails, the composer says so and offers **Retry**.

Select the close button to hide the warning for the workspace you picked.
Select **Don't show again** to stop the warning in this browser.
That choice is saved in the browser's local storage under `agents.fork-chat-scratch.shared-workspace-warning-dismissed`.
It applies only to this warning and doesn't confirm or allow anything else.
