# Chat recall

This page documents the chat recall index of this fork's `main`.
It is for an administrator who wants the chats of an organization indexed, so that agents can later find what was said in earlier chats.
Like the other pages in `docs/fork`, it isn't in `docs/manifest.json`.

Status: the server builds and updates the index.
No chat reads it yet, so turning it on doesn't change what an agent knows.

Chat recall exists only with the `fork-chat-recall` experiment.
Start the server with `--experiments=fork-chat-recall` or set `CODER_EXPERIMENTS` to include `fork-chat-recall`.
A fork experiment is not safe for production use and can change or be removed at any time.

## Turn it on for an organization

You need an enabled AI provider of type OpenAI or OpenAI-compatible that serves an embedding model.
Any administrator who can change the chat models of the organization can turn recall on:

```sh
curl -X PUT "$CODER_URL/api/v2/chats/fork/organizations/$ORGANIZATION_ID/recall" \
  -H "Coder-Session-Token: $CODER_SESSION_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"ai_provider_id": "<provider ID>", "embedding_model": "<model name>"}'
```

The server then indexes every existing chat of the organization, the most recently used first, and follows new messages within about five minutes.
Changing the model indexes every chat again.

A `GET` of the same URL returns the setting, or `null` while recall is off.
A `DELETE` turns recall off and deletes the index of the organization.
The chats themselves stay.

## What is stored

The index holds excerpts of what users wrote and what agents answered, with the time and the messages they came from.
It covers existing and archived chats, and it leaves out:

- Subagent chats.
- Tool calls and their output.
- Messages that an automation, a wake-up or another chat sent.
  Without the `fork-versioned-parts` experiment, the server recognizes these by their text, so an old wake-up message whose wake-up is gone can stay in.

Each excerpt belongs to the owner of its chat.
Deleting a chat deletes its excerpts, and editing a message replaces the excerpts that held it.

## Credentials and privacy

Before the server embeds or stores an excerpt, it replaces values that look like credentials with `[redacted]`.
It uses the same rules as the [secret warnings](./secret-warnings.md) in the composer, and like them it can miss a value.

The text of the excerpts is sent to the AI provider you choose.
With a provider on your own machine, it stays there.

Embedding requests go through AI Gateway under the chat owner's account, but the gateway records no usage or cost for them.
