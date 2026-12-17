# Workspace reuse

This page documents the workspace reuse of this fork's `main`.
It is for a Coder Agents user or organization admin who wants chats to find an existing workspace and ask to attach it, instead of creating a new one without asking.
Like the other pages in `docs/fork`, it isn't in `docs/manifest.json`.

Workspace reuse applies only with the `fork-workspace-reuse` experiment.
Start the server with `--experiments=fork-workspace-reuse` or set `CODER_EXPERIMENTS` to include `fork-workspace-reuse`.
A fork experiment is not safe for production use and can change or be removed at any time.

## Settings

Confirmation is on by default: a chat asks before it attaches an existing workspace, and waits for your answer.

- **Ask before attaching workspaces** is your own switch, in the **General** section of the agent settings.
  It has one row for each organization you're a member of.
  Turn it off to let the chats of that organization attach an eligible workspace without asking.
  Only you can change it.
- **Require confirmation to reuse workspaces** is the organization's policy, on the **Coder Agents** page of the AI settings.
  When it's on, every member confirms each request, and their own switch is locked with "Your organization requires confirmation."
  A member's choice to skip confirmation is kept, but has no effect until the organization turns the policy off.
  Any member can read the policy.
  Only a user who can edit the organization's chat model configs can change it.

The settings that apply to a chat are the chat owner's, in the chat's organization.
They're read again for every request, so a change applies to the next request.

## What chats do

A chat that may create a workspace gets two more tools.
A chat that already has a workspace keeps it: an existing workspace is never swapped in for a chat's workspace.

- `list_workspaces` lists the workspaces the chat may use, with their owner, template and latest build status, up to 100 in one call.
  The model can pass a `query`: a name, `owner/name`, an owner's username or a template name.
- `request_workspace_attachment` asks to attach one listed workspace, by its ID and `owner/name`.
  When confirmation applies, the chat waits for your answer.
  Otherwise the workspace is attached at once.
- `create_workspace` tells the model to call `list_workspaces` first.
  It refuses to run while a request waits for your answer, unless you have written a message since the request.

A workspace is eligible when all of these hold:

- It's in the chat's organization and isn't dormant or being deleted.
- The chat owner owns it or it's shared with them, and the chat owner can connect to it.
  Access an admin has to every workspace doesn't count.
- The chat's project allows its template, when the `fork-project-templates` experiment is on.

The chat never learns why a workspace isn't eligible, or whether an ineligible workspace exists.
`list_workspaces` explains the reasons a workspace may be missing without saying which one applies.

Instructions that name a workspace, including project instructions, are hints.
The model checks the name with `list_workspaces`, and the result says how it matched:

- **Unique**: one eligible workspace.
  The model names it, its owner and template, and asks to attach it.
- **Ambiguous**: more than one eligible workspace.
  The model asks you which one, and doesn't choose itself.
- **Unavailable**: the name matches a workspace exactly, but the chat can't use it.
  The model tells you and doesn't offer a workspace with a similar name in its place.
- **Needs owner**: a bare name matches workspaces of more than one owner, and the chat can't use all of them.
  The model asks you for the owner before it asks to attach one.
- **None** or **incomplete**: nothing matches, or more matches than one call returns.
  The model tells you or asks for the exact name, and asks before it creates a workspace.

When the project has a default template, the workspaces built from it are marked, as a hint for choosing among them.
A default template alone isn't a reason to create a workspace.

A request always waits for your answer when the workspace's bare name also names another workspace of the chat owner's, owned or shared, even when they skip confirmation.

When you answer, the workspace is checked again.
It's attached only if it's still eligible, still has the requested ID, owner and name, and the chat still has no workspace.
Otherwise the request is refused and the chat keeps the workspace it had, or none.
A later request or a later message from you replaces a request that still waits.

## Transcript

The `request_workspace_attachment` card shows the workspace as `owner/name`, its template, its build status and its ID.
While a request waits, the chat owner sees **Attach owner/name** and **Decline**.
The buttons are disabled while the chat runs, and only the chat owner can answer.
With the `fork-chat-scratch` experiment on, a waiting card also warns when another active chat already uses the workspace.
The warning only informs: dismissing it doesn't answer the request.

The card title says the outcome:

- **Asks to use a workspace**: the request waits for an answer.
- **Attached a workspace**: the chat now uses the workspace.
- **Declined a workspace**: you declined, and the chat keeps its current workspace.
- **Could not attach a workspace**: the workspace was no longer eligible or no longer matched.
- **Replaced a workspace request**: a later request or message replaced it.

Your answer adds a message for the model that starts with "Workspace attachment result for request_workspace_attachment call", and the chat continues.
Answering the same request again changes nothing.
