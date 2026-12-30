# Chat recall

This page documents chat recall of this fork's `main`.
It is for an administrator who wants agents to know what a user and their agents said in earlier chats.
Like the other pages in `docs/fork`, it isn't in `docs/manifest.json`.

Chat recall exists only with the `fork-chat-recall` experiment.
Start the server with `--experiments=fork-chat-recall` or set `CODER_EXPERIMENTS` to include `fork-chat-recall`.
A fork experiment is not safe for production use and can change or be removed at any time.

## Turn it on for an organization

You need an enabled AI provider of type OpenAI or OpenAI-compatible that serves an embedding model.
Any administrator who can change the chat models of the organization can turn recall on:

1. Open the AI settings and select **Coder Agents**.
2. Under **Chat recall**, choose the provider and enter the name of the embedding model.
3. Select **Save**.

You can do the same with the API:

```sh
curl -X PUT "$CODER_URL/api/v2/chats/fork/organizations/$ORGANIZATION_ID/recall" \
  -H "Coder-Session-Token: $CODER_SESSION_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"ai_provider_id": "<provider ID>", "embedding_model": "<model name>"}'
```

The server then indexes the existing chats of the organization, the most recently used first, and follows new messages within about five minutes.
Changing the provider or the model indexes the chats again.

**Turn off** deletes the index of the organization.
The chats themselves stay.
With the API, a `GET` of the same URL returns the setting, or `{"settings": null}` while recall is off, and a `DELETE` turns recall off.

## See and remove what is stored

Each user can see what the index holds of their own chats.
In the settings of Coder Agents, select **Chat recall**.
The page lists the indexed chats of one organization, and **excerpts** shows the stored text of a chat.

**Remove** deletes the excerpts of a chat and keeps the chat out of the index, also when an administrator changes the provider or the model, or turns recall off and on again.
The chat itself stays.
**Add back** indexes the chat again, and the page lists it once that is done.

Removing a chat doesn't change chats that already got excerpts of it.

## What an agent gets

A top-level chat gets excerpts of the same user's earlier chats in the same organization, never of another user's.

- With the first message of a chat, the server searches for the text of that message and adds up to about 8,000 tokens of dated excerpts to the prompt.
  It does so again after the context was compacted.
  The user doesn't see these excerpts in the chat.
- With the `recall_memory` tool, the agent can search for something else at any time.

The search combines meaning and keywords.
Of two similar excerpts it prefers the newer one, because it can correct the older one, and it tells the agent that the newer one counts.
An agent can still take an outdated excerpt for the current state.

The excerpts add to the cost of a chat, and their text goes to the provider of the chat's model.
If you share a chat, its answers can contain what the agent found in your other chats.

If the embedding model doesn't answer within ten seconds, the search uses keywords only.
If the search fails, the chat goes on without excerpts.

Subagent chats, and turns that an automation, a wake-up or another chat started, get no excerpts.
Subagent chats don't have the tool either.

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

To embed them, the server sends the excerpts and the text it searches for to the AI provider you choose.
With a provider on your own machine, they stay there.

Embedding requests go through AI Gateway under the chat owner's account, but the gateway records no usage or cost for them.
