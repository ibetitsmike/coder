# Command model environment

This page documents the command model environment of this fork's `main`.
It is for a user who wants a command that a Coder Agents chat runs, such as `git commit`, to know which model runs it.
Like the other pages in `docs/fork`, it isn't in `docs/manifest.json`.

The variables exist only with the `fork-command-model-env` experiment.
Start the server with `--experiments=fork-command-model-env` or set `CODER_EXPERIMENTS` to include `fork-command-model-env`.
A fork experiment is not safe for production use and can change or be removed at any time.

## Variables

Each command that a chat runs with bash, in the foreground or the background, gets these variables:

| Variable                      | Value                                                                                                         |
|-------------------------------|---------------------------------------------------------------------------------------------------------------|
| `CODER_CHAT_MODEL`            | The model ID, such as `claude-sonnet-4-5` or `gpt-5`.                                                         |
| `CODER_CHAT_MODEL_PROVIDER`   | The type of the AI provider, such as `anthropic`, `openai`, `bedrock` or `copilot`.                           |
| `CODER_CHAT_REASONING_EFFORT` | The reasoning effort: `none`, `minimal`, `low`, `medium`, `high`, `xhigh` or `max`. Empty when there is none. |

The effort is the one that applies after the default, the maximum, and the levels that the model accepts.
A request for `none` on a model that accepts no level below `low` shows `low`.
A request for `max` on a model with a maximum of `high` shows `high`.

A model without a reasoning effort setting still gets all three variables, and `CODER_CHAT_REASONING_EFFORT` is set to the empty string.
Without the experiment, the chat sets none of them.

The variables never hold an API key, a header, a base URL, the name of the AI provider or an ID of its configuration.

## Which model they name

The variables name the model of the step that starts the command:

- After you switch the model or the effort, the next turn's commands get the new values.
- When the model of the chat is disabled and the chat falls back to the default model, they name the default model.
- A child agent with its own model or effort gets its own values.
- Chats that share a workspace each get their own values.
  They are set per process, and no file holds them.

A command that already runs keeps the values it started with, and so do the processes it starts.
A command that sets one of the variables itself keeps its own value.
Terminals, SSH sessions and IDE sessions don't get the variables.

## Commit trailer hook

This `prepare-commit-msg` hook adds an `Assisted-by` trailer to the commits that a chat makes.
It does nothing outside a chat, leaves merge and squash messages alone, and doesn't repeat the trailer when the same model amends a commit.

```sh
#!/bin/sh
[ -n "$CODER_CHAT_MODEL" ] || exit 0
case "$2" in merge | squash) exit 0 ;; esac
trailer="Assisted-by: $CODER_CHAT_MODEL ($CODER_CHAT_MODEL_PROVIDER"
[ -z "$CODER_CHAT_REASONING_EFFORT" ] || trailer="$trailer, effort $CODER_CHAT_REASONING_EFFORT"
git interpret-trailers --in-place --if-exists addIfDifferent --trailer "$trailer)" "$1"
```

Save it as `.git/hooks/prepare-commit-msg` in the repository and run `chmod +x .git/hooks/prepare-commit-msg`.
A commit by a chat on `gpt-5` with the effort `high` then ends with:

```text
Assisted-by: gpt-5 (openai, effort high)
```

Without an effort it ends with `Assisted-by: claude-sonnet-4-5 (anthropic)`.
