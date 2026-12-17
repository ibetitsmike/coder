# Command model environment

This page documents the command model environment of this fork's `main`.
It is for a user who wants a command that a Coder Agents chat runs, such as `git commit`, to know which model asked for it, for example to add a commit trailer.
Like the other pages in `docs/fork`, it isn't in `docs/manifest.json`.

The command model environment exists only with the `fork-command-model-env` experiment.
Start the server with `--experiments=fork-command-model-env` or set `CODER_EXPERIMENTS` to include `fork-command-model-env`.
A fork experiment is not safe for production use and can change or be removed at any time.

## Variables

A command that a chat starts with the `execute` tool, in the foreground or the background, gets these variables:

| Variable                      | Value                                                                                                                                                       |
|-------------------------------|-------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `CODER_CHAT_MODEL`            | The model ID of the turn that started the command, such as `claude-sonnet-4-5` or `gpt-5`.                                                                  |
| `CODER_CHAT_MODEL_PROVIDER`   | The provider family of that model, such as `anthropic`, `openai`, or `openai-compat`.                                                                       |
| `CODER_CHAT_REASONING_EFFORT` | The reasoning effort of that turn: `none`, `minimal`, `low`, `medium`, `high`, `xhigh`, or `max`. It is set to the empty string when the turn uses no effort. |

The effort is the one the turn runs with after Coder Agents applies the model's default and maximum, so a request for `high` on a model with a maximum of `medium` shows `medium`.
It is empty when the model configuration has no reasoning effort setting.

The variables name the model only.
They never hold an API key, a header, a base URL, or the name of the AI provider configuration.

## Which turn they describe

Coder Agents builds the variables for each step of a turn, from the model that step really uses:

- When you switch the chat to another model or effort, the next command gets the new values.
- When the chat's model is disabled and the chat falls back to the default model, the next command names the default model.
- A child chat that a `spawn_agent` call starts with its own model or effort names its own model and effort, not the parent's.
- Each chat names its own model, even when several chats run commands on one workspace at the same time.

A command that already runs keeps the values it started with.
A background command started before a model switch still names the old model when it reads the variables later.

The variables reach only commands of the `execute` tool.
Terminals, SSH sessions, IDE sessions, and processes that the workspace starts on its own don't get them.
The experiment doesn't change the workspace environment, the chat scratch directory, or how chats route to models.

## What the model is told

With the experiment on, the description of the `execute` tool names the three variables, says that the effort is empty when the turn uses none and that a background command keeps the values it started with, and asks the model to read them, for example for a commit trailer, instead of guessing which model it is.

## Commit trailer hook

This `prepare-commit-msg` hook adds an `Assisted-by` trailer to each commit that a chat command makes.
It does nothing outside a chat command, skips merge and squash messages, and doesn't add the trailer twice when a commit is amended.

```sh
#!/bin/sh
# Adds an Assisted-by trailer to commits made by Coder Agents commands.
[ -n "$CODER_CHAT_MODEL" ] || exit 0
case "$2" in merge | squash) exit 0 ;; esac
trailer="Assisted-by: $CODER_CHAT_MODEL ($CODER_CHAT_MODEL_PROVIDER"
[ -n "$CODER_CHAT_REASONING_EFFORT" ] && trailer="$trailer, effort $CODER_CHAT_REASONING_EFFORT"
git interpret-trailers --in-place --if-exists addIfDifferent \
  --trailer "$trailer)" "$1"
```

Save it as `.git/hooks/prepare-commit-msg` in the repository and make it executable with `chmod +x .git/hooks/prepare-commit-msg`.
A commit made by a chat on `gpt-5` with effort `high` then ends with:

```text
Assisted-by: gpt-5 (openai, effort high)
```

A commit made on a model without an effort ends with `Assisted-by: claude-sonnet-4-5 (anthropic)`.
