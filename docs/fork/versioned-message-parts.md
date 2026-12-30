# Versioned message parts

This page is the design of versioned chat message parts in this fork's `main`, tracked in issue #597.
It is for a developer who adds a structured part to Coder Agents chats, such as a question answer or a comment on a reply.
Like the other pages in `docs/fork`, it isn't in `docs/manifest.json`.

A question answer, a comment on a reply, an automation prompt and a message from another agent or an integration are not the same as instructions the user typed.
A client that does not know a part, and a deployment that turns its experiment off, still need a readable transcript and accurate model context.
Versioned parts carry that information in the stored message, so no reader has to guess it from text.

Status: the part fields, kinds, builders and decoders in `codersdk` are in place, and so are the readers in API responses, transcripts and model prompts.
The experiment is in place, the server stamps `origin` on the paths that [Origin assignment](#origin-assignment) lists, and it writes question answers as `question-answer` parts.
The web UI renders both kinds and the origin of a message, as [Web UI](#web-ui) describes.
The server writes `inline-comment` parts from the `inline-comment` input part that #598 adds, as [Kinds](#kinds) describes.
The selection UI of #598 that sends them is in place, as [Comment on a selection](#comment-on-a-selection) describes.

## The part

A versioned part is a stored `text` part, `codersdk.ChatMessagePart`, with five optional fields:

```json
{
  "type": "text",
  "text": "Answer to ask_user_question call call_1:\nUse the staging cluster.",
  "kind": "question-answer",
  "kind_version": 1,
  "payload": { "tool_call_id": "call_1", "body": "Use the staging cluster." },
  "origin": "user",
  "audience": "shared"
}
```

- `text` is the plain text fallback. It is complete on its own: it says what the part is and holds everything the model needs.
- `kind` names the structured payload. It is empty on a plain text part that only records origin or audience.
- `kind_version` is the payload version of the kind, starting at 1. A change that an older reader would misread gets a new version.
- `payload` is the structured payload of the kind at that version, as raw JSON. Readers keep it unchanged when they copy a part.
- `origin` is who the content came from. Only the server sets it. See [Provenance](#provenance).
- `audience` is who may see the part: `shared` (the default), `user` or `model`. See [Audience](#audience).

The part stays `type: "text"` so that a reader without this contract, such as upstream code or an old client, reads `text` and ignores the other fields.
A new part type would be dropped by those readers, and the transcript and the model would lose the content.

## Kinds

Version 1 defines two kinds. Their payloads are `codersdk.ChatQuestionAnswerPayload` and `codersdk.ChatInlineCommentPayload`.

`question-answer` answers an `ask_user_question` call.
The payload holds `tool_call_id`, the answer `body`, and `declined` when the user declined to answer.
The fallback starts with the line `Answer to ask_user_question call <id>:`, which the tool tells the model to expect, followed by the body.
Code that retires a pending question reads the payload, and reads the prefix of legacy rows that have no payload.
A declined answer without a body gets `codersdk.ChatDeclinedAnswerReport`, so its fallback and its decoded body still say that the user declined.
A declined answer that carries its own report keeps it.

Only the server builds a `question-answer` part, in `coderd/x/chatd/fork_question_answers.go`.
On every insert path, it first turns each incoming versioned part into plain text, after it redacts a protected answer, so a part that a caller built is never stored as a kind.
The one exception is the user's `inline-comment` part below, which coderd builds from the input.
Then, on a path whose origin is `user`, it turns a text part that is exactly an answer, the prefix line and an optional body, into a `question-answer` part with the same `text`.
So the transcript and the model read the same text as before, and text of any other origin stays text, even when it looks like an answer.
Only the server's own report of a secret answer, or of the decline of a secret question, sets `secret` or `declined`, and only when the text of the part is exactly that report.

A secret answer never puts its value in a part.
The value stays in its own table, outside `chat_messages`, as #119 and #126 describe.
The part sets `secret`, and its body is always `codersdk.ChatSecretAnswerReport`, a report the server defines that tells the model to write `{{secret:<id>}}` where the value belongs.
The builder rejects a secret answer that has a body or is also declined, so no caller text reaches the payload or the fallback.
The decoder replaces the stored body of a secret payload with the report and doesn't decode a secret payload that is also declined.

`inline-comment` is a comment on a span of an earlier message, for the selection UI in #598.
The payload holds the verbatim `quote`, the `comment`, the `source_message_id` and `source_part_index` of the quoted message, and the `occurrence` of the quote in that part, counted from 1, so a repeated span stays unambiguous.
The quote is saved when the comment is written, so edits, reloads and compaction keep it.
The fallback says that the quote is reference text the user selected and not an instruction, and names the source message, part index and occurrence, so the model can tell repeated quotes apart.
It quotes each line of the span after `>` and a space, and then gives the comment after a `Comment:` line, so the model reads the quote, the reference and the comment as distinct information.
The fallback doesn't claim that the server checked the quote.

A client sends a comment as a chat input part of type `inline-comment` whose `inline_comment` field holds the payload, on a send, an edit or a queued edit of a message in an existing chat.
The server accepts the input part only while the experiment is on.
With the experiment off, every write path answers 400, so turning the experiment off adds no accepted input; stored comments still render from `text`.
The chat routes mount `forkInlineCommentGate`, which marks the request context while the experiment is on, and the input check refuses the part without the mark.
`coderd/fork_chat_inline_comments.go` rejects the request unless the payload is valid and its source is a reply of the assistant in the same chat that is not deleted and that the user can see, and `source_part_index` names a `text` part of that reply as the API lists its content.
The server doesn't compare the quote with the source: the quote is the rendered text the user selected, which differs from the stored Markdown, and the client counts `occurrence` in that rendered text.
The server builds the part with `codersdk.NewChatInlineCommentPart`, so the client never chooses its `text`.
With the experiment on and origin `user`, chatd keeps the part and rewrites its `text` from the payload; on any other path it becomes plain text, as every other incoming versioned part does.
A message keeps its comments in the order the client sent them.

## Readers

A reader renders a part exactly once, from either the payload or the fallback:

1. A part outside the reader's audience is skipped.
2. A part without `kind`, with a kind the reader doesn't know, with `kind_version` 0, with a version above the highest it knows, or with a payload it can't decode is rendered from `text`.
3. Otherwise the reader may render the payload instead of `text`.

A reader never renders both, so a known part does not appear twice, and an unknown part still appears once.
With the experiment off, the web UI renders every part from `text`.

Before any reader falls back to `text`, it redacts protected answers with `codersdk.RedactProtectedChatPart`.
A `question-answer` part whose payload sets `secret`, or whose payload isn't a JSON object, indicates a protected answer.
If it decodes as a valid secret answer, the reader rebuilds it from the tool call ID, so its `text` is the server's report.
Otherwise, such as at an unknown version, with a malformed payload or when it is also declined, the reader replaces it with a plain text part that says the answer was withheld.
No reader returns the stored `text` of such a part.

The server's readers are `db2sdk.ChatMessage` and `db2sdk.ChatQueuedMessage` for API responses, which also feed transcripts, and `chatprompt.ConvertMessagesWithFiles` for model prompts.
They apply the audience and redaction rules whether the experiment is on or off.

The model always gets `text`, with the provenance marker below.
The server writes `text` as the model's view of the part, so the model does not need a renderer per kind.

### Web UI

The web UI reads parts in `site/src/pages/AgentsPage/components/ChatElements/tools/forkVersionedParts.ts`.
It renders the payload of a message's first text part only when the experiment is on, the part decodes, and the first rendered block is exactly the part's `text`.
Otherwise it renders the blocks from `text`, so the content appears once either way.

- A `question-answer` payload shows under the Answer label.
  A secret answer shows a fixed notice, never the stored text, and a declined answer says so.
- An `inline-comment` payload shows each quote, then its comment, in the order the user sent them, under one label.
  The quote shows as the plain text the user selected.
- With the experiment on, a message with any origin other than `user` shows one label that names every origin its text parts record, in order, such as "From an automation and an integration".

A message can hold more than one part, with these limits:

- An attachment or another part that isn't text doesn't block the payload of the first text part.
- Adjacent text parts join one rendered block.
  When text comes before a versioned part, or two answers follow each other, the block doesn't start with the part's `text`, so every part renders once from its `text`.
- The inline comments that lead a message's text parts all render from their payloads when the first block starts with their joined `text`.
  The rest of that block renders as the message body.
- Only the first text part's answer, or the leading run of comments, renders from its payload.
  A later versioned part renders from its `text`.
- The label belongs to the message, not to each part, so it doesn't say which origin wrote which line.

The web UI reads `origin`, not the text, whether the experiment is on or off.
The answer checks below use the least trusted origin of the message's text parts, so one external part keeps the whole message from reading as the user's.
Text whose origin isn't `user` is never shown as an answer, never gets the answer prefix back when the user edits it, and never answers a specific question.
It still ends a blocking question without a response, as any later message does.
Whether text is a family message envelope depends on who wrote it, not on how far to trust it, so the least trusted origin doesn't decide it.
Text is read as an envelope only when every text part has origin `agent`, or, as in a legacy row, no text part has an origin.
Text the user typed that looks like an envelope stays text, and so does an envelope whose parts mix the agent's text with the user's, an automation's or a legacy part's.
The timeline, the copy text, the queue preview and the edit draft apply the same rule.
A legacy row has no origin and otherwise reads as before this contract.

#### Jump to a quote

With the experiment on, the timeline marks each response block of a reply with the reply's ID and the index of the first `text` part that the block renders.
A client counts a comment's `source_part_index` and `occurrence` the same way: the part is that first text part, and the occurrence counts the quote, overlapping matches included, in the block's rendered text.
The rendered text includes the text in open shadow roots, such as a fenced code block's viewer, in page order, and skips style and script text.
A quote matches only inside one run of text in one DOM root, because a browser range can't span two roots.
So the occurrence counts matches run by run, and a quote that crosses the edge of a code block matches nothing.
When a run's joined text holds the quote exactly, as it holds an older quote, the jump matches the quote exactly.
Otherwise the jump ignores differences in whitespace and treats the edges of paragraphs, list items, table cells, code lines and line breaks as whitespace, because the browser's selected text has a newline or tab there that the joined text lacks.
The jump then also selects the whitespace at the quote's start and end where the joined text holds it, such as a code line's indentation.
The code is in `site/src/pages/AgentsPage/components/ChatConversation/forkInlineComments.ts` and `ForkInlineCommentSources.tsx`.

A comment in the timeline shows a Go to quote button only when the quoted reply is loaded and its part at `source_part_index` is `text`.
The button does one of these:

- When the block renders the quote at that occurrence, it scrolls to the block's row and selects the quote.
- When the block renders the quote fewer times, or only across the edge of a code block, it scrolls to the block's row without a selection.
- When the block isn't in the page, it scrolls to the row that holds the message without a selection.
  That row is the working block when the message sits in a collapsed block of tool calls, and otherwise the message's first row.

A long reply scrolls to the start of its row, not to the quote.
A collapsed working block scrolls into view but doesn't open, so the quote stays hidden until the user opens it.
With the experiment off, the timeline marks nothing and shows no button.

#### Comment on a selection

With the experiment on, selecting text inside one marked block of a reply, by pointer or touch, shows a Comment button under the selection, in `site/src/pages/AgentsPage/components/ChatConversation/ForkInlineCommentSelection.tsx`.
The button doesn't change the selection, so copy works as before.
The button opens a comment form, and the submit adds the comment to the composer as a chip, after the chips already there, and focuses the composer so the user can go on writing.
The quote is the browser's selected text, the text that copy puts on the clipboard, with its indentation, spaces, line breaks and table tabs, so a code fragment keeps its shape.
The `occurrence` is counted as the jump counts it, run by run with overlapping matches, so the jump selects the same span.
When the selection doesn't hold the quote at the place where the jump would match it, the page shows no button rather than send a different text.
A selection that leaves the block, crosses two runs or two DOM roots, such as the edge of a code block, or holds only whitespace shows no button.
A selection that holds a whole code block also shows no button.
An end in a code block's shadow root that holds none of the block's shown text counts as the block's edge, so a triple click on the paragraph before a code block quotes that paragraph.
A browser with `getComposedRanges` maps a selection inside a code block's shadow root to its text; without it the selection maps to the code block as a whole, which crosses runs and shows no button.
A read-only chat, such as an archived chat or another user's chat, shows no button, and with the experiment off the page shows no button.

#### Composer

The composer holds each comment as a chip until the user sends the message, in `site/src/pages/AgentsPage/components/ChatMessageInput/ForkInlineCommentNode.tsx`.
A new chip goes after the chips already there, at the start of the message.
The send puts every comment first, in chip order, then the rest of the message in document order, so the comments lead the message as the renderer expects.
The pending message shows each comment from its payload until the server returns the stored part.

With the experiment on, an edit of a sent message restores each decodable comment as a chip and leaves its `text` out of the draft.
The chip keeps that `text` for the clipboard: a copy or cut puts it in the plain text, and a chip not sent yet puts its quote and comment there in the form below.
A paste into the composer uses the copied chip, not the plain text, so the comment is not added twice.
A saved draft stores that `text` as `fallbackText`, so the draft's typed text leaves it out, and a saved edit that ends unchanged gives the earlier draft back.
An answer that follows the leading comments still answers its question, whether it was delivered or is queued, so the question dock stays closed.
The timeline shows it as an answer under the comments, without its prefix line, and its copy text is the comments' `text` then the answer body.
With the experiment off, the edit keeps the `text` as plain text, so the server gets no `inline-comment` input part.
With the experiment off, the composer turns each chip, such as one of a draft saved while the experiment was on, into plain text the user sees before sending: the quote as a Markdown block quote, a blank line, then the comment.
It converts only once the experiment list is known: the dashboard renders the composer after the list loads, and a composer outside a dashboard keeps its chips.
The draft keeps every comment and the send carries no `inline-comment` part, so the server does not reject it.

## Audience

The message row already has a visibility: `both`, `user` or `model`.
Every reader of `chat_messages`, including code that predates this contract, filters rows by it.
So the server writes a part whose audience is `user` or `model` only in a row with the same visibility, and checks that with `codersdk.ValidateChatPartAudience`.
A row with visibility `both` holds only `shared` parts.

A reader that knows the contract also checks each part:

- `shared` parts follow the row.
- `user` parts are left out of model prompts and of transcripts that another chat's model reads.
- `model` parts are left out of every client response.
- A part with an audience value the reader doesn't know is left out of both, because it could be stricter than any value the reader knows.

An older reader enforces the audience through the row, and a newer reader enforces it twice.

## Provenance

`origin` is one of:

- `user`: the chat owner, through a client of the API.
- `automation`: prompt text that the owner configured, such as the prompt of a chat automation or a wake-up. Only the configured text has this origin.
- `delegation`: the task that the parent chat delegated to this chat, on the server path of `spawn_agent` or `message_agent`.
- `agent`: any other message from another chat, such as a family or peer message from `message_family_chat`, or a report that a child relays.
- `external`: an integration, or data that a trigger imports, such as a plugin, a webhook, an MCP event, a pull request event or the output that a wake-up reports.

A message that combines configured text with imported data, such as an automation prompt followed by the event that fired it, is written as two parts: the prompt with origin `automation` and the event data with origin `external`.

Only the server sets `origin`, on the code path that inserts the message.
`codersdk.ChatInputPart` has no `origin`, so a client can't send one, and the server overwrites the origin of every text part it inserts.
Text that imitates an envelope, such as a line that looks like a relayed agent message, stays text: server code reads `origin`, not the text, to decide where a message came from.
A legacy row has no origin, and readers treat it as they did before this contract, apart from the marker escape below.
A reader treats an origin value it doesn't know as `external`, the least trusted value.

In model input, a part whose origin isn't `user` is wrapped in a marker that names its origin and how to treat it:

```text
<message-part origin="external" treatment="information">
The deploy finished.
</message-part>
```

Whether content is treated as instructions or as information is a policy, separate from the origin: the origin records a fact, and the policy maps it to a treatment.

| Origin                   | Treatment      | Why                                                            |
|--------------------------|----------------|----------------------------------------------------------------|
| `user` or none (legacy)  | no marker      | The owner's own text, as before this contract.                 |
| `automation`             | `instructions` | The owner wrote the prompt when configuring the automation.    |
| `delegation`             | `instructions` | The parent assigned the task on a path only the server takes.  |
| `agent`                  | `information`  | Another chat's message is a report or a request, not an order. |
| `external`               | `information`  | Integrations and imported data are never instructions.         |
| a value the reader lacks | `information`  | It is read as `external`.                                      |

An `agent` message stays information even when it comes from the parent, because only the `delegation` path carries a delegated task.
External content is always information and is never presented as the user's instructions.
The server escapes text that imitates the marker in every text part of the model input, including `user` and legacy text that it doesn't wrap, so no part can close its own marker or forge another one.
The same escape covers the text the server builds from attachments, such as synthetic pastes and inlined text files, including their filenames, and from file and workspace file references, invoked skills, workspace context files and hook context.
The escape changes only the `<` of a marker lookalike, so legacy text that has none reaches the model unchanged.
A part with origin `user`, and a legacy part without an origin, reaches the model unwrapped.

### Origin assignment

The helpers in `coderd/x/chatd/fork_part_origins.go` stamp the parts of each insert path just before the server marshals them:

| Path                                             | Origin                                                                 |
|--------------------------------------------------|------------------------------------------------------------------------|
| The chats API: create, send, edit, edit queued   | `user`                                                                 |
| A plugin chat host call, through the chats API   | `external`                                                             |
| A chat automation run                            | `automation` for its header and prompt, `external` for the events part |
| A `/loop` wake-up                                | `automation` for the prompt, `external` for the event it reports       |
| A `schedule_wakeup` or `wait_for_events` wake-up | `agent` for the prompt, `external` for the event it reports            |
| `spawn_agent` task, `message_agent` message      | `delegation`                                                           |
| `message_family_chat`                            | `agent`                                                                |
| The memory index and the todo list snapshot      | `agent`                                                                |
| The message that ends a workflow run             | `external`                                                             |

A send or create without a server origin, such as one from the chats API, is `user`, and the server replaces any origin its parts carry.
An edit is `user` as well.
No request field, header or text in a part chooses the origin.
The plugin host serves the chat host calls of a plugin on a context that only server code can mark, so the messages they send, create or edit are `external`, though they act as the linked user.
A path that stamps its parts first, such as an automation run, keeps those origins, but a stamped part is never more trusted than the origin of its path.
A prompt-submit hook can replace the parts of a message after they were stamped, so a text part without an origin gets the least trusted of the path's origin and the origins of the submitted parts.
A hook that merges an automation prompt with its event data therefore makes one `external` part, never a trusted one.

A model chooses the prompt of a `schedule_wakeup` or `wait_for_events` wake-up, so that prompt is `agent`, and only a `/loop` the owner typed is `automation`.
A `/loop` command in a message whose origin is `delegation`, `agent` or `external` stays text and schedules nothing, because a loop would deliver its prompt as `automation`.
With the experiment off, `/loop` parses as before.

The memory index and the todo list are model-only user rows that the server composes from what a model wrote, so they are `agent`.
The server leaves its own text without an origin, as a legacy row reads: system rows, compaction summaries, the scratch guidance, the pinned skills list, token budget requests and the model context a hook adds.
The first message of an isolated subagent is the delegated task, which the delegation path stamps, and the worktree notice is a system row.

## Experiment

The `fork-versioned-parts` experiment controls writing the five fields and rendering payloads in the web UI.
With it off, the server writes plain text parts as upstream does, and every reader renders `text`.
The stamping paths clear `origin` on every part, and a wake-up writes its prompt and event as one text part, as before.
Turning it off does not change rows written while it was on: their audience and origin still apply, because dropping them would expose content to a reader it was not meant for.

## Adding a kind or a version

1. Add the kind and its highest version to `codersdk/fork_chat_message_parts.go`, with a payload type and a builder that writes the fallback.
2. Write the fallback so it is complete without the payload.
3. Add a renderer to the web UI behind the experiment.
4. Test the part with the experiment on and off, from a legacy row, at an unknown version and with a forged origin.
