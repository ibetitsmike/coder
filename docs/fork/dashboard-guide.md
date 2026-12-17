# Dashboard guide

This page documents the dashboard guide of this fork's `main`.
It is for a user who wants to ask how to do something in the Coder dashboard.
Like the other pages in `docs/fork`, it isn't in `docs/manifest.json`.

The guide exists only with the `fork-dashboard-guide` experiment.
Start the server with `--experiments=fork-dashboard-guide` or set `CODER_EXPERIMENTS` to include `fork-dashboard-guide`.
A fork experiment is not safe for production use and can change or be removed at any time.
The guide is a prototype, and this version adds its API only.
The dashboard panel, the highlighting of controls and the confirmed actions come in later changes.

## Ask a question

`POST /api/v2/chats/fork/organizations/{organization}/dashboard-guide/ask` takes a `question`.
It answers with a plain-text `answer` and an optional `guide_id`.
The guide ID is `create_workspace`, `start_chat` or `add_mcp_server`, the dashboard flows that the guide knows.
The server drops any other guide ID that the model returns.

The question can't be empty, and the question and the answer have at most 2,000 characters each.

## Models and permissions

The guide uses the model that writes chat titles: the title generation model when one is set, else the default chat model.
When the organization has no chat model, the route answers like chat creation does without a model.
When the provider or AI Gateway reports a usage limit, the route answers 409 with its message, like a title request does.

Only a user who may create a chat in the organization may ask.
The server checks that permission on every request, so a role change applies to the next question.

The guide creates no chat and binds or provisions no workspace.
It runs no tool and changes nothing, so a question isn't written to the audit log.
The model reads the question as data from the user, and it can't click, create or change anything.
