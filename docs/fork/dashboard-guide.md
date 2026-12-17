# Dashboard guide

This page documents the dashboard guide of this fork's `main`, for a user who wants to ask how to do something in the Coder dashboard.
Like the other pages in `docs/fork`, it isn't in `docs/manifest.json`.

The guide exists only with the `fork-dashboard-guide` experiment: start the server with `--experiments=fork-dashboard-guide` or add it to `CODER_EXPERIMENTS`.
A fork experiment is not safe for production use and can change or be removed at any time.
The guide is a prototype. It has an API and a dashboard panel, and it doesn't take actions yet.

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

With the experiment on, every dashboard page has a "Dashboard guide" button in the lower left corner.
Open it, type a question and select "Ask".
The panel asks your default organization, or your first organization when none is the default.
Press Escape to close the panel, and focus returns to the "Dashboard guide" button.

When the answer names a guide, the panel shows its steps and a "Show me" button.
"Show me" opens the page that holds the control, then outlines and focuses that control.
The open panel stays with you on Agents, which has no "Dashboard guide" button of its own.
The guide can reach only the three controls in its catalog, and it never presses one for you.
When you can't create workspaces, the workspace guide explains that and stays on the current page.
When the control doesn't appear within 3 seconds, the panel says why it may be missing.
Leaving that page or closing the panel removes the outline.
