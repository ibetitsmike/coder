# Workspace reuse

This page documents the workspace reuse of this fork's `main`.
It is for a user who wants an agent to use an existing workspace instead of a new one.
Like the other pages in `docs/fork`, it isn't in `docs/manifest.json`.

Workspace reuse applies only with the `fork-workspace-reuse` experiment.
Start the server with `--experiments=fork-workspace-reuse` or set `CODER_EXPERIMENTS` to include `fork-workspace-reuse`.
A fork experiment is not safe for production use and can change or be removed at any time.

## Name a workspace

Name the workspace in your message, or in the instructions of the project for all its chats:

```text
Use the workspace alice/api-dev for work on the API.
```

Anyone who can edit the project can change its instructions.
Select the edit icon under **Instructions** in the **Details** panel of the project.

The agent then looks for this workspace before it creates one.
Without a name, it creates a workspace as before.
This is guidance for the model, and the server doesn't enforce it.

## Approve the request

The agent asks before it uses the workspace.
A card above the message box shows the workspace, and the chat waits until you select **Approve** or **Decline**.
Only the owner of the chat can answer.
A name in the project instructions is not an approval.

Someone else's workspace can be shared with you.
The card then says who owns it, because its owner can read what the chat does there.

## Skip the question

You can let your chats use your own workspaces without a card.
This also needs the `fork-versioned-parts` experiment, because only then does the server record who wrote a message.
With that experiment off, every request shows the card.

There is no switch in the settings yet, so set it with the API:

```sh
curl -X PUT "$CODER_URL/api/v2/chats/fork/config/user-workspace-reuse" \
  -H "Coder-Session-Token: $CODER_SESSION_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"skip_confirmation": true}'
```

The agent then attaches the workspace itself and continues to work in it.
You still see the card in these cases:

- The workspace belongs to someone else.
- The newest message in the turn isn't yours.
  An automation, a wake-up, another chat or a plugin sent it, also in the middle of a turn that you started.
- An administrator requires the card for everyone.

An administrator who can change the deployment settings requires it with `{"require_confirmation": true}` on `/api/v2/chats/fork/config/workspace-reuse`.
Your choice is kept, but has no effect while the card is required.
By default, every request shows the card.

## When a workspace can't be used

When the chat can't use the workspace, the agent tells you and doesn't create another one in its place unless you ask.
The agent isn't told why.

## Which workspaces a chat can use

- The workspace is in the organization of the chat.
- You own it, or it is shared with you, and you can connect to it over SSH.
- It isn't dormant or being deleted.
- Its template allows agents, and the project of the chat allows the template.

The rules are checked again when you approve.
A chat that already has a workspace keeps it, and a subagent can't ask for one.
