# Runaway guard

This page documents the runaway guard of this fork's `main`.
It is for an administrator who wants to limit what agents create, and to see which chats repeat the same tool call.
Like the other pages in `docs/fork`, it isn't in `docs/manifest.json`.

The runaway guard applies only with the `fork-runaway-guard` experiment.
Start the server with `--experiments=fork-runaway-guard` or set `CODER_EXPERIMENTS` to include `fork-runaway-guard`.
A fork experiment is not safe for production use and can change or be removed at any time.

## Creation limits

Agents and automations can create only so many chats and workspaces in a rolling hour.
A chat or workspace that a person creates never counts.

| Setting                        | Default | Counts                                                         |
|--------------------------------|---------|----------------------------------------------------------------|
| `max_chats_per_root_chat`      | 100     | Chats that one root chat and its subagents create              |
| `max_chats_per_user`           | 200     | Chats that the agents and automations of one user create       |
| `max_workspaces_per_root_chat` | 10      | Workspaces that one root chat and its subagents create         |
| `max_workspaces_per_user`      | 20      | Workspaces that the agents and automations of one user create  |

At a limit, the agent gets an error that says when the next one is possible.
A workspace that a script creates with `coder create` or the API isn't limited.

## Repeated tool calls

The server counts the repeated tool calls of each chat, over its last 200 finished calls.
A message from a person starts the counts again, and so does a command that the agent didn't run in its last 50 calls.

| Rule                | Counts                                                  | Hint | Pause |
|---------------------|---------------------------------------------------------|------|-------|
| `same_result`       | The same command with the same result                   | 15   | 30    |
| `same_failure`      | The same command with the same failure                  | 10   | 20    |
| `same_failure_slow` | The same failure of a call that takes 20 seconds or more | 30   | 60    |
| `no_new_command`    | Fast calls without a new command                        | 50   | 100   |

The server only observes for now.
It records where a hint or a pause would come in the metric `coderd_chatd_runaway_total` and in the log, and the agent and the user see nothing.
Set `mode` to `off` to stop the counting.
The creation limits apply in both modes.

Without the `fork-versioned-parts` experiment, the server doesn't know who sent a message, so every message starts the counts again.

## Change the settings of an organization

An organization administrator can set each value, higher or lower than the default.
Change them in the **Runaway protection** section of **AI Settings** > **Coder Agents**. An auditor can view them there.
Each field shows its default and the value in force.
An empty field uses the default.

The API has the same settings:

```sh
curl -X PUT "$CODER_URL/api/v2/chats/fork/organizations/$ORGANIZATION_ID/runaway-guard" \
  -H "Coder-Session-Token: $CODER_SESSION_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"mode": "observe", "same_result_hint": 20, "max_workspaces_per_user": 40}'
```

The request replaces all settings.
A setting that you leave out uses its default.
`GET` on the same path returns the stored, default and effective values.

- `mode` is `off` or `observe`.
- A hint, such as `same_result_hint`, is from 2 to 199, and a pause, such as `same_result_pause`, is from 3 to 200.
- A creation limit is from 1 to 10,000.

The hint of a rule must be below its pause.
When you set only one of them, your value wins, and the default of the other one moves out of its way.
For example, with `same_result_hint` at 40, the effective pause is 41 and not 30.

A new creation limit applies to the next creation.
A new mode or threshold applies from the next turn of a chat.
