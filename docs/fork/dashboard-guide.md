# Dashboard guide

This page documents the dashboard guide of this fork's `main`, for a user who wants to ask how to do something in the Coder dashboard.
Like the other pages in `docs/fork`, it isn't in `docs/manifest.json`.

The guide exists only with the `fork-dashboard-guide` experiment: start the server with `--experiments=fork-dashboard-guide` or add it to `CODER_EXPERIMENTS`.
A fork experiment is not safe for production use and can change or be removed at any time.
The guide is a prototype.
It has an API and a dashboard panel, and the panel starts a chat, creates a workspace or adds an MCP server only after you confirm its exact target.

## Ask a question

`POST /api/v2/chats/fork/organizations/{organization}/dashboard-guide/ask` takes a `question` of 1 to 2,000 characters.
It answers with a plain-text `answer` of at most 2,000 characters and an optional `guide_id`: `create_workspace`, `start_chat` or `add_mcp_server`.
The server drops any other guide ID that the model returns.

The guide uses the title generation model when one is set, else the default chat model.
Without a chat model, the route answers like chat creation does without one.
A usage limit from the provider or the AI Gateway budget gives 409 with its message, and any other model failure gives 500 without the provider's error.

Only a member of the organization who may create a chat in it may ask, and the server checks that on every request.
As in chat creation, a site owner who is not a member gets 403, and the question never reaches the model.
The guide creates no chat, binds no workspace, runs no tool and changes nothing, so a question isn't audited.
The model reads the question as data, and it can't click, create or change anything.

## Use the panel

With the experiment on, the user menu in the navbar has a "Dashboard guide" item, or the navbar menu on a narrow window.
The Agents pages have their own layout, so there the item is in the account menu at the bottom of the sidebar.
On a narrow window that menu is hidden, so open the user menu in the header of the main Agents page instead.
A chat's own page has no user menu there, but the panel stays open when you move to one.
The panel opens at the top right and covers nothing while it is closed.
Type a question and select "Ask".
The panel asks your default organization, or your first organization when none is the default.
Press Escape to close the panel, and focus returns to the menu button you opened it from.

When the answer names a guide, the panel shows its steps and a "Show me" button.
"Show me" opens the page of the guide's first step, then outlines and focuses its control.
The workspace guide has two steps: "New workspace" on Workspaces, then the "Workspace name" field of the template you pick.
The MCP server guide has two steps: "Add server" on MCP servers, then the "Display name" field of the add form.
The chat guide has one step: the chat box on Agents.

You move between steps yourself, and the panel follows you to the next step's page and outlines its control.
On a step's page, "Show me" outlines the control again and doesn't move you back.
On a page outside the guide, "Show me" returns you to the furthest step that has its own page.

Each step finds its control by a `data-fork-dashboard-guide` attribute, not by its text, so a control with the same name elsewhere is never chosen.
The guide can reach only the controls in its catalog, and it never presses one for you.
It doesn't focus a control that is disabled, read-only or hidden, and the panel says so.
The panel says a control is focused only when it has focus.
When you can't create workspaces, the workspace guide explains that and stays on the current page.
When the control doesn't appear within 3 seconds, the panel says why it may be missing.
Leaving the guide's pages or closing the panel removes the outline.

## Start a chat from the panel

When the answer names the chat guide, the panel also offers to start the chat for you.
Pick the organization and type the first message.
The organization starts on the one the panel asks, and the panel lists each organization by its unique name.
The panel never fills the message from the answer.

"Review" opens a dialog that shows the organization and the whole message.
The panel freezes that target when you select "Review", so the dialog shows what it sends.
The message keeps its line breaks and indentation in the dialog.
Switching the organization closes the review, so a confirmation never goes to an organization you did not review.
"Cancel" or Escape closes the dialog and sends nothing.
Escape in the dialog doesn't close the panel.
"Confirm" sends `start_chat` to the confirm endpoint below.
Only when that answers 204 does the panel call `POST /api/v2/chats` with the same organization and message.
A chat is created with `client_type: "ui"`, as on Agents, so it keeps the tools that need a browser.
A second click or Enter while the request runs sends nothing more.
After the chat starts, the panel refreshes the chat lists and links to the new chat.

When the confirmation fails, the panel shows the error and starts no chat.
When the chat request fails, the panel shows the error and doesn't try again.
When the chat request got no answer or a server error, the chat may exist anyway, so the panel links to your chats to check before you try again.
The dialog stays open while the request runs.
The panel stays open when you move to another page, so the request finishes.
Reloading or closing the tab can cut the request, and then the chat may or may not exist, so check Agents.

## Create a workspace from the panel

When the answer names the workspace guide, the panel also offers to create the workspace for you.
Pick the organization, then a template of that organization, and type the workspace name.
The panel lists only the current templates of the organization, each by its unique name.
Switching the organization clears the template and closes the review.
The panel never fills the name from the answer, and only the guide ID chooses the form.

The panel creates a workspace only from a template that needs nothing more.
When the template has a required parameter or external authentication you haven't linked, or the panel can't load them, "Review" stays disabled.
The panel then links to the template's create page, where you fill those in.
When the panel can't load them, it also shows the server's error.
While the panel checks the template, it says so and "Review" stays disabled.

"Review" opens a dialog that shows the organization, the template and the workspace name.
As for a chat, the panel freezes that target, and "Cancel" or Escape sends nothing.
"Confirm" sends `create_workspace` with `template_id` and `name` to the confirm endpoint below.
Only when that answers 204 does the panel call `POST /api/v2/users/me/workspaces` with the same template and name.
A second click or Enter while the request runs sends nothing more.
After the workspace is created, the panel links to it.

When the confirmation fails, the panel shows the error and creates nothing.
When workspace creation refuses the workspace, for example for a duplicate name, missing external authentication or a missing parameter, the panel shows the server's message and links to the template's create page.
It doesn't try again.
When the request got no answer or a server error, the workspace may exist anyway, so the panel links to your workspaces.
A workspace name is unique for its owner, so trying again with the same name can't create a second workspace.

## Add an MCP server from the panel

When the answer names the MCP server guide, the panel also offers to add the server for you.
Pick the organization, type the server name and its origin, such as `https://mcp.example.com`, and pick the path `/mcp` or `/sse`.
The panel never fills the name or the origin from the answer.
The panel checks the origin as the confirm endpoint does, so "Review" stays disabled for an origin with credentials, a path, a query or a fragment.

The panel adds the server as the add form does by default: enabled, with no authentication, and "Default off", so each user turns it on.
"Review" opens a dialog that shows the organization, the server name, its slug, URL, transport, authentication, enabled state and availability.
The slug comes from the server name, or from the origin's host when the name has no ASCII letters or digits.
As for a chat, the panel freezes that target, and "Cancel" or Escape sends nothing.
"Confirm" sends `add_mcp_server` with `name` and `url` to the confirm endpoint below.
Only when that answers 204 does the panel call `POST /api/v2/organizations/{organization}/mcp-servers` with the same target.
After the server is added, the panel refreshes the MCP server lists and links to the MCP servers page of the organization the server went to.

When the confirmation fails, the panel shows the error and adds nothing.
When the request fails, the panel shows the error and doesn't try again.
When the request got no answer or a server error, the server may exist anyway, so the panel links to the MCP servers page.
A slug is unique in its organization, so trying again with the same name can't add a second server.

## Confirm an action

`POST /api/v2/chats/fork/organizations/{organization}/dashboard-guide/confirm` checks and records that the user confirmed one guide action and its exact target.
It takes no action.
The dashboard then takes the action through its usual endpoint, which checks permissions again and writes its own audit entry for the action.
It answers 204 when the user may take the action now, and 403 when the user may not.

| `guide_id`         | Target                                          | What the server checks                                                                     |
|--------------------|-------------------------------------------------|--------------------------------------------------------------------------------------------|
| `create_workspace` | `template_id` and the workspace `name`          | The name format, use of the template, create a workspace, and that the template is current |
| `start_chat`       | The organization                                | Membership of the organization and create a chat in it                                     |
| `add_mcp_server`   | The server display `name` and its http(s) `url` | Create an MCP server configuration in the organization                                     |

The guide adds only an MCP server whose `url` is an http(s) origin followed by `/mcp` or `/sse`.
A `url` with credentials, a query, a fragment, an encoded path or another path gives 400.
The dashboard adds such a server with no authentication.
Add other servers, and servers that need authentication, on the MCP servers page.

The server checks the permission on every request, so a role removed after the page loaded denies the action.
A template of another organization or a deprecated template gives 400.
A server name of more than 256 characters or with a control character gives 400.
A server `url` of more than 2048 bytes gives 400, so a very long host stays out of the audit log.
As in chat creation, a site owner who is not a member of the organization gets 403 for `start_chat`.
Each confirmation of a catalog guide, allowed, denied or invalid, writes an audit entry for the organization.
Its additional fields hold `fork_resource` `dashboard_guide_confirmation`, the guide ID as `operation`, the target name as `resource_name` and, in `details`, `executed` `false` and the template or the server URL origin.
A name enters the entry only after it passed validation, so a refused name stays out of the audit log.
The entry never means the action ran.
Look for the action's own audit entry, such as the workspace build or the MCP server configuration, to see whether it ran.
The request takes no form values such as parameters, headers or tokens.
The path, query and fragment of a server URL can carry a secret, so the audit keeps only its scheme, host and port.
The MCP server endpoint audits the whole URL it adds.
The URL rule above keeps secrets out of that entry.

### Limits

A 204 doesn't mean the action will succeed.
Workspace creation can still refuse the workspace, for example for a duplicate name, missing external authentication or invalid parameters.
The server doesn't link a confirmation to the action that follows, for any of the three actions.
A client can send the same confirmation again, or call the action's endpoint without one.
Each start of a chat creates a new chat, so a repeated start gives a second chat.
The confirmation is a contract of the dashboard: the user sees and accepts the exact target before the dashboard takes the action.
It adds no permission, because the action's endpoint checks the user's roles again when it runs.
The host of a server URL is still logged, in both entries.
The guide does not block private or local hosts.
