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

A workspace is eligible when all of these hold:

- It's in the chat's organization and isn't dormant or being deleted.
- The chat owner owns it or it's shared with them, and the chat owner can connect to it.
  Access an admin has to every workspace doesn't count.
- The chat's project allows its template, when the `fork-project-templates` experiment is on.

### What the chat sees of other workspaces

`list_workspaces` lists only eligible workspaces.
For a workspace the chat can't use, it never returns the ID, owner, template, status or the reason.
Every result carries the same fixed explanation, which lists the possible reasons without saying which one applies.

Workspaces in another organization, and workspaces the chat owner neither owns nor has shared with them, aren't read at all.
The chat can't tell whether one of them exists.

A query can show that one of the chat owner's own or shared workspaces in the chat's organization exists but isn't eligible.
That's the **Unavailable** and **Needs owner** results below.
The result adds no details of that workspace and no reason.
An exact `owner/name` query that gives **Unavailable** confirms that this specific workspace exists.
A bare name that gives **Unavailable** or **Needs owner** confirms that a workspace with that name exists, but not whose it is.

### Name matches

Instructions that name a workspace, including project instructions, are hints.
The model is told to check the name with `list_workspaces`, and the result says how it matched:

- **Unique**: one eligible workspace.
- **Ambiguous**: more than one eligible workspace.
- **Unavailable**: the name matches one of the chat owner's own or shared workspaces exactly, but the chat can't use it.
  The result lists no workspace with that name.
- **Needs owner**: a bare name matches workspaces of more than one owner exactly, and the chat can't use all of them.
  The result lists only the eligible ones.
- **None** or **incomplete**: nothing eligible matches, or more workspaces match than one call returns.

When the project has a default template, the workspaces built from it are marked, as a hint for choosing among them.

### What the server enforces

- `list_workspaces` lists only eligible workspaces, and withholds the details above.
- `request_workspace_attachment` refuses a workspace that isn't eligible, with the same fixed explanation.
  It also refuses a workspace whose owner or name doesn't match its ID.
- Confirmation follows the settings above.
  A request always waits for your answer when the workspace's bare name also names another workspace of the chat owner's, owned or shared, eligible or not, even when they skip confirmation.
  This covers the **Needs owner** case.
- `create_workspace` refuses to run while a request waits for your answer, unless you have written a message since the request.

### What the model is told

These are instructions in the tool descriptions and in the `next_step` field of each result.
The server doesn't check that the model follows them.

- Call `list_workspaces` before `create_workspace`, and tell you before it creates a workspace.
- Treat names in instructions as hints and check them with `list_workspaces`.
- **Unique**: name the workspace, its owner and template, and ask to attach it instead of creating one.
- **Ambiguous**: ask you which one, and don't choose itself.
- **Unavailable**: tell you, explain with the fixed explanation, and don't offer a workspace with a similar name in its place.
- **Needs owner**: ask you for the owner before it asks to attach one.
- **None** or **incomplete**: tell you or ask for the exact name, and ask before it creates a workspace.
- A project default template alone isn't a reason to create a workspace.

A model that ignores these instructions can create a workspace without listing first, or ask to attach a different eligible workspace.
The confirmation rules and the check when you answer still apply to every request.

### When you answer

The workspace is checked again.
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
