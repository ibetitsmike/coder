# Project templates

This page documents the project templates of this fork's `main`.
It is for a user who wants the agents of a Coder Agents project to create workspaces from the templates that the project names.
Like the other pages in `docs/fork`, it isn't in `docs/manifest.json`.

Project templates apply only with the `fork-project-templates` experiment.
Start the server with `--experiments=fork-project-templates` or set `CODER_EXPERIMENTS` to include `fork-project-templates`.
A fork experiment is not safe for production use and can change or be removed at any time.

## Settings

The **Details** panel of a project page has a **Templates** row with the number of attached templates.
Select it to open the **Project templates** dialog.
Each change saves at once:

- **A switch per template** attaches the template or detaches it.
  You can attach a template that you can read, in the organization of the project, that allows agents and isn't deprecated.
  Attaching a template doesn't give anyone access to it.
- **Limit chats to these templates** lets agents create workspaces only from the attached templates.
  With nothing attached, they can't create a workspace.
- **Default template** is one of the attached templates, or **None**.

Changing the default clears its preset and parameters, and so does detaching the default template.
The dialog doesn't set a preset or parameters.
The `default_template` field of the project API does.

The dialog shows how many attached templates you can't access, but not which ones.
It doesn't list or count an attached template that is deprecated or that no longer allows agents.
When the default is a template that isn't listed, the dialog shows **None**.
**Clear default** removes such a default, and does nothing when the project has none.

Without edit access to the project, the dialog is read-only.

## What agents do

An agent sees the attached templates as the owner of its chat does, and a subagent follows the project of its root chat.
The settings are read on every call, so a change applies to the next one.

- **Default**: `list_templates` recommends the default template.
  `create_workspace` uses it when the call names no template.
  The default preset applies unless the call names one, and the parameters of the call replace default parameters with the same name.
- **Reason**: a different template needs a `reason`, or `create_workspace` refuses the call.
- **Limit**: `list_templates` leaves out the templates that the project doesn't allow, and `create_workspace` refuses them.
  `spawn_agent` with `isolation: workspace` refuses to copy a workspace that uses such a template.
  The limit doesn't cover workspaces that you attach to a chat yourself.
- **Unavailable default**: when the chat owner can't use the default template, `create_workspace` without a template fails.
  The agent is told to tell the user or to choose another template, which then needs no reason.
- **Failed read**: when the server can't read the settings, these calls fail, so an error never lifts the limit.

## Transcript

The row of a `create_workspace` call shows the template of the new workspace:

- **Project default**: the call used the default template of the project.
- **Chosen**: the agent chose another template, or the project has no default that the chat owner can use.

A template that isn't attached to the project shows as its ID.
When the agent gave a reason, the row shows it, cut to 300 characters.
A project with no limit and no default adds nothing to the row.
