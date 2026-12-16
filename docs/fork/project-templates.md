# Project templates

This page documents the project templates of this fork's `main`.
It is for a project owner who wants the chats of a Coder Agents project to create their workspaces from the templates the project names.
Like the other pages in `docs/fork`, it isn't in `docs/manifest.json`.

Project templates apply only with the `fork-project-templates` experiment.
Start the server with `--experiments=fork-project-templates` or set `CODER_EXPERIMENTS` to include `fork-project-templates`.
A fork experiment is not safe for production use and can change or be removed at any time.

## Settings

The **Details** panel of a project page has a **Templates** row with the number of attached templates.
Select it to open the **Project templates** dialog:

- **Attach a template** adds a template you can read to the project.
  **Detach** removes one.
- **Limit chats to these templates** restricts the chats of the project to the attached templates.
  With nothing attached, the chats can't create a workspace.
- **Default template** picks one attached template as the default, or **None**.
  Changing it clears the default preset and parameters of the old default.
  The dialog doesn't set a preset or parameters.
  The `default_template` field of the project API sets them, and the dialog keeps them while you change other settings.

Attached templates that you can't read aren't listed.
The dialog shows only how many there are, and shows a default you can't read as **Unavailable template**.
Without edit access to the project, the dialog is read-only.

## What chats do

The settings apply to the chats of the project as their owner sees it.
Attaching a template never grants access to it, and a subagent follows the project of its root chat.
A chat outside a project, or in a project with no limit and no default, works as it does without the experiment.

- `list_templates` lists only the attached templates when the project limits them.
  When the default template applies, it's the recommended template, and `project_default_template_id` names it.
- `read_template` and `create_workspace` refuse a template that the project doesn't allow, including a template ID the model already knew.
- `create_workspace` uses the default template, with its preset and parameters, when the model passes no `template_id` or passes the default.
  A different template needs a `template_reason` that says why the default doesn't fit the task.
- A default applies only when the owner can read it, it allows Coder Agents, it isn't deprecated and it's in the chat's organization.
  Otherwise the model is told that the default isn't available, without naming it, and picks a template itself.
- When the owner can no longer use the project, the default never applies, and a project that limits its templates allows none.
- `spawn_agent` with `isolation: workspace` copies the parent workspace's template only when the project allows it.
  It checks again just before it creates the workspace, so a change made after the spawn starts still applies.

The settings are read again on every tool call, so a change to the project applies to the next call.

## Transcript

The `create_workspace` card of the chat shows the template it used and why:

- **Project default**: the project's default template.
- **Override**: another template, with the reason the model gave.
- **Chosen**: a template the model chose while no default applied.
