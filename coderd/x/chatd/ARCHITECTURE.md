# Overview of the architecture

Chatd has 4 main pieces:

- **core state machine**: describes how a chat's state in the database can change over time. It defines the valid states and transitions for committed chat data: status, messages, queued messages, pending actions, worker ownership, and the fields used to reject stale work. It's a specification implemented by [chatstate/machine.go](./chatstate/machine.go). Runtime components, such as the HTTP endpoints and the chat worker, use it to ensure that they modify the state only in valid ways.
- **API surface**: the HTTP endpoints that coderd exposes. Responsible for: creating chats, sending messages, editing messages, updating metadata, managing the queue, interrupting active work, and submitting tool results. These are used by the client, usually via the browser, to interact with chats.
- **chat worker**: lives inside every coderd replica. It acquires chats, calls the LLM API, executes tools, handles interrupts and tool-result waits, and commits completed outcomes through the core state machine.
- **stream loop**: powers `GET /api/v2/chats/{chat}/stream`, the WebSocket endpoint that the UI uses to consume a live chat. It combines two kinds of data: messages committed to the database and streaming message parts emitted by the chat worker. It receives notifications over pubsub whenever the chat state is updated, fetches messages from the database, and connects to the coderd replica that currently owns the chat to relay the streaming message parts to the client.

# Gateway attribution keys

Chatd attributes AI Gateway requests with a synthetic API key owned by the chat owner, one key per user. There is no mapping table: the key is found in `api_keys` by its deterministic token name, `chatd_<owner_id>_session_token`, excluding `login_type = 'token'` rows. Token names are unvalidated user input, so the login type filter ensures chatd never picks up (or extends) a real bearer token a user created with the colliding name. Synthetic keys are minted with the owner's login type, which is never `'token'`. All chatd AI Gateway attribution resolves the key from `chats.owner_id`; callers do not provide the key ID.

Synthetic keys expire after 30 days. When less than 24 hours remain, chatd extends the expiry of the existing row in place instead of replacing it, because an in-flight generation may have already delegated the current key ID to the gateway. The key ID is therefore stable for the lifetime of the user. Mints and extensions are serialized with a per-user advisory lock, since the partial unique index on token names only covers `login_type = 'token'` rows. The generated token is discarded, so the stored key cannot be used as a bearer credential, and it carries a minimal scope as defense in depth.

Messages and queued messages no longer carry `api_key_id` columns; attribution is resolved solely from `chats.owner_id`. The drop migration discards any IDs stamped by older replicas, and its rollback restores the columns as nullable without backfilling them.

Deleting a synthetic key (password reset, explicit key deletion, dbpurge of long-expired keys) does not touch chat messages, queued messages, or their version fields. Chatd mints a replacement on the next request without mutating history. User suspension and deletion still block delegated gateway authorization.

# Core state machine

The core state machine describes how a chat's execution state in the database can change over time. A fundamental component of the state machine is the set of valid **states** it can be in. We will consider 2 kinds of states: **execution states** and **ownership states**. These states let us describe what the runtime components of chatd can do with a chat at a given point in time.

## What constitutes a chat's state?

We say that the following data constitutes a chat's **execution state**:

- chat status on the `chats` table, such as `waiting`, `running`, `interrupting`, `requires_action`, `error`, or `paused`;
- the `archived` marker on the `chats` table;
- message history in the `chat_messages` table, including the `revision` field;
- queued user messages in the `chat_queued_messages` table, including the `position`, `created_by`, and `busy_behavior` fields;
- `worker_id` and `runner_id` fields on the `chats` table (ownership fields);
- the `last_error` field on the `chats` table (last error message from the agent loop);
- the `retry_state` field on the `chats` table, a JSONB object that stores the last error message encountered by the agent loop, and information about when the next retry will be attempted;
- the `snapshot_version`, `history_version`, `queue_version`, `generation_attempt`, `retry_state_version` fields on the `chats` table, defined later in the document;
- the `requires_action_deadline_at` field on the `chats` table (pending-action deadline, defined later in the document);

There is other data that is held in the database and is associated with a chat, but it's not part of the execution state:

- title;
- labels;
- pin order;
- workspace binding;
- model configuration;
- plan mode;
- project binding;
- project memory;
- file links.

Fork experiments add chat-associated tables of their own, and the core state machine never reads any of them and writes only one, through a fork hook described below: they are metadata like the list above. Most are feature data owned by fork code and described with their feature: the chat todo list in `chatd.chat_todos` (fork-chat-todos), pinned skills in `chatd.chat_pinned_skills` (fork-pinned-skills), plugin packs turned off for a chat in `chatd.chat_excluded_plugin_packs` (fork-plugin-packs), wake-ups in `chatd.chat_wakeups` with their runs in `chatd.chat_wakeup_runs`, the delivered runs of each chat per hour in `chatd.chat_wakeup_run_counts`, and the entries a `wait_for_events` wake-up watches in `chatd.chat_wakeup_watches` (fork-chat-wakeups), per-organization wake-up caps in `chatd.chat_organization_wakeup_caps` (fork-chat-wakeups), the excerpts of the recall index in `chatd.chat_recall_chunks` with `chatd.chat_recall_cursors` and `chatd.chat_recall_settings` (fork-chat-recall), sent `message_agent` calls in `chatd.chat_subagent_messages` (fork-nested-subagents), chat notes in `chatd.chat_notes` (fork-token-budget), the notes calls that changed a note in `chatd.chat_note_calls` (fork-token-budget), and the per-organization compaction setting in `chatd.chat_organization_token_budget` (fork-token-budget). A pack turned off on a chat or any of its ancestors stays off for that chat even when the project or a chat enables it, because the pack gate removes the exclusions last. Each set column of `chat_organization_wakeup_caps` replaces one of the default daily wake-up caps (chat runs, organization runs, chat spend, organization spend, over a rolling 24 hour window), and the worker reads the row before each wake-up run.

The nested call journal (fork issue #720) is the storage for the tool calls that `coder tool call` makes from inside one bash call. It belongs to the `coder tool call` path of fork issue #717, not to an experiment. It sits beside the transcript, not in it: a nested call adds no chat message and does not change `snapshot_version` or `history_version`, and the provider sees only the outer bash call and its output. The core state machine never reads or writes the journal. So far the journal is a schema with its forkdb queries, dbauthz checks and dbmetrics wrappers, the service in `coderd/x/chatd/forkclijournal`, described below: the write path, the lifecycle and the readers, two HTTP routes that serve the readers, a dbpurge step that clears old payloads, and the journaled coordinator of the script tool call path, described with the dispatcher below. Outside that package only the journaled coordinator and the server control path write the journal. The script path creates that coordinator for each `bash` call of a CLI step, and the server control step described below calls that path. Since #729 every chat step is a CLI step except those the switch below names. Four tables hold the journal, and each cascades on delete of the chat:

- `chatd.chat_nested_calls` holds one row per call, keyed by the request ID that the CLI assigns before the first dispatch. The row binds that ID to the organization, the chat, the assistant message that holds the outer bash call, the outer provider call ID, the server-set actor, agent and process, the tool, any rewrite attribution, and an input digest (sha256 of the request ID and the raw input, so the binding holds after redaction and after the payload purge). `InsertChatNestedCall` inserts only for an assistant message of the chat that is not deleted, in a chat of the organization that is not archived. A second insert of the same request ID returns no row and keeps the first binding, and two identical calls with different request IDs stay two rows. Table checks bound the stored input, result, associations and identifiers. The caller redacts input and result before the write. `touched_paths` holds the paths a built-in file tool call reads, writes or edits, from the input it runs with, for the scoped rules of a later turn (fork issue #721). It is NULL for a call that touches no file, and a check bounds it to 1 to 64 non-empty paths. It is server-only.
- `chatd.chat_nested_call_effective_inputs` holds the effective input of a call that a `pre_tool_use` hook rewrote: the exact JSON bytes the tool runs with, since `chat_nested_calls.input` keeps the redacted input the CLI sent. Its key is the request ID, and it cascades on delete of the call. A call that no hook rewrote has no row. The input is text, so its bytes are not normalized, and dbcrypt encrypts it. An input above 256 KiB is not stored: the row keeps only its length, so no reader takes a cut copy for the whole. `dbcrypt rotate`, `decrypt` and `delete` cover the table. It is server-only.
- `chatd.chat_nested_call_events` holds the ordered events of the calls of a chat. `chat_seq` orders all events of the chat for the live stream, and `seq` counts the events of one call from 1, unique per call, so a reader can drop a duplicate or reordered event. A foreign key on the request ID and the chat stops an event from naming the call of another chat.
- `chatd.chat_nested_call_cursors` holds the last `chat_seq` of each chat. `AppendChatNestedCallEvent` takes the next value under the cursor's row lock, which it holds until the transaction ends, so the events of a chat commit in `chat_seq` order and a stream cursor never skips one. A failed append does not move the cursor. The append takes a key share lock on the chat row before the cursor row. A fenced claim locks the chat row and then appends, so both take the two locks in the same order, and an append outside that transaction cannot deadlock with it. `TestChatNestedCallEventLockOrder` in `coderd/database/forkdb` covers it.

The schema fixes the states a call can be in: `started` and `associated` while it is open, and the terminal states `completed`, `denied`, `canceled` and `uncertain`. A check requires `finished_at` to be non-null exactly when the state is terminal. Events use the same states plus `delivery`, which marks one hand-off of an outcome to the CLI, and `deliveries` on the call counts them. `associations` holds at most 16 children, runs or processes that the call created. `replay_safe` records the tool's declaration when the call started, so a writer can tell whether running a lost call again is safe.

`lease_owner` and `lease_expires_at` name the worker that runs an open call. `UpdateChatNestedCall` is a compare and swap on `fence`: it changes the row only while the fence still holds the value the caller read with `GetChatNestedCallForUpdate`, so a writer that lost the call gets no row. `GetChatNestedCallForUpdate` takes a key share lock on the chat row before it locks the call row, so every journal write takes the chat, then the call, then the cursor, and a write that starts with the call row cannot deadlock with a fenced claim. `TestChatNestedCallForUpdateLockOrder` in `coderd/database/forkdb` covers it. A takeover passes `new_fence = fence + 1`. `ListChatNestedCallsLeaseExpired` lists the open calls of every chat whose lease expired, for a sweep after agent or worker loss.

`read_chat_transcript` and `chat_history` read the nested-call journal once per request. A completed nested call by either reader keeps its assistant Bash call and replaces only its result with `Left out: this output can hold an earlier transcript.` Missing journal rows leave the output visible. `chat_history` search excludes those rows in SQL before its limit.

The transcript decides what readers see: edit and truncate only mark messages deleted, so the journal keeps their calls, `ListChatNestedCalls` and `ListChatNestedCallEvents` hide the calls and events of deleted messages, and a restore of the message shows them again. `ListChatNestedCallTouchedPaths` reads only the calls of the assistant message and provider call ID pairs its caller passes, and the next turn passes only the bash calls of its prompt rows. `PurgeChatNestedCallPayloads` works in batches on calls that finished before a cutoff. It clears their input, deletes their effective inputs, keeps only the status and error code of their result and only the code of their event errors, and sets `payload_purged_at`. The rows, the digests, the events, `rewritten_by` and `touched_paths` stay, so the binding outlives the payload and a failed call still reads as a failure. dbpurge runs it on each tick, every 10 minutes, for the calls that finished more than 14 days before the tick, at most 1000 per tick.

Chat-scoped reads need chat read, writes and row locks need chat update, the lease sweep needs site-wide chat read, as chatd has, so neither an organization admin nor the owner of a listed chat can list it, and the purge needs system delete.

The write path is `forkclijournal.Journal`. Each method runs in one transaction and appends the event of every state it writes in that transaction, so the `seq` of each call grows by one and `chat_seq` has no gap. A takeover and a renewal keep the state and append no event. `BeginTx` is `Begin` on the store of a transaction the caller holds, so the claim commits and rolls back with that transaction. `Begin` records a call before its dispatch and returns a decision with the fence the caller must use:

- A new request ID inserts the call as `started` with a lease of `DefaultLease` (one minute) and returns `Dispatch`.
- A retry locks the row and compares the stored binding with the request: organization, assistant message, provider call ID, actor, process, tool and input digest. A difference fails with `ErrBindingMismatch`, and the call does not run.
- A finished call returns `Replay` with the recorded result, and the tool does not run again.
- An open call with a live lease fails with `ErrBusy`, which the CLI may retry.
- An open call whose lease expired is lost. A lost call runs again only when its row and the retry both declare it replay safe, so a call that the retry no longer declares safe, because its replay wrapper went off, never runs again. If it runs again, `Begin` takes it over with `fence + 1` and returns `Dispatch`, also when it recorded associations, because the tool returns what its first run created by the tool call ID. Otherwise, if it recorded no associations, `Begin` ends it `uncertain`, moves the fence and replays that outcome, because the tool may have run. If it recorded associations, `Begin` takes it over and returns `Reconcile`: the caller resolves the call from those associations under the new fence and must not run the tool again.

`Finish` writes the outcome under the fence of the claim and clears the lease. A tool error is a `completed` call with an error result. A stale fence fails with `ErrFenced`. On a finished call, a repeat of the same outcome succeeds, because `result_digest` is the sha256 of the full result, and a different outcome fails with `ErrConflict`. `Renew` extends the lease of an open call under its fence. `Deny` inserts a call that policy refused as `denied` with no lease, and a retry of it returns the stored result. `Deny` for a request ID that is bound to an open call fails with `ErrConflict`. `CallError` maps these errors to contract error codes: a binding mismatch or a missing target is invalid input, a live lease is busy, and a stale fence or a conflict is uncertain.

`RecordAdmission` writes what an open call runs with after its `pre_tool_use` hooks, under the fence of the claim, before the tool runs. One statement adds the call's paths to `touched_paths`, keeping the first 64 distinct paths in order, and, when a hook rewrote the input, sets `rewritten_by` and writes the effective input. It returns how many distinct paths the call had before that cut. A stale fence or a finished call fails with `ErrFenced`. A write that commits before the worker is lost leaves the call open, so `Begin` ends it `uncertain` as any lost call, and the record says what it may have run with. A takeover that dispatches the call again clears the rewrite and the effective input first, because the call runs again from the input the CLI sent and its hooks record their rewrite again. `EffectiveInput` reads, in one snapshot, what a call ran with: the input the CLI sent when no hook rewrote it, the stored bytes, only the length of an input above 256 KiB, or that the input is gone after the purge or `dbcrypt delete`. It is for the server.

The write path redacts and bounds what it stores. Input, results and event errors pass through `chatdebug.RedactJSONSecretsKeepFlags`, which redacts by key name like `RedactJSONSecrets` but keeps true, false and null, because none of them can hold a secret and a reader needs the `secret` flag of a question. Rows stored before that change keep the redacted flag. An input above 64 KiB is stored as a placeholder with its size. A result above 256 KiB drops its content, then its attachments, and keeps a notice with the original size. Error messages keep at most 1 KiB. Only the input digest binds a retry, so redaction does not break replay. `Start.NoAttach` binds too, through `CallDigest`, so a retry that changes `--no-attach` is a binding mismatch. A call without `--no-attach` keeps the digest of `InputDigest`, so rows from before the flag still bind. A replay after the payload purge returns the kept status and error code with a notice. A result that cannot be read, or a kept status that does not match the state, replays as `uncertain`.

The result row also keeps the tool's user result, for the UI. `FinishWithUserResult` writes it with the outcome, `Finish` writes none, and `Snapshot` and the call of an event return it as `Call.UserResult`. It counts in the result digest, so a repeat with a different user result, or without one, fails with `ErrConflict`. Over 256 KiB it goes first, before the content and the attachments, with no notice. No replay and no result that reaches the CLI carries it.

The lifecycle methods follow the same rules: each call they change is changed in one transaction, with one event for each state they write. `Associate`, `Cancel` and `Deliver` change one call each.

- `Associate` adds a child, run or process that an open call created, under the fence of the claim, and appends an `associated` event. A repeat of the same association changes nothing. A call keeps at most 16, and a finished call or a stale fence fails with `ErrFenced`.
- `Cancel` ends an open call for a reason and moves the fence, so the worker that runs it cannot record a result after it. A replay safe call with no associations ends `canceled`. Any other call ends `uncertain`, because the tool may have had its effect. A finished call keeps its outcome, and `Cancel` returns that status.
- `Release` gives up the lease of an open call under the fence of its claim, with no outcome and no event, so the next claim finds it lost at once and takes it over by the rule of a lost call above. It sets `lease_expires_at` to the time of the journal's clock, which claims and renewals use too. A stale fence or a finished call fails with `ErrFenced`.
- `Deliver` counts one hand-off of a finished call's outcome to the CLI and returns the attempt number, from 1. The first 8 deliveries each append a `delivery` event with that attempt. Later ones only raise `deliveries`, so a CLI that retries in a loop cannot grow the event log. An open call has no outcome to deliver and fails.
- `Sweep` ends the open calls whose lease expired more than a grace period ago, up to a limit per run, from `ListChatNestedCallsLeaseExpired`, for a worker or agent that was lost when no retry came. It lists the candidates outside any transaction, then locks each one again in a transaction of its own and skips it if the fence moved, the call finished, or a renewal extended the lease after the list. It ends the others as `Cancel` does. A call of an archived chat ends the same way. A call whose chat was deleted after the list went with the chat by the cascade, and the sweep skips it without an error. A candidate that fails is logged at warn with its chat and request IDs, never its input, and the sweep goes on with the next one. It returns how many it ended with the failures joined. The end of its context stops it at once, without a log.
- Each chat worker runs the sweep (`runForkCLIJournalSweep` in `fork_cli_journal_sweep.go`) every 30 seconds as chatd, with a grace of `DefaultLease` and at most 100 calls per run, until the worker stops. Every replica runs it, and the lock of each candidate keeps two sweeps from ending a call twice. It runs whatever experiments are on, because a lost call of any chat must end. A swept call reads as the retry of a lost call reads: a script call of the Bash CLI is not replay safe, so the sweep ends it `uncertain`, and a later retry replays that `uncertain` outcome.

The readers return the stored, redacted payloads. `Snapshot` returns a page of 1 to 200 calls of a chat in the order of their assistant messages and then in start order, paged by assistant message, start time and request ID, with the position of the next page. A first page can start at one assistant message and end before another, and the pages after it keep the end. `chat_nested_calls_message_idx` has that order, so a bounded read does not scan the older calls of the chat. The index `chat_nested_calls_chat_id_idx`, by start time alone, serves only a server from before that order. A call carries its state, its last `seq`, its associations, its delivery count, its input and, once finished, its result. After the purge the input is empty and the result keeps only the outcome. `Snapshot` also returns the chat's cursor, which it reads before the calls. An event that commits between the two reads can show in both, and a reader drops the copy by its `seq`. An event that commits after the page query shows only in the stream. A reader streams after the cursor of its first page, so no call falls between the pages and the stream. `Events` returns the events of a chat after a `chat_seq`, in order, each as a contract event with the call's key, tool and rewrite attribution and with its own `chat_seq` as its cursor, and the `chat_seq` to read after next. The last event of each call in one read also carries the call as it is stored at that time, the same view as in a snapshot, so a reader needs no new snapshot to show the change.

Two routes in `coderd/fork_chat_nested_calls.go` serve the readers. They sit under `/api/v2/chats/fork/{chat}` behind the API key and `httpmw.ExtractChatParam`, with no experiment, so a user who cannot read the chat gets 404 from both, through dbauthz. `swagger.json` lists them, and the generated API reference pages skip them. Neither returns the effective input or `touched_paths`, and a recorded admission appends no event.

- `GET /nested-calls` returns a `Snapshot` page as `codersdk.ChatNestedCallSnapshot`: the cursor, the calls and `next_page`, which is empty on the last page. A finished call carries its `user_result` when the tool set one. `limit` is the page size, 1 to 200, 50 by default. `page` takes the `next_page` of the page before. That token also holds the cursor of the first page, so every page of one snapshot returns that cursor. `min_message_id` and `before_message_id` select the calls from one assistant message on and before another. The token holds the end bound and the message of its last call, so a request with `page` takes no bound. A bad limit, bound or page, such as a token from before the message order, answers 400.
- `GET /nested-calls/watch?after=N` is a websocket that sends each event after cursor `N` as `codersdk.ChatNestedCallEvent`, with its cursor, in order. It ignores the message bounds of a snapshot, so it also sends the events of calls outside them. The last event of a call in one batch has the call in `call`. It reads the first batch of 100 events before it accepts the websocket, so a bad `after` answers 400 and a failed read answers 500. The journal publishes no change, so the watch then reads `Events` again every second, and at once after a full batch. A failed read ends the stream. A client that watches again after the last cursor it handled loses no event and sees none twice. A client that watches only while the chat is active or a call is open gets the calls that a background script makes in an idle chat late, when it watches again. The events of a deleted message do not show.

The dispatcher in `fork_cli_dispatch.go` runs one tool call that a bash script makes through `coder tool call` with the same steps as a model tool call, against the tools of the turn. The script path calls `Dispatch` through the coordinator below on every CLI step. Only the server control path below shares its steps today. `Dispatch` writes no journal, and only the journaled coordinator described below runs it with one. `Dispatch` takes a `forkclitool.Grant` and an invocation that holds the request ID, the catalog tool ID and the raw input, and returns a `forkclitool.CallResult` with the hook results, the billed runtime and an error that fails the turn. The invocation names no tool by its display name, so a call binds to the tool its ID names and never to whichever tool carries a name. It admits a call in this order and refuses it with an error result at the first step that fails:

- A zero request ID is `invalid_input`.
- The grant must be complete, name the dispatcher's scope and not have expired, or the call is `grant_expired`. The scope is the bash call that runs the script: the actor, the organization, the chat, the agent, the workspace, the process and the provider call ID of the bash call. `mintGrant` issues a grant for that scope with the digest of the current catalog and policy and an expiry. The script path sets the scope from the server's record of the bash call, and the bridge mints the grant when it starts the process, so nothing the script sends widens it.
- The call then reads one snapshot of the turn's tools and policy, and it binds, is classified and runs against that snapshot, so it never runs a handler other than the one that was authorized. The digest covers the catalog version and, for each entry the catalog lists, its ID, name, disposition, deferred flag, description, full input schema and the authority the policy gives it. A digest that is not the grant's is `grant_expired`, so any listed change of tools or policy since the grant was issued expires it, even a change to another tool. A snapshot that cannot be read is `internal`. An entry whose input schema does not encode is refused as `unavailable`, with a null schema and that refusal in the digest, and the other entries keep their decision, so one broken listing cannot fail every call of the turn. The dispatcher logs that warning once per tool, through a set that every copy of the dispatcher shares by pointer. A dispatcher without the set logs it on every snapshot.
- The tool ID binds to exactly one catalog entry. A malformed ID is `invalid_input`. An ID that no tool of the turn carries, which includes a tool outside the active tools that is not deferred, is `unknown_tool`. An ID that more than one tool carries, or the name of the bound tool when another tool of the turn, active or not, carries it too, is `unavailable`. This runs before the catalog's own deduplication could pick one of them.
- Hard limits come next, and no classification lifts them. A provider tool, a dynamic tool, and the shell and discovery tools `execute`, `bash` and `find_tools` are `unavailable`, so a script cannot reach a client handler, start another shell or rediscover tools. So are an entry the catalog does not list and a built-in tool the turn does not offer. A built-in tool that stops the turn, must be the only call of a step, is an unbilled subagent tool, or that the catalog marks standalone is `standalone_required`. Only an entry the catalog marks as a workspace CLI tool, or a built-in tool the catalog marks native, reaches the classifier, so the catalog disposition is a ceiling.
- The trusted classifier can only narrow that ceiling. It sees the tool's identity: its catalog ID, its name, whether it is built in, its source, its MCP server config ID (zero for a tool with none), its workspace MCP server name, its disposition, its full input schema and its info. It answers script, standalone or unknown. Only script admits the call. Standalone on a built-in tool refuses it as `standalone_required`, and any other answer, or no classifier, refuses it as `unavailable`. So an unclassified tool, MCP tools included, is never reachable from a script. Each call classifies every listed entry again, so a policy change between discovery and the call applies. `forkCLIClassifyTool` in `fork_cli_classify.go` is the classifier, and the production turn source of #729 sets it. It makes every MCP tool of the four MCP sources that the catalog marks as a workspace CLI tool script, makes a builtin script when the catalog marks it as a workspace CLI tool or native, so `attach_file` is reachable from a script, and refuses everything else.
- The input passes the validation of a model call, or the call is `invalid_input`, then the `pre_tool_use` hooks. Input that is not JSON gets the text of a model call. Any other mismatch gets the text of `forkSchemaErrorText`, described with the control actions below. A denial ends the call `denied`. A failed hook dispatch fails the turn, unless the caller's context ended, which cancels the call. An invalid input override from a hook also fails the turn.
- The tool runs alone through `chatloop.ExecuteLocalTools`, with the billing of a model call, and the `post_tool_use` hooks run once on its result. If it stops after the tool started, the call is `uncertain` with the runtime billed, and if it stops before, the call is `canceled`. A journaled call that is replay safe and stops because its task runs again ends neither way. The task runs again when its worker released it, by a server stop, a lost runner lease or another owner, or when its attempt timed out. `releasable` and `release` in `fork_cli_release.go` then stop the renewal and call `Journal.Release`, with no post hook, so the rerun takes the call over and runs it again under the same tool call ID, its pre hooks included. A release that fails logs at warn, and the call waits for its lease to expire. Any other call ends as before: a call that is not replay safe and did not start stays `canceled`, so the rerun replays that outcome.

A call that fails the turn, by a pre or post tool use hook or an invalid override, returns `turn_failed` with a fixed message, exit code 1 and no retry, whether or not the tool ran. The result keeps none of the raw error, which may hold hook output, so every attempt reads the same.

The result keeps only what the model would read: the text of the tool's output. Media is dropped with a notice, client metadata and provider metadata stay out, and a tool error is `tool_failed`.

The result also lists in `Attachments` the files the tool stored in the chat. A tool stores a file through the same hook as a model call, and in a nested call that hook is `forkCLIStoreAttachment` in `fork_cli_media.go`. It stores the file with the owner of the chat and the organization of the workspace, as `storeChatAttachment` does, and links it to the chat under the chat's attachment limit. The ID is a UUIDv5 of the chat, the bash call's tool call ID, the request ID and the index of the file in the call (`forkCLIFileID`), so a rerun of the call finds the file it stored and links it again. `forkStoreFileOnce` in `fork_attachment_replay.go` does this for nested and native calls. The first stored content wins when the workspace file changed since, because the user may have seen it, and the result has the name, type and size of the stored file. A file with that ID that has another owner or organization, or that another chat links, is never reused, and the tool gets an error. A call that has no stable tool call ID, such as a repeated provider call ID, stores nothing, and the tool gets `errForkCLIFileKeyMissing`. Each attachment has a state: `attached`, `saved` for a call with `--no-attach`, or `withheld`. While the chat holds secret answers, `attach_file` does not run, for the model or in a nested call (`secretAnswerTool` in `fork_secret_answers.go`). It returns `attachWithheldNote`, the CLI gets `tool_failed` with no attachments, and no file is stored (`TestForkCLIMediaSecretWithheld`). Another tool that stores a file in a nested call while the chat holds secret answers, such as `propose_plan`, marks it `withheld` (`forkCLIMediaWithhold`). A withheld attachment carries no file ID and its name is scrubbed as the result is, and the file stays linked as it would for a model call. The calls of one bash script store at most 8 files together (`forkCLIBashMaxFiles`). The bridge counts them in `forkCLIFileSlots`, a call over the bound gets `errForkCLIFileCap` and stores nothing, and a store that fails gives its slot back. A literal server call runs one tool, so it has no bound. A call that stops after it started keeps the attachments it stored. `forkCLIUserResult` reads the user result from the client metadata of the tool result, at most 64 KiB, and only the journal stores it.

The outcome also keeps the file paths of a built-in `read_file`, `write_file` or `edit_files` call that started, for the glob-scoped rules of a later turn. A call started when its handler was invoked, so a call that ended before that, by a refusal, a denial, invalid input or a cancellation, records none. They are the paths of the input after the `pre_tool_use` hooks, so a hook that moves a call to another file names that file, and a secret answer stays a placeholder. The field is server-only evidence: nothing serializes, logs or prompts it. The same path strings can still appear elsewhere, in the input the script sent, in hook input or output and in the tool's output. A journaled call records the paths, and the input when a hook rewrote it, with `RecordAdmission` after its hooks and before it runs. The record keeps at most 64 paths of at most 4096 bytes each and logs the count of the paths it cuts, without the paths. If the write fails, the call does not run: it is `canceled` when the caller's context ended and `internal` otherwise, with its hook results kept. A call that no hook rewrote and that touches no file writes nothing more. The next turn reads the recorded paths in `fork_cli_touched_paths.go`. `forkResolveTurnWorkspaceContext` adds them to the paths of the model's file calls before it resolves the scoped rules, for a chat with a workspace. It takes the assistant message and provider call ID of each model `bash` call in the prompt rows, skipping without a parse every row whose raw content lacks the quoted `bash` name, and runs no query when there is none. `ListChatNestedCallTouchedPaths` returns the paths of the calls of those pairs in the order they started. A read error fails the step, so the turn retries instead of building a prompt without those rules. The reader sees only the bash calls of the prompt rows, so compaction and an edit that deletes the message drop their paths and a restore brings them back. The purge keeps `touched_paths`, so a purged call still attaches its rule. A call whose admission committed but that never ran still attaches the rule of the path it would have touched, as a denied model call does. A replay records no second path. The script path journals every `bash` call of a CLI step, so the next turn reads the paths of those calls. The evidence is stricter than the model path, which matches every persisted tool call part by its name, denied and invalid calls included. A replayed call and a tool of another source with the same name record no paths.

The coordinator in `fork_cli_coordinator.go` runs the concurrent calls of one script with the rules of one model step. The script path creates one for each `bash` call. `Call` refuses a call once the script's calls have ended (`canceled`), a request ID that the script already used (`invalid_input`), and a call above the shared limit of calls in flight (`busy`). Every other call goes through the dispatcher, which reserves a place for it after authorization and before its `pre_tool_use` hooks. The order of those reservations is the order of the calls. Calls that reach the server at the same time have no defined order between them.

- A call of a serial tool waits until every earlier call has ended and holds every later call until it ends. Calls with the same order key run one after another, and each sees the results of the earlier calls of its key, as in a model step. A `pre_tool_use` hook that adds, changes or removes a call's order key fails the call as `invalid_input`, because the call already holds its place in the queue of the old key.
- After a call of a halting tool fails, by a tool error, a hook denial, invalid input or not running at all, the later calls of that tool do not run and end with the tool's halt message as `tool_failed`.
- A call ends after its `post_tool_use` hooks. A call that ends before it is admitted, by a refusal or a cancellation, frees its place only after the calls it follows have ended, so a later call never overtakes them.
- The first error that fails the turn is recorded before the failing call ends, so no call that waits for it starts. After a turn failure or `Close`, no call is admitted and running calls are canceled. A call that did not wait for the failing call may already be running, and it ends `canceled` or `uncertain`. `Close` waits for the running calls.
- `Close` returns the billed runtime of each billed call that ran. `Runtime` counts each moment in which any call ran once, and `Uncovered` is the part that falls outside the billed interval of the bash call that ran the script. Only that part adds to the bash call's charge.

The shell hooks in `fork_cli_shell_hooks.go` run the tool use hooks of one `bash` call. `forkAdmitCLIStep`, the script path, the server control step and the client pending submission call them, on a CLI step. A `bash` call runs them instead of the generic pre and post tool use hooks, never both. Hooks see the call once, as an `execute` call with the same call ID, so a policy written for `execute` applies to `bash` and a hook that matches only `bash` does not fire. The call keeps its `bash` name, call ID and description for the transcript. The tool calls a script makes run their own hooks through the dispatcher, so every hook runs once per call. A client control action also runs the hooks of its client tool, once, under that tool's name, as the park and the submission below describe.

- `Pre` decodes the input strictly: `command` and `description` are required, and unknown, repeated or case folded keys, trailing data and a negative or overflowing `async_after_ms` are refused before any hook runs. `Admit`, the caller's shell policy, then checks the input, and a nil `Admit` refuses every call. A call whose context ended before the hooks, or whose hook dispatch failed after its context ended, is refused as canceled. Any other failed hook dispatch fails the turn.
- Hooks see the input in the shape of `execute`: `async_after_ms` 0 becomes `run_in_background: true`, an omitted threshold becomes `timeout: "1m0s"`, the bash default, and a positive threshold becomes its exact duration. The threshold hands the command off to the background and does not kill it. The description is not shown, because `execute` has no such field.
- A denial returns the hook's result under the `bash` name. A rewrite maps back to bash input: only `run_in_background: true` gives 0, a timeout gives its milliseconds, and a `1m0s` timeout on a call that omitted the threshold, or no timeout, keeps the threshold omitted. The description stays. A rewrite with unknown or ambiguous keys, a `workdir`, no command, or a timeout that is longer than 128 bytes, invalid, negative, rounded by `time.ParseDuration`, not whole milliseconds, or zero without `run_in_background` fails the turn as a hook failure. `Admit` checks the rewritten input again before any effect, and a refusal ends the call with an error result, so a rewrite never gets more than the policy allows.
- `Post` runs the `post_tool_use` hooks on the result presented as `execute`, and a failed dispatch fails the turn.
- `execute` runs a command that ends in a single `&` in the background. The presented input does not show that, the same as for a direct `execute` call before its handler runs. Background detection for bash belongs to #723 and #724.

`admitForeground` in `fork_cli_foreground.go` decides how one `bash` call may run before anything runs. Only `preflightShell` and `forkAdmitCLIStep` call it, and only on a CLI step. It returns a script, discovery, control, bootstrap or a refusal. A command longer than `forkclicommand.MaxCommandBytes` is refused as too large before any parse, even with a shell, so it is never a script that hides a control action. `CalledTools` returns nothing for such a command. A command within that bound but with more than `MaxArgs` words is still a script candidate.

- The turn has a shell only when the server reports the workspace shell `ready` and the turn offers exactly one active built-in `execute`. An unknown, detached, stopped, building or build failed shell is no shell, and so is a missing, inactive, deferred or duplicate `execute`. A script is only a candidate for that shell. It authorizes no tool, and the dispatcher still decides each call the script makes.
- A control action is a tool the dispatcher refuses to scripts as standalone: lifecycle and question tools, and a tool the turn's restrictions or classifier make standalone. A dynamic tool that the catalog lists as `standalone_cli` is also one, routed to its client and never to a server handler. Each needs a unique name. No MCP or provider tool is a control action.
- A control action is admitted only as the whole command: one literal `coder tool` call with inline input, in the foreground. It keeps the foreground whatever threshold the call sets, and `async_after_ms` 0 is refused. The input of a server control action must match the tool's schema under `validateBuiltinToolInput`, the same check as a direct call, so missing or mistyped fields are refused as `invalid_input`. `forkSchemaErrorText` in `fork_schema_errors.go` writes the message for every `coder tool` path. It names up to 3 fields by path and what the schema expects of each: the type, the accepted values, a bound, that the field is required, or the known fields when there is an unknown one. It is made of the schema only and never quotes a value or an unknown field name of the input, or the validator, because each can hold a secret. It stays below the 1 KiB of the journal. The walk of an array or object stops at 100 mismatches, and the message then ends with "and more" without a count, so a large input costs no more than its validation. When it finds no field, it says only that the input does not match. A native tool call keeps the text of `invalidToolInputResult`. Tool help needs no input. The input of a client control action is not checked, because its client owns it. A control action inside a pipe, list, subshell, substitution, function, redirect or trailing `&` is refused as standalone. That check walks the parsed command and only refuses. A call the parser cannot see, through a variable, `eval` or another program, still reaches the dispatcher, which refuses every control action to a script.
- In every shell state, a ready shell included, literal help, list and whoami are discovery, but only when some tool is a `coder tool` command. `forkCLIServerDiscovery` answers them from the turn's snapshot. Its whoami names the owner, organization, chat, agent, workspace, catalog digest and parent call, but leaves the process ID and the expiry empty and lists no capability, because no process runs the call and none can cancel it. Discovery in a pipe, with nonliteral syntax or with `async_after_ms` is a script when the turn has a shell. A workspace tool without a shell is refused unless it is a bootstrap call or a literal server call below. A literal foreground `coder tool attach_file` is a literal server call, below.
- In every shell state, a ready shell included, one literal call of the built-in `list_templates` or `read_template` is a bootstrap call, so a chat with no workspace can find a template and read its parameters to create one. `forkCLIBootstrapTools` lists them. The entry must have ID `builtin:` and its name, a unique name and no refusal from the dispatcher, so an MCP or client tool of that name, a builtin the turn does not offer and a classification that makes it standalone never bootstrap. The command follows the control action rules: one literal `coder tool` call with inline input, in the foreground, with `async_after_ms` 0 refused and the input checked by `validateBuiltinToolInput`. Its route is the server. With a ready shell the same command still runs on the server, and only a script, nonliteral syntax, `--json -` or an `@file` input that calls the tool is a script. The decision itself runs nothing. The server control path below runs an admitted bootstrap call, and the authority comes from the dispatcher's `Classify`, which the production turn source sets.
- In every shell state, a ready shell included, one literal foreground call of a workspace tool that a script may call is a literal server call, `forkCLIForegroundLiteral`. `isServerLiteral` requires the native built-in `attach_file`, with the `native` disposition, the `builtin` source and ID `builtin:attach_file`, so a literal call stores its file as a script call does, or the `workspace_cli` disposition and either the `builtin` source with ID `builtin:` and its name, or one of the MCP sources `mcp`, `mcp_inline`, `mcp_internal` and `mcp_workspace` with a bound ID, after the same binding and refusal checks as a bootstrap call. A deferred entry counts for both kinds, as on the script route, where the dispatcher runs a deferred entry like an active one: deferral only keeps a schema out of the provider request, and the CLI has no `find_tools` to lift it, so a deferred tool would otherwise never be a literal. `coder tool list` shows deferred tools like any other. A workspace MCP tool runs from the server through the agent connection, as `read_file` does, so it needs no shell. The command follows the bootstrap rules, and its route is the server. A call that sets `async_after_ms`, as a background or timeout request does, is not a literal server call: a ready shell runs it as a script, and with no shell it gets the shell state. `serverCandidate` in `fork_cli_preflight.go` is the shared test of both kinds for a turn with a shell. The server control path runs the call. The bound tool gets its own dial of the workspace agent, so a stopped or building workspace gives the model the tool's own error, and nothing starts a build. `forkCLIDropToolResult` keeps the inner tool result off the stream, and `forkCLILiteralResult` in `fork_cli_literal.go` answers the bash call with the execute result the shell would give for the same command: `forktoolcli.WriteResult` renders the call result in the command's `--output` format, including `json`, into an `agentproc` head and tail buffer, so the size limit and the truncation are the shell's, and `forktoolcli.ResultExitCode` gives the exit code. The wall time is the clock time of the attempt that ran the call, and a replay reports 0. Unlike most control actions, a literal server call and a bootstrap call may share their step with other calls, as the literal step path below describes.

`preflightShell` in `fork_cli_preflight.go` composes the shell hooks with `admitForeground` for one `bash` call. Only `forkAdmitCLIStep` calls it, on a turn with the CLI runtime. The caller supplies the shell state and the turn's shell policy in `Admit`, and neither comes from the call's input.

- `Admit` runs the caller's policy and then the foreground decision, once before the hooks and again on a rewrite, so a restriction of either side holds for the rewritten input. A rewrite must keep the kind of the call, and a control action, a bootstrap call or a literal server call must keep its tool ID and route. A hook therefore cannot turn a script into a control action, a control action into a script or another tool, `list_templates` into `read_template` or back, a client action into a server action, or move a control action to the background. A refused rewrite ends the call with an error result.
- The plan holds the decision for the effective input, decided again after `Pre`. A denial, a refusal, a failed hook and a call canceled before or during its hooks return the zero decision, so a caller never gets the route the call asked for or a decision for input it will not run.
- A call that a ready shell would run as a script is refused with the state of the shell, as `unavailable` for a stopped, detached, building, build failed or unknown workspace. Each message says that bash then runs only literal `coder tool` commands that need no shell. A building workspace adds that the model should try again when the build finishes, and a failed build that it should start or create the workspace. Discovery, control actions and bootstrap calls still run without a shell. A literal `coder tool` call for an eligible bootstrap entry keeps its own refusal in every state, before and after a rewrite: a bad flag gives `usage`, `async_after_ms` 0 gives `standalone_required` and a schema mismatch gives `invalid_input`. Such a call needs no shell, so the shell state would mislead, and a ready shell does not take it as a script either. A script, nonliteral syntax, `--json -`, an `@file` input or another workspace tool in a turn that offers a shell gets the shell state, because a ready shell would run it as a script.
- A rewrite of discovery may change which discovery command runs. A rewrite of a control action or a bootstrap call may change its input within the same tool, and the new input is checked again.

`forkCLIShell` in `fork_cli_shell.go` sets the shell state of a CLI turn once per step, when `forkWithCLITurn` gets a turn from the source. It reads only the chat's binding and the latest build, and dials nothing, so `ready` only means the server expects a shell. The connection decides the rest, with the errors native tools give. A chat with no workspace is `detached` and costs no query. A bound chat costs one read, `GetLatestWorkspaceBuildWithStatusByWorkspaceID`. That query skips a deleted workspace, so a deleted workspace and a latest build that deletes it are `detached`. A succeeded start is `ready`, whatever the agent row says, and a succeeded stop is `stopped`. A pending, running or canceling build is `building`. A failed or canceled build is `ready` when the chat is bound to an agent, because native tools still dial that agent, and `build_failed` otherwise. A failed read returns an error, so `forkWithCLITurn` runs the environment's cleanup and the step fails and retries. The CLI version of the agent is not checked here. An agent that cannot run a literal `coder tool` command needs its own fallback, which a later slice decides. `TestForkCLIShell` in `fork_cli_shell_internal_test.go` covers each state and the number of build reads.

`clientPending` in `fork_cli_client_pending.go` projects one `bash` call that `preflightShell` admitted as a client control action onto the `pendingDynamicToolCall` its client would run. Only `forkAdmitCLIStep` calls it, to refuse a call it cannot hand before the park, and it runs nothing, writes nothing and leaves the history as it is. The pending call keeps the provider ID of the bash call for correlation, takes the name of the bound dynamic tool and carries the parsed object of `Decision.Input`, which is the effective input after any rewrite. It never carries the bash input, the command or its description. It refuses unless the call is a `bash` call with an ID, the only tool call of the last step (`lastStepToolCalls`, counted before answered calls are dropped) and unanswered. The preflight must have admitted it with no result or error, for the same call, as a control action routed to the client with no refusal. The plan must come from `preflightShell` of the same snapshot, which records the snapshot and the call as the model sent it, before any rewrite. So a plan for another command under the same ID, a call whose input is the plan's rewritten input, a plan from another snapshot of the same tools and a plan built by hand project nothing. The check compares what the plan recorded and runs no hook again. The entry must still bind in this snapshot, route to the client under the same name, and the input must be a JSON object. So a mixed batch, an answered or mismatched call, a server route, a failed, denied or canceled preflight and a forged plan all project nothing.

The projection is not a pending call that survives. The core derivations (`unresolvedToolCallsFromHistory`, `actionRequiredFromHistory`, `SubmitToolResults` through `dynamicPostToolUseState`) read the persisted call, whose name is `bash`, so they see a local call and no pending dynamic call. The effective call is not persisted. Wiring it needs separate names for the result the client submits, under the dynamic tool's name, and the result the provider history keeps, under `bash`. It also needs a restart that rebuilds the pending call, the `requires_action` timeout and interrupt cancellation. The storage, the transitions and the HTTP routing below exist, and `forkActionRequired` and `forkSubmitClientPending` sit in front of `actionRequiredFromHistory` and `SubmitToolResults`. Only the park below writes that state, on a CLI step.

`chatd.chat_client_pending_calls` is the storage that state will use. Only the park below inserts a row, and only the chatstate transitions below read or delete one. A row is keyed by chat, assistant message and provider call ID, and an assistant message holds at most one row. The insert binds only a live assistant message of the named chat and never overwrites: a retry or a conflicting row returns no row, and the caller reads the row back to tell them apart. Reads hide the row of a deleted message, and the delete still removes it. Deleting the chat or the message removes the row. `args` is text, not jsonb, so it keeps the exact bytes of the effective input. Plaintext must be a JSON object of at most 256 KiB. The check validates it as `json`, not `jsonb`, so every valid JSON object passes with its bytes kept, including an escaped U+0000 and numbers outside the numeric range. `args_key_id` names the dbcrypt key of `args`. The dbcrypt store validates the args against the same rules before it encrypts them, with or without a key, through `forkdb.ValidateChatClientPendingCallArgs`, so an invalid value fails with a fixed error that holds no args. It then drops any key the caller set, encrypts the args with the primary key, and decrypts the row that the insert returns and the row that the read returns. With no key configured the args stay plaintext and `args_key_id` stays NULL. Each insert encrypts with a new nonce, so a caller tells a retry from a conflict by the decrypted args that the read returns, not by the stored bytes. A row under a key that dbcrypt does not have fails to decrypt and never falls back to the stored value. `coder server dbcrypt rotate` and `decrypt` rewrite every row, including the rows of deleted messages, and `delete` removes every encrypted row. dbauthz authorizes the read, the insert and both deletes as an update of the chat. The args are private hook output that the transcript does not show, so a viewer with read access to the chat cannot read them, as with secret answers. A row never touches `chat_messages`, so `history_version`, `snapshot_version` and message revisions stay as they are.

`chatd.chat_client_pending_markers` records, apart from that row, that an assistant message holds a pending client call. A marker holds the chat, the assistant message, the provider call ID and the digest of the persisted input, and no tool name, args or secret, so it is not encrypted and `coder server dbcrypt delete` leaves it when it removes the rows. It has no foreign key to the row, so it outlives the row on purpose. Deleting the chat or the message removes it. A marker never changes a message, so it leaves `history_version`, `snapshot_version` and the message revisions as they are. `InsertChatClientPendingMarker` inserts only when a row of a live assistant message of the same chat names the same call and digest, and never overwrites: a retry, a second marker for the message or no matching row returns no row. `GetChatClientPendingMarker` hides the marker of a deleted message. `DeleteChatClientPendingMarker` deletes the marker of one call of one message of the chat, and `DeleteChatClientPendingMarkers` deletes every marker of a chat, both including those of deleted messages. dbauthz checks update on the chat for all four, and the dbcrypt store passes them through. `enterClientPending` inserts the marker with the row, and the chatstate transitions below read and delete it. Only the park calls that entry.

A marker also holds `post_claim_id`, the server generated id of the submission that claimed the call before its `post_tool_use` hooks run, or NULL while none has. A check refuses the nil UUID. `ClaimChatClientPendingMarkerPost` writes it once: it sets the id the caller passes only on a marker with no claim, of a live assistant message of the chat, that names the provider call and digest of the input, while a pending row of that message names the same call and digest. It locks that row `FOR SHARE` before the marker, in the order the chatstate deletes take them, so a delete of the row that commits first makes the claim find nothing and a later delete waits for it. Concurrent claims wait on the marker's row lock, so exactly one wins. A second claim, a mismatch, a deleted message or a missing row returns no row, which means no winner, and a claim that rolls back leaves the marker unclaimed. It never clears, overwrites or takes over a claim, and it stores no result or args. `GetChatClientPendingMarker` returns the claim to the server only, and no API or SDK type exposes it. dbauthz checks update on the chat, and the dbcrypt store passes the claim through, since it reads no args. Both deletes remove a claimed marker. `coder server dbcrypt delete` keeps the marker and its claim when it removes the row, so a marker whose payload is gone can no longer be claimed. `Tx.ForkClaimClientPending` in `chatstate/fork_client_pending_post.go` is the only caller of the claim. It runs only for a submission on a parked call, and a marker without its row stays cancel only. The transitions that use the claim are described after `completeClientPending` below.

`clientPendingRow` and `reloadClientPending` in `fork_cli_client_pending_row.go` are the binding and the reload of that state. `clientPendingRow` builds on `clientPendingRowFrom`, which the park calls inside its transaction. The HTTP routing below reads a row through `forkCLIReloadClientPending`, the same reload with a cheaper tool check. Both refuse a snapshot with no chat and a chat ID other than the snapshot's chat before they read the store. Two chats can hold the same call under the same ID with the same catalog and policy digest, so the snapshot's chat is what keeps one chat's row from binding or reloading under the other's plan. `clientPendingRow` takes the call as the model sent it, its plan and the ID of the assistant message the caller persisted it in, reads the chat's history back from the store after that message is persisted, and builds the insert parameters without writing them. The caller must read the history and insert the row in one transaction that fences the chat's history, for example under `GetChatByIDForUpdate`, so no step, edit or deletion lands between the read and the insert. `chat_messages.content` is jsonb, which respaces and reorders the bash input, so the row binds to the call as the store returns it. The last live assistant message of the chat must hold exactly one tool call that the provider did not run, counted before answered calls are dropped, and it must be an unanswered `bash` call with an ID. That message must be the one the caller named, so a later step that repeats the command under the same call ID does not inherit the hook output of an earlier plan. The persisted call must have the ID and name of the call, and its input must decode to the same JSON value with numbers kept as written. The plan is then checked as `clientPending` checks it. The row holds the dynamic tool's name, the effective input and `original_input_digest`, the sha256 of the persisted input, not of the bytes the model sent. `reloadClientPending` takes a history of the chat as the store returns it and locates the call the same way. Every message must belong to the chat. The marker and the row of that assistant message must both name the call's provider ID and the digest of its persisted input. The marker is read first, and the row's args must pass `forkdb.ValidateChatClientPendingCallArgs`. The row's tool must name exactly one catalog entry of the current snapshot, and that entry must bind and route to the client. `forkCLIReloadClientPending` leaves this last check to its caller. The result keeps two names apart: `Client` is the call the client runs, under the dynamic tool's name with the row's args, and `Persisted` is the `bash` call the history and the provider keep. Both carry the provider call ID. A missing marker or row, a marker or row of a deleted message, a read error such as a row whose dbcrypt key is gone, and every mismatch are errors, so a caller replays nothing and fabricates no result. Errors never hold the args. The reload trusts the row: it runs no hook, applies no policy and does not decide the command again, so the row is only as good as the preflight that wrote it. A number that jsonb rewrites, such as `1e2`, makes the persisted input decode to another value, so the call binds no row. Neither function covers the `requires_action` timeout, interrupt cleanup or deleting a row after its result. The direct dynamic flow is unchanged.

`enterClientPending` in `fork_cli_client_pending_enter.go` is the atomic entry of that state for a step that is already committed. It shares `forkCLIInsertClientPending` with the park below, and no runtime path calls it. In one `machine.Update` it checks that the machine is for the task's chat, fences the locked chat with `verifyLockedTaskFence` on the task's worker, runner and history version, with the chat unarchived and `running` (or `requires_action` for a retry), binds the row with `clientPendingRow` on the transaction's store, inserts the row and then its marker, and enters `requires_action`. A failure at any step rolls back the row, the marker and the state together. Neither insert overwrites. When the message holds a row already, the row is read back, and the same chat, message, call, tool, args and digest is a retry while anything else is a conflict that fails. A marker the message holds already is read back the same way and must name the same call and digest. A retry from `running` enters the state. A retry while the chat already requires action changes no column, so it keeps the deadline of the first entry, but `machine.Update` still bumps `snapshot_version` and publishes `chat:update`. A chat that requires action without the row or without the marker fails, and its inserts roll back. A marker whose row is gone means the payload was deleted, for example by `coder server dbcrypt delete`. The fresh row insert then finds the marker, and the entry fails and rolls back, so a retry never writes the deleted payload again. Errors hold no args. The caller classifies them: a fence error wraps `errTaskExpectedExit`, as on the direct path. The function publishes no watch event of its own and routes nothing to the client.

The state change is `Tx.ForkEnterClientPending` in `chatstate/fork_client_pending.go`. It applies the transition matrix, the database deadline and the execution state of `Tx.EnterRequiresAction`, and replaces only the check for a pending dynamic call. The last live assistant message must hold exactly one tool call that the provider did not execute, counted before answered calls are dropped. That call must be a `bash` call with a nonempty ID and no result. The message must have a row and a marker, each must name that call, and each digest must equal the SHA-256 of the call's persisted input. A chat with no row or no marker, a row or marker for another call or an earlier step, a row on a local or dynamic call, a second call even if it is answered, or a wrong digest is refused. The check reads the last assistant message once and shares `assistantTurn` with `lastAssistantTurn` in `chatstate/synthetics.go`. `Tx.EnterRequiresAction` keeps its check of dynamic tool names, so a row does not open the direct path and the direct dynamic flow is unchanged. The state stays dormant, and only the park enters it, on a turn with the CLI runtime. `SubmitToolResults` still sees only a `bash` call and reads no row. The completion of that state is described below.

The park in `fork_cli_turn.go` and `fork_cli_client_pending_park.go` is the runtime path into that state. `turnEnvironment.forkCLI` holds the CLI runtime of a step: the snapshot, the shell state, the shell policy and, for server control actions, the control runtime. `forkWithCLITurn` sets it from `Server.forkCLITurnSource` and returns the environment as it is when the source is nil. The switch below sets the source in production. A step without a runtime, which is a computer-use chat, a legacy step or a chatd test without a source, runs no extra query, hook or branch: `forkAdmitCLIStep` returns not handled on a nil runtime before any work, and `generateAssistant` then admits and commits the step as upstream does.

The switch of #729 in `fork_cli_turn_source.go` turns the CLI runtime on. `Config.ForkCLITools` is set only at the one production caller in `coderd/coderd.go`, always to true, and no option, flag, environment variable or experiment changes it, so coderd tests run the production path. `New` then installs `forkCLIProductionTurn` as `Server.forkCLITurnSource`. A chatd test gets a CLI runtime only when it sets the field or a source of its own. The rollback is a revert of the switch, with no data change. For each step the source returns:

- nil for a computer-use chat (`forkCLIComputerUse`), whose tools stay flat.
- nil for a legacy step (`forkCLILegacyFlatStep`): the last assistant message was created before this process started and has an unanswered call to a name that the projection does not offer, so a flat server wrote it. Those calls run once on the flat tools, and the next step of the chat is a CLI step. An unanswered `attach_file` alone is not a legacy step, because the projection offers it. A step that an older process writes after this one started is not legacy, and its flat call does not run. A CLI step has no dynamic tool names, so a flat call to a dynamic tool does not park; the dispatcher keeps the names for the `coder tool` client route. `forkCLIRedirectNative` in `fork_cli_redirect.go`, which `admitStepToolCalls` calls, answers a flat call to `execute` on a turn with a shell, or to a tool that `coder tool list` shows, with an error that names the `bash` form. No hook sees such a call. Any other flat name keeps the answer `Tool not active in this turn` and its hooks. The rule compares the message time with the clock of this process, so clock skew between replicas moves the boundary by that skew. A legacy step also skips `forkAdaptMCPSchemas`, as every chat that is not a computer-use chat does on such a server. That is safe because a legacy step sends no provider request with its tools: it only runs the unanswered calls or parks on a dynamic call, since `decideGenerationAction` checks unanswered calls before compaction and generation, and a flat advisor call in it asks its own model with no tools.
- otherwise a CLI step: the snapshot of the unprojected tools with `forkCLIClassifyTool` as the classifier, the projected tools in place of the flat ones, the control runtime and the script runtime on one dispatcher, a journal scope for the script path, and `forkCLIAllowShell` as the shell policy, which admits every input, so the snapshot and the hooks decide. A read-only agent, a chat without a workspace and a stopped workspace all get a CLI step, and the shell state decides what bash may run.

A server with the source also reserves the name `bash` for dynamic tools (`forkCLIReserveBash`), and `forkCLICompactionTools` gives the compaction call the projected tool definitions. The projection offers no provider web search, to root chats and child chats alike, with no opt-out, and the sources that earlier turns stored still render. A dynamic tool that the control route sends to the client is listed by `coder tool list`, `describe` and `--help` as `standalone_cli` (`forkCLIBridgeListed`), so the model can find it, and a script that calls it is refused as standalone. An agent without the tool bridge, such as a macOS agent whose bridged route answers 501, gets the guidance of a platform without a bridge: `TestForkCLILiteralStepNoBridgePlatform` and the `NotImplemented` case of `TestForkCLIBridgeDial` cover it. Windows agents are still open.

The removal comes after at least one week of live use, with Mike's approval, in its own PR (Part of #729). It removes the `ForkCLITools` field and the nil source branches, the flat tool paths, and the legacy step rule, and it converts and runs `TestEditMessageCancelsToolCallsOnAgent`, which is skipped until PLAT-717.

- `forkAdmitCLIStep` handles a step only when the turn has the runtime and the projected `bash` tool, and the step has an unanswered `bash` call, no duplicate call IDs and no rejected exclusive batch. The other calls of the step go to `admitStepToolCalls` after the `bash` calls, so in a mixed step the `bash` hooks run first.
- Each unanswered `bash` call is refused before its hooks, in this order, when its input does not decode, when `admitShell` rejects it, when it is neither a control action nor a script that the turn can run ("bash is not available in this chat yet" for anything else), when it is a server action that bash cannot run yet ("<tool> cannot run from bash yet"), and when the step holds another call, answered or not, including a second control action ("<tool> runs on the client, so it must be the only tool call of its step. Call it again alone.", or "on the server" for a server action). A turn can run a client control action, and a server control action or a bootstrap call only when it has the control runtime, `forkCLITurn.control`. It can run a script, a command that `admitShell` sends to the shell, only when it has the script runtime, `forkCLITurn.script`. A script, a literal server call, a bootstrap call and a stepped control action, which the literal step path below describes, may share their step with other calls, so the rule of the only call does not apply to them. Any other control action next to such a call is refused alone, and the other call still runs. The server actions that bash cannot run yet are the tools that stop the turn after they run, except `ask_user_question`, `propose_plan`, `new_context` and `workflow_report`, whose bash call ends or redirects the turn as the pause mapping below describes. Otherwise `preflightShell` runs its pre hooks once through `forkCLIShellHooks`, never through the generic hooks. A failed dispatch fails the turn as a hook dispatch failure. A denial or a refused rewrite answers the call. For a client control action that they admit, `preClientTool` in `fork_cli_client_tool_hooks.go` then runs the pre hooks of the client tool once, under its own name, with the `bash` call ID and the input the command parsed to, as a dynamic tool call of the model would run them. A denial answers the `bash` call under the `bash` name, a failed dispatch fails the turn, and a call canceled during the hooks is refused as canceled. A rewrite replaces `Decision.Input`, which becomes the args of the row, and a rewrite that is not a JSON object answers the call through `clientPendingPlan` below. Only `plan.Decision` decides the park, and the `Admit` wrapper already refuses a rewrite into a script.
- A server action or a script that its hooks admit is not parked. It stays unanswered, and the step commits as upstream does, with the effective input as an override when a hook rewrote it, so the persisted call is the call the hooks admitted. The step path below then runs a server action, and the script path runs a script.
- Before any write, `clientPendingPlan` and `forkdb.ValidateChatClientPendingCallArgs` must accept a client call. A failure answers the call with "bash could not hand the call to the client: <err>".
- The hook results always join the results of the step, so they are written after the assistant message. `lastStepToolCalls`, the row binding, `ForkEnterClientPending`, the stream event and the submission all read the assistant message and skip them.
- The park is one `machine.Update`: the generation fence, `CommitStep`, the row from `clientPendingRowFrom` on the history the transaction reads, the marker and `ForkEnterClientPending` through `forkCLIInsertClientPending`. The step never lands without its park. The messages keep the model's `bash` input, and only the row holds the effective input. When a pre hook of the `bash` call or of the bound client tool rewrote its input, `forkStepMessages` marks the `bash` call `hook_rewritten` on a copy of the overrides, as an override marks a rewritten `bash` call on the other routes, so `ApplyAdmittedToolCalls` keeps the model's input. A call with a journal row records its rewrite in `rewritten_by` instead. The refusal path below commits without the mark.
- When the history or the rows refuse the park (`forkCLIParkRefusalError`), the Update rolls back and the step commits once through `commitGenerationStep`, with the call answered by the "could not hand" refusal and the hook results kept. The model is not asked again and no hook runs again.
- A store error, a lost fence or a canceled context takes the path of a failed `commitGenerationStep`. `normalizeTaskTransitionError` makes a store error retryable, and `runGenerationStep` then runs `chaterror.Classify`. Only an error it classifies as retryable, such as a connection reset, generates the step again after `chatretry.Delay`, and the new step runs its pre hooks again, as the upstream commit does. Any other store error ends the chat in `error` through `finishGenerationError`.
- After the park the turn span completes, `action_required` is published, and the client's result through `SubmitToolResults` opens the next generation, which sees the `bash` result.

`fork_cli_client_pending_park_internal_test.go` runs these through dbauthz with the worker's context. `TestForkCLIClientPendingPark` covers the park, `TestForkCLIClientPendingParkSubmit` the owner's stream event, the submission and the next generation with the pre and post hooks of `execute` and the client tool, `TestForkCLIClientPendingParkRewriteArgs` a rewrite by either hook, `TestForkCLIClientPendingParkClientHook` a denial, a rewrite that is not an object and a failed dispatch of the client tool's hook, `TestForkCLIClientPendingParkRefusals` the refusals, including two client calls in one step and a rewrite, `TestForkCLIClientPendingParkMarkerConflict` the refusal commit, `TestForkCLIClientPendingParkStoreError` the retryable and the permanent store error, and `TestForkCLIClientPendingParkNilGate` and `TestForkCLITurnGate` the nil gate.

The guidance in `fork_cli_prompt.go` teaches a CLI turn its projected tools. `forkWithCLITurn` calls `forkCLIWithGuidance` once it knows the shell state, and the prompt and the compaction prompt get the same system messages, so the summarizer reads what the model reads. `forkCLIGuidance` reads only the snapshot and the shell state. It writes nothing for a turn without the `bash` tool, and it names a tool only when `coder tool list` would list it. The `<bash-and-coder-tool>` block says that file tools take absolute paths, because a tool does not see a `cd`, and that only `--json @file` and `--json -` read from the script. It gives the exit codes of the client: 0 for a completed call, 1 for a failed, denied, canceled or unknown outcome, and 2 for a usage or input error. It teaches the whole call rule, single quotes with `'\''` for a long value, and one literal `spawn_agent` example, `forkCLILongPromptExample`, with the note that several bash calls of one step start several children at once. A turn without a ready shell also gets an addendum: only one literal call runs, and the template bootstrap commands it lists work without a workspace. When scripts run and `coder tool list` lists `attach_file`, the script guidance adds that `coder tool attach_file --path <file>` does the same in a script. `fork_cli_prompt_internal_test.go` runs every command the block shows through the same parse, admission and input checks as a real call, for each agent type and shell state, runs the long example through bash, and `TestForkCLIE2EPromptPaths` checks the path rules against a real agent.

`forkCLIWithGuidance` also rewrites flat tool text in the system messages of the prompt and the compaction prompt, on copies, so the stored messages keep their text. `forkCLIRewrites` replaces exact texts only: `workspaceAttachedAwareness` says that bash runs in the workspace, the line of `DefaultSystemPrompt` that prefers file tools to `cat` and `sed` is dropped, and the worktree note of a child, `subagentWorktreePaths`, says that bash starts in the worktree. Without a ready shell the awareness and the note leave bash out. The awareness of a limited root agent replaces `workspaceAttachedAwareness` at creation, so it stays as it is. A deployment prompt that leaves out the default prompt has nothing to rewrite. `TestForkCLIPromptRewriteSources` fails when an old text leaves its source. A server with the production turn source skips `forkAdaptMCPSchemas` for every chat that is not a computer-use chat, so a CLI step drops no MCP tool and has no notice to rewrite. Its MCP tools are `coder tool` commands, and their schemas never reach the provider.

`Tx.CancelRequiresAction`, which the `requires_action` timeout uses, and `Tx.Interrupt` from `requires_action` close that call through `forkPendingToolCancellations` in the same file. It reads the marker and the row of a sole `bash` call first, because the chat API does not reserve the name `bash` for client tools, and a chat may declare both `bash` and other dynamic tools. A call with a marker or a row never takes the dynamic shortcut, so its identity and digest are always checked and its marker and row are always deleted. With neither, a chat with a pending dynamic call, including a dynamic tool named `bash`, gets the upstream dynamic cancellations unchanged. Otherwise, a `requires_action` chat whose last live assistant message has the shape that `ForkEnterClientPending` checks gets exactly one error tool result for the `bash` call under its provider ID, and the marker and the row are deleted in the same transaction, each delete removing exactly one row. The chat returns to `running` with no deadline, as for a dynamic call. Nothing runs, no hook is replayed and the deadline is not extended. The result answers the call, so a second timeout, a second interrupt or a late `enterClientPending` adds nothing. When the row is missing, for example after dbcrypt deleted the encrypted rows, the marker alone still cancels the call so the chat cannot stay in `requires_action`, and the marker is deleted. A row without its marker is canceled the same way. A marker or row for another call or another digest fails closed with `ErrInvalidState`: nothing is written and the chat keeps its state and deadline. The timeout task does not mark that error retryable, but `runTaskWithRetry` in `tasks.go` retries every error that is not an expected exit, so the task keeps retrying, as the known limits below describe. `Tx.ReconcileInvalidState` and the transitions that cancel every tool call (a direct new message, an edit, a queued promotion, the finish of an unowned interruption) close the `bash` call as before and then delete every pending row and marker of the chat through `forkDropClientPending`, in the same transaction, with `DeleteChatClientPendingCalls` and `DeleteChatClientPendingMarkers`. They write no extra result and run no hook. The deletes also remove the row and the marker of a deleted message and those that name another call or digest, because these paths recover the chat and must not fail closed, and it reads no args, so a row dbcrypt cannot decrypt does not block it. A rollback keeps the row and the marker with the state. The deletes cost two statements on each of these transitions, pending call or not. `Tx.FinishTurn` and an owned `Tx.FinishInterruption` with an empty queue, and `Tx.FinishError`, keep both. They never run while a client pending call is pending, because only the completion below and the transitions above leave `requires_action`, and each of them deletes both.

`completeClientPending` in `fork_cli_client_pending_complete.go` answers that call with the result its client submitted, and only `submitClientPending` calls it. The caller passes the call that `reloadClientPending` rebuilt and showed the client. In one `machine.Update` it refuses an archived chat with `ErrChatArchived`, as `SubmitToolResults` does, defaults the model config to the chat's last one, and calls `Tx.ForkCompleteClientPending` in `chatstate/fork_client_pending.go` with the binding of that call: the chat, the assistant message, the provider call ID, the digest of the persisted input, the dynamic tool's name and the args. The transition applies the matrix of `Tx.CompleteRequiresAction`. The locked chat must be the chat of the input. The last live assistant message must have the shape that `ForkEnterClientPending` checks, with a marker and a row that name the call and its digest, and the row must equal the binding of the input field by field. The results must hold exactly one valid result for the call, under `ValidateToolResults`. A missing marker or row, a stale marker or row, a row for another message, call, digest, tool or args, another chat, no result, invalid JSON, a duplicate or an unexpected call ID fails with no write, and nothing falls back to the dynamic completion. It then deletes the row and the marker, each delete removing exactly one row, inserts one tool result under the `bash` name and the provider call ID with the output and the error flag the client sent, and returns the chat to `running` with no deadline. It leaves the queue as it is, adds no suffix and runs no hook. The row, the marker, the result and the state commit or roll back together, so a second completion finds no pending call and writes nothing, a stale timeout task exits, an interrupt adds no cancellation result, and a completion after a cancellation, an interrupt or a timeout fails with no write. Errors hold no args.

A submission whose `post_tool_use` hooks must run goes through a claim and a finish instead, in `fork_cli_client_pending_post.go`, and only `submitClientPending` calls them. `claimClientPending` runs `Tx.ForkClaimClientPending` in one `machine.Update` with a new server generated UUID, and refuses an archived chat with `ErrChatArchived`. The transition applies the matrix of `Tx.CompleteRequiresAction` and the checks of `Tx.ForkCompleteClientPending`, shared through `forkRequireClientPendingBinding`: the locked chat, the shape of the last live assistant message, and a marker and a row that agree with the binding of the input. It refuses a nil claim ID and a marker that holds a claim, then calls `ClaimChatClientPendingMarkerPost`, which writes the claim only when the row still names the call and the digest of the marker. A claim that writes no row, or returns another ID, fails with `ErrInvalidState`. It changes nothing else, so the chat stays in `requires_action` with its deadline. The claim exists only once the `Update` commits, so a caller dispatches hooks only after `claimClientPending` returned nil, and dispatches nothing when the commit is ambiguous. `finishClientPending` runs `Tx.ForkFinishClientPending` in one `machine.Update` with the claim ID, the results, the hook effects and an optional last error. It makes the same checks, and requires the row and a marker that holds the same claim. A missing row, a marker with no claim or another claim, and invalid results fail with no write. It then calls `forkAnswerClientPending`, shared with `Tx.ForkCompleteClientPending`, which deletes the row and the marker, inserts the tool result under the `bash` name and the provider call ID followed by the hook effects, and returns the chat to `running`. A valid last error then applies `Tx.FinishError` with no snapshot from that `running` state, as `generation.go` chains it, so the chat lands in `error` with no deadline. The hook effects of the hooks that ran before an error are kept. All of it commits or rolls back together. `Tx.ForkCompleteClientPending` and `reloadClientPending` refuse a claimed marker with `ErrInvalidState`, so a claimed call is never answered or shown twice. The closes above still work on a claimed call: `Tx.CancelRequiresAction`, the timeout, `Tx.Interrupt` and an edit delete the claimed marker and its row as before and run no `post_tool_use` hook, and a finish after them fails with no write. A claim is never cleared, taken over or retried. `ForkEnterClientPending` is unchanged. `TestForkCLIClientPendingPost` and the tests next to it cover the claim, the finish, the refusals, the rollbacks, the closes of a claimed call and two races.

`submitClientPending` in `fork_cli_client_pending_submit.go` puts the two together for one submission, and `forkSubmitClientPending` below calls it from `SubmitToolResults`. It takes the call that `reloadClientPending` rebuilt and validates the results against its one `bash` call with `ValidateToolResults` before any write and any hook, so a missing, duplicate, unexpected or malformed result returns a `ToolResultValidationError` and claims nothing. With hooks disabled, `Server.forkCLIClientPendingPost` returns nil and the submission calls `completeClientPending` in one transaction. Otherwise it claims the call, and a failed claim returns its error and dispatches nothing. After the claim commits it runs the `post_tool_use` hooks with no lock held, on a context detached from the request, so a client that goes away does not leave the call claimed and unanswered. Each hook group gets its own 30 second bound, the client tool's hooks first and the `execute` hooks second, so the `execute` hooks still run with a live context after the client tool's hooks used up their bound. The hooks see the result twice under the provider call ID, as they saw the call: first as the result of the client tool under its own name through `postClientTool`, then as an `execute` result through `forkCLIShellHooks.Post`, where an error result carries its text, and any other result the text of its output. The `execute` hooks run even when the client tool's hooks failed, and the first error is the one returned. It converts the hook results with `chathooks.EventMessagesForResults` under the model config of the submission, or the chat's last one. A hook error, including the dispatch failure and the bound, keeps the effects of the hooks that ran before it and passes a last error built by `generationLastError`, so the call is answered and the chat parks in `error`. An effect that does not convert drops all effects and parks the chat the same way. The finish runs on its own detached 30 second context. A finish that a cancellation, a timeout, an interrupt or an edit refused, which surfaces as a `*chatstate.TransitionError`, is logged at info with the chat, the claim and the number of effects, and returns `ErrForkCLIClientPendingClosed`; the effects are dropped and the close stands. Any other finish error is returned as is, and the hooks never run again. `updateChat` in `chat_mutations.go` publishes `codersdk.ChatWatchEventKindStatusChange` after its `machine.Update`, and the two wrappers call `machine.Update` directly, so `submitClientPending` publishes that event once after the complete or the finish commits. The claim changes no status and publishes none. `TestForkCLIClientPendingSubmitHooks` and the tests next to it cover both fixtures, an error result, hooks disabled, a dispatch failure, effects before an error, a client tool hook that uses up its bound while the `execute` hooks still run with a live context and keep their effect, a canceled request, the chat row lock during the hooks, the validation and claim refusals, two concurrent submissions, and a cancellation, an interrupt, a timeout and an edit while the hooks run. The archive of a chat while its hooks run fails the finish with `ErrChatArchived`, which the submission returns as is.

`forkCLIParkedClientPending` in `fork_cli_client_pending_http.go` tells whether a chat waits on a client pending call, in a read snapshot. The chat must be in `requires_action` and its last assistant message must have a marker or a row, as `chatstate.ForkHasClientPending` reads them for the refusals below. The call then rebuilds through `forkCLIReloadClientPending`, on that message. The reload trusts the row, which records what the preflight decided, and makes one cheap check again: the row's tool must still be a dynamic tool the chat declares and not a shell name (`execute`, `bash` or `find_tools`, as `forkCLIShellToolNames` lists them). A parked chat whose call does not rebuild, because the row or the marker is gone, names another call or input, is claimed, or names a tool the chat no longer declares, gets `ErrForkClientPendingUnavailable`. No error holds the args.

The stream projects a parked call through `forkActionRequired`, which `loadDBSnapshot` in `stream_loop.go` calls in place of `actionRequiredFromHistory`. The `action_required` event lists one call: the dynamic tool's name from the row, the provider call ID, the row's args and the assistant message ID. The history, the messages API and the model keep the `bash` call. Only the owner of the chat gets the call on the stream, and only when its own authorization may update the chat. The loop reads as chatd, so `subscribeStreamLoop` keeps the subscriber as `forkStreamViewer`, and the rebuild reads the row as that subscriber, where dbauthz requires update access. Every other subscriber, such as a shared reader, an org admin or a context with no actor, gets an `action_required` payload that lists no call and no assistant message ID, with no error and no log. A token of the owner that may only read chats gets the same payload and logs at info with no args, as does a parked call that does not rebuild. The client then answers nothing and the chat waits for a cancel, an interrupt or its deadline. This holds on the first sync of a stream and on every later one. A payload that lists no call marshals `tool_calls` as `[]`, never `null`, because `forkActionRequiredWithMessage` replaces a nil list, so a client can read the field without a null check. A call that a submission claimed does not rebuild, so the owner gets that payload too. Any other chat, including one with a historical dynamic call named `bash`, gets the payload of `actionRequiredFromHistory`.

The parked call recovers from the database alone. `syncDB` in `stream_loop.go` applies a snapshot only when `snapshot_version` grows, sends `action_required` only when `history_version` grows past the last one it sent, and sends a status event only when the status changes. A claim bumps only `snapshot_version`, so an open stream applies it with no new event and keeps the call it already showed, while a stream that opens during the claim gets the payload with no call. A timeout or an interrupt that cancels the call sends the error result as a message event and a `running` status event. After a restart, the `requires_action` timeout task starts again from the stored deadline and changes nothing before it. An unclaimed call is shown again and completes once through any server, and the timeout task then exits. A claimed call stays claimed, is shown to no one, and the timeout cancels it at the deadline without running a hook again. `TestForkCLIClientPendingRecoveryStream` and `TestForkCLIClientPendingRecoveryRestart` in `fork_cli_client_pending_recovery_internal_test.go` cover this with a new task starter, stream loop and server in the same process over the same database, which is not a process kill.

`SubmitToolResults` calls `forkSubmitClientPending` first. It reads the chat in a snapshot. An archived chat is not routed and keeps `ErrChatArchived`. A chat that is not parked, or a read that fails before it shows a parked call, is not routed, and the path runs as before. A parked chat runs `ForkCheckToolResultsMessage`, described below, before the reload error and before any claim or hook, so a stale `assistant_message_id` is a mismatch even when the call does not rebuild. A client that does not send `assistant_message_id` gets no such check and keeps the reuse gap. The rebuilt call then goes to `submitClientPending` with the results. Validation errors, `ErrChatArchived` and `ErrForkCLIClientPendingClosed` return as they are. Any other refusal of a transition, such as a submission that lost to another one, wraps `ErrForkClientPendingUnavailable`. The HTTP route checks ownership and authorization before chatd runs, as for any submission: 404 for a user who cannot update the chat and 403 for one who can but does not own it. `forkWriteClientPendingConflict` in `coderd/fork_chat_tool_results_message.go` maps `ErrForkCLIClientPendingClosed` to 409 "The pending tool call was closed before its result was recorded." and `ErrForkClientPendingUnavailable` to 409 "The pending tool call cannot be answered.", both with no detail. A mismatch is 409 as before, a validation error 400 and an archived chat 400. A success returns 204. A hook error after the claim also returns 204: the call is answered in error with the client's result and the effects of the hooks that ran, the chat parks in `error`, and a second submission gets 409 with no hook run. Of two submissions at once, one wins and the other gets 409, either "cannot be answered" or "Chat is not waiting for tool results.". `TestForkCLIClientPendingRoute` and the tests next to it in `fork_cli_client_pending_http_internal_test.go`, and `TestForkSubmitToolResultsClientPending` and `TestForkStreamChatClientPending` in `coderd/fork_chat_client_pending_test.go`, cover the routing, the projection for each viewer and the HTTP statuses.

These limits are known and not fixed.

- A submission near the 5 minute deadline can lose to the timeout and gets 409: the closed conflict when the timeout lands during its hooks, or the generic conflict when it lands first.
- A payload deleted while the hooks run returns the closed conflict while the chat waits for its timeout.
- `ArchiveChat` never leaves a parked chat archived. With `fork-nested-subagents` off, `SetFamilyArchived` refuses a chat in `requires_action` with `ErrTransitionNotAllowed`, and the call stays parked. With it on, `settleChatsForArchive` in `fork_cascade.go` first interrupts the chat, which cancels the call, claimed or not, with the interrupt result and deletes the row and the marker. It then waits for the worker to finish the interruption and archives the chat, which ends in `waiting`. A submission whose hooks ran during that archive fails the finish with `ErrChatArchived` and records nothing of its own. `ArchiveChatByID` and `AutoArchiveInactiveChats` have no runtime caller, and the auto archive skips `requires_action`. The tests that force the archived flag on a parked chat check a state no archive path leaves. `TestForkCLIClientPendingRecoveryArchive` covers the real paths.
- A row or marker that names another call or digest makes the timeout fail with `ErrInvalidState` on every attempt. `runTaskWithRetry` logs a warning `chatworker task retrying` for each attempt and backs off from 100ms, doubling up to 5s, so the chat stays in `requires_action` with a warning about every 5 seconds until the worker stops. An interrupt fails the same way. An edit of an earlier user message drops every row and marker and runs the chat again, and a manual fix of the database is the other way out. Only `enterClientPending` and the park insert such a row. `TestForkCLIClientPendingRecoveryMismatch` shows the loop, the log level and the edit.
- A row that dbcrypt cannot decrypt fails the read in `forkClientPendingLookup`. By the code, the timeout then loops the same way and the interrupt fails. That needs a key removed from the deployment, and the edit is the way out here too. No test covers it.

`Tx.CompleteRequiresAction` finds pending dynamic calls with `pendingDynamicToolCallIDs`, which matches the raw tool name, so on a chat that declares `bash` it would accept a client result for a client pending `bash` call without the checks and leave the row and the marker. `forkRefuseClientPendingComplete`, called right after its matrix check, refuses with `ErrInvalidState` before any write when the last live assistant message has a marker or a row, whatever call they name. It reads the marker first. `coder server dbcrypt delete` removes the row and leaves the marker, so a call whose payload is gone is still refused and never passes as a dynamic call. A chat whose last assistant message has neither completes as before, so a historical direct call to a dynamic tool named `bash` is unchanged. A row that dbcrypt cannot decrypt fails the read, so the direct path stays closed. A parked chat that `forkSubmitClientPending` routes never reaches this path, and the refusal stays for every path that does not route, such as a read that failed before it showed the parked call or a chat that parked after it.

`loadState` trusts the snapshot the caller passes, but `insertMessages` and `applyExecutionState` write to the chat that the transaction locked. So `ForkEnterClientPending`, `ForkCompleteClientPending` and `forkRefuseClientPendingComplete` fail with `ErrInvalidState` before any read of markers, rows or messages when the snapshot is not the locked chat, through `forkRequireTxChat`. Without it, a snapshot of another chat would read that chat's row and history and then write the result and the state to the locked chat. `forkPendingToolCancellations`, used by `Tx.CancelRequiresAction` and by `Tx.Interrupt` from `requires_action`, makes the same check before it reads a marker or a row. `forkDropClientPending`, used by a direct new message, an edit, a queued promotion, the finish of an unowned interruption and `Tx.ReconcileInvalidState`, fails with `ErrInvalidState` when its chat is not the locked chat, and deletes only the rows and markers of the locked chat. The error rolls back the writes the transition made before the hook, such as the soft delete of an edit or the `interrupting` state of an unowned interruption, so neither chat changes. A transition called with no snapshot reads the locked chat, so the check always passes there. `TestForkCLIClientPendingCleanupForeignSnapshot` covers the seven paths.

When chat hooks are enabled, `SubmitToolResults` runs the dynamic `post_tool_use` hooks from the read snapshot of `loadDynamicPostToolUseState` in `hook_server.go`, outside the lock and before `Tx.CompleteRequiresAction`. The locked refusal alone would come after those hooks fired for a client pending result. So `ForkRefuseClientPendingPostToolUse` in `chatstate/fork_client_pending.go` runs in that snapshot right after the step is read and before the results are validated, the order of the locked path. It refuses with the same `ErrInvalidState` when the assistant message of the step, or the last assistant message of the chat, has a marker or a row, whatever call they name, and it reads the marker first. The step comes from a history without the messages that only the model sees, while the locked refusal reads the last assistant message whatever its visibility, so the refusal reads both and is never weaker than the locked one for the same snapshot. A refusal dispatches no hook and writes nothing, and the API answers with the generic invalid state conflict, which holds no args. A row or a marker on an older, answered step does not block a new step, and a step with neither runs its hooks and completes as before, so a historical dynamic `bash` call is unchanged. No hook runs under the lock. One window remains: if the chat leaves `requires_action` and parks on a client pending call between the snapshot and the lock, the locked refusal still stops the completion, but the hooks of that submission have already run for the older step. `TestForkCLIClientPendingSubmitToolResults` drives `SubmitToolResults` with a recording hook consumer through the client and dynamic `bash` cases, a deleted row, a deleted marker, a row or a marker for another call, a hidden last assistant message, an older leftover step and the historical dynamic call.

The `action_required` event carries `assistant_message_id`, the ID of the last visible assistant message whose calls it lists, from `actionRequiredFromHistory` through `forkActionRequiredWithMessage` in `fork_tool_results_message.go`, so a reconnect sends it again. A client sends it back in `SubmitToolResultsRequest`. `ForkCheckToolResultsMessage` in `chatstate/fork_tool_results_message.go` compares it with one ID only, the last assistant message of the chat whatever its visibility from `GetLastChatMessageByRole`, the message the locked path validates the results against. It runs in the snapshot of `loadDynamicPostToolUseState` before any `post_tool_use` hook and again in `Tx.CompleteRequiresAction` before any write, so a step that moves on between the two is still refused. A mismatch, or a chat with no assistant message, fails with `ErrToolResultsMessageMismatch`, and the API answers 409 without naming the current message. The API refuses a zero or negative ID with 400. A late submission whose provider call IDs repeat on a newer step is refused when it carries the field. Without the field nothing changes, so an old client keeps that reuse gap, and the field is not required for `bash` calls. One case stays latent: if the last assistant message were visible only to the model, the event would name an earlier visible message and every submission that carries the field would get 409, but no runtime code writes a model-only assistant message today. `TestForkToolResultsMessage` covers the match with hooks on and off, a mismatch with no hook and no write, a reused provider call ID, a step that changes under the lock, the hidden case, an absent field and the event after a reconnect.

`newForkCLIJournaledCoordinator` binds the coordinator to the nested call journal, so a request ID names one call across retries and workers. The script path creates it for each `bash` call of a CLI step. It needs the grant, a store and a lease owner. A missing scope, store or owner, or a journal scope that is not the bash call the grant names (organization, chat, provider call ID, actor, agent and process), is an error, never a coordinator that runs calls without the journal or under the grant of another bash call. The scope names the bash call (organization, chat, assistant message, provider call ID), the actor, the agent and the process. The journal key does not hold the workspace, so only the dispatcher's scope checks the grant's workspace. Each call records its tool ID and input, and the dispatcher records its admission, described above, under the claim's fence. `ReplaySafe` is always false, because no tool declares yet that a second run is safe. The journaled coordinator drops the check of request IDs the script already used, because the journal binds them instead.

- Authorization runs first, on every attempt, before the journal is read, so a stored outcome reaches only a call that the current grant and policy allow. A zero request ID, a failed grant or digest check and a failed binding return their refusal as an error and touch no journal row, so the call neither claims the request ID nor reads what the journal holds for it. A policy change expires the grant through the digest, and a retry under a grant issued after the change gets the fresh decision. A hard limit or classifier refusal of the bound entry ends the call `denied` with the fresh refusal and records it with `Deny`. When `Deny` succeeds, a retry of the refused request ID that the policy now allows replays the stored denial and does not run. A later refusal is always fresh, never the stored outcome. A failed `Deny` is logged and the refusal stands for this attempt, but it may leave no denial to replay, and then a retry that the policy allows runs as a new call.
- `Begin` claims the call after authorization and before its `pre_tool_use` hooks. A call whose context ended before the claim is `canceled` and leaves no row. A binding mismatch or a missing assistant message is `invalid_input`, an open call with a live lease is `busy`, and any other journal error is `internal`, and none of them runs. A `Replay` returns the stored outcome with no hook results and no billed runtime, so a retry runs no tool, no hook and no charge again and appends no event. When the replayed call was once claimed by a worker, which includes a hook denial and a lost call that `Begin` ended `uncertain` or returned as `Reconcile`, the coordinator that serves the retry gives it a slot under the name of the bound catalog entry and settles the stored outcome there, as a run would: a result with status `completed` settles its text, and any other status, including a tool error, settles an error with the stored message. So a halting tool halts later calls after a failure, a later ordered call on the same resource sees the replayed result among its prior results, and a replayed turn failure is recorded before any later call is admitted. A purged outcome settles only what the purge kept, the fixed purge message for an error and empty text for a result with status `completed`, never the raw result. A policy refusal that `Deny` recorded, a journal error or refusal such as `busy`, and a call canceled before its claim take no slot, so they halt nothing. A request ID takes at most one slot per coordinator, so a coordinator that ran the call, or already replayed it, adds nothing on a further retry. The replay waits in its slot for the calls it follows, as a run does, and returns the stored outcome even when the slot refuses it because the script's calls have ended. A replayed turn failure does not wait: it fails the turn at once, which cancels the calls still running, and its slot frees after the calls it follows.
- A hook denial is recorded with `Finish` as the call's outcome, so when that write succeeds a retry replays it without asking the hook again. A `turn_failed` outcome is recorded the same way. Its replay fails the turn of the coordinator that serves the retry before it admits any later call, including after the payload purge, which keeps the status and code. A tool error is a `completed` call and does not fail the turn on replay.
- A claimed call renews its lease on a quartz ticker, three times per lease by default. A renewal that fails cancels the call, because another worker may take it over. The outcome is recorded with `Finish` under the claim's fence, with its own 30 second timeout that outlives the call's context. Any `Finish` error returns `uncertain` to this caller, and a turn failure still fails the turn. That does not fix what a retry reads, which depends on why `Finish` failed. After a takeover, which the tests cover, the new owner's `Begin` already ended the call `uncertain` and a retry replays that. When the journal already holds a different terminal result, a retry replays that result. When the write failed before it committed, the row stays open: a retry is `busy` until the lease expires, and then `Begin` ends the call `uncertain` without running it. When the write committed but its error reached the caller, a retry replays the recorded outcome.
- A `Reconcile` decision ends the call `uncertain` under the new fence without running it, because nothing here can tell what the lost call created. A lost call with no associations is ended `uncertain` by `Begin` itself.

`startForkCLIBridge` in `fork_cli_bridge.go` starts one bash process on the agent through `ForkDialBridgedProcess` and serves the `coder tool` calls of that process over the same websocket. Only the script path below calls it. The bash call's tool call ID is the process ID, so a start without one is an error. The bridge mints the grant before it dials, with an expiry of the bash call's TTL, writes one `BridgedStart` with a new binding ID, the process request, the TTL, the limits and the cancel and stdin capabilities, and reads one `BridgedStarted`. Each of the write and the read has 10 seconds. The answer must name the bash call's process ID. A replayed answer must not be bridged and must carry no launch digest. Any other answer must carry the launch digest that coderd computed from the same start and chat. A violation closes the stream with `PolicyViolation` and returns an error. A refusal from the agent returns its error. A replayed or unbridged process gets a bridge that serves nothing.

The bridge builds the wire form of each call result as it sends it and never stores that form. `FullResults` sends the result with its attachments. Without it, `forkCLISummarizedResult` turns each attachment into a notice from `Attachment.Summary()`, and the status and exit code stay as they were, because an agent's relay decodes a result strictly and an older one refuses a field it does not know. No caller sets `FullResults` yet, so every result goes in the old form, and #723 turns it on for agents that accept it. The bridge keeps the attachments of each result before it summarizes it, so the bash result names them in either form. The user result never goes over the bridge, at any level. There is no protocol bump.

The dial decides the fallback. A 404 or 501 wraps `errForkCLIBridgeUnsupported`, and only then may the caller start the process another way. An agent that answers the start with a typed `version_mismatch` refusal returns a `forkCLIBridgeVersionError`, which wraps the refusal and `errForkCLIBridgeVersion`, and that sentinel wraps `errForkCLIBridgeUnsupported`. The agent refuses the start before it claims the process ID, so a plain start under the same ID runs the command once. A close with `PolicyViolation` and every other refusal stay errors with no fallback. A 503 means the agent has too many bridged streams. It returns `errForkCLIBridgeBusy`, a retryable `busy` error of the bash call, and never falls back to a process without a bridge. Any other error, including one after the dial, means the process may or may not have started, so the caller must not start it again.

A process request may name a shell in `forkclitool.ProcessRequest.Shell` and `workspacesdk.StartProcessRequest.Shell` (#723). Only `bash` is valid, and only the script path below sets it. A request without one keeps the JSON, the launch digest and the behavior it had before, so an ordinary execute call changes nothing and an older agent still accepts the start. An agent from before the field refuses a bridged start that sets it, because it decodes the start strictly, and its process API ignores the field. A set shell is hashed as one more length-prefixed field at the end of the launch digest. The agent (`agent/agentproc/fork_job.go`) runs such a command under `bash -c`, or under `sh -c` when it finds no bash on its PATH (always on Windows), and reports the shell it used in `BridgedStarted.Shell` and `StartProcessResponse.Shell`. It sets those answer fields only when the start named a shell, because `forkCLIBridgeDecode` refuses an answer with a field it does not know.

A process started with a shell is a job. On Unix the shell's output goes through a pipe that the agent copies into the process output, so a child started with `&` or `nohup` that keeps the pipe open does not hold up the shell's exit. When the shell exits, the output wait returns with the shell's exit code, and the process stays running while any live member of its process group remains. `ForkProcessJob` in the process info and the output response reports the shell, its PID, the signal that ended it, whether children still run, the tracking mode and whether work that left the group with `setsid` still held the output open. Later output of the children goes to the process output. Stopping the process, or closing the agent, kills the whole group. The process is done, and its exit event (below) is queued, only when the group ends. On Linux the agent reads `/proc` so a zombie member does not count as running. It checks the group every 500 ms for the first minute after the shell exited, then backs off to every 5 seconds, so a server started with `&` costs little over days, and a signal to the process makes it check again at once and start over at 500 ms. Work that left the group with `setsid` and still holds the output keeps it until it exits, since a closed read end would kill it with SIGPIPE. Its output goes to the process output until the manager forgets the process, and is discarded after that. Windows tracks only the shell. A bridged stream stays open until the process is done, so while the children run, bounded by the TTL.

A job of a chat whose directory does not exist, such as a removed worktree, starts in the chat's scratch directory (`agent/agentproc/fork_workdir.go`, #895), also when fork-chat-scratch is off. The agent checks the directory on each start, writes `forkclitool.MissingDirNotice` as the first line of the output and the log before the process starts, and sets `GIT_CEILING_DIRECTORIES` so git finds no repository in the home directory. The notice is text and no wire field, so any server shows it. A background result has no output, so `forkCLIScriptStarter.result` takes the notice from its output read, and the bash result carries it as a note. A start that names no shell can carry a `workdir` of the model's own, so it does not move, and it fails with an error that names the directory. So does a job whose directory exists but cannot be entered, or whose scratch directory cannot be created.

A job that a chat started also writes all its output to a log (`agent/agentproc/fork_job_log.go`), since the process output keeps only a 16 KiB head and tail. A start that names a shell gets one, so the request and the launch digest carry no new field; a start without a chat gets none. The log is `~/.coder/chats/<chat>/jobs/<id>.log`, next to the chat's scratch directory, with mode 0600 in directories with mode 0700. `ForkProcessJob.Log` reports its path, bytes, lines and the reason it was cut. A log takes at most 50 MiB and one million lines; the logs of one chat take at most 200 MiB together and those of the agent 1 GiB. When a log needs bytes that its chat has no more of, the logs of the chat's exited jobs are evicted, oldest first; when the agent has none, those of any chat. A job counts as exited once its process group ended, also when a process that left the group with `setsid` still writes. A job whose group still runs, such as a server started with `&`, keeps its log, since losing the log of a live server is worse than cutting a new one. So four such jobs that hold 50 MiB each take the chat's quota, and the later logs of the chat are cut with `Cut` `chat_quota`. The log is cut for a quota only when no exited log is left to evict. An evicted log has no file, reports `Cut` `evicted` with no path, and its read is a 404 whose detail is `evicted`. The log also stops when the disk has less than 1 GiB free, checked when it is created and after each 8 MiB, and when a write fails. A cut log keeps what it holds, says why in `Cut` (`job_bytes`, `job_lines`, `chat_quota`, `agent_quota`, `low_disk`, `write_failed` or `evicted`), and the job and its process output go on as before. A log that low disk or a failure stopped at creation has no file. `GET /api/v0/processes/{id}/fork-log?offset&limit` (`ForkJobLogConn.ForkReadJobLog`) reads a range of the chat's own job: 64 KiB by default, and a larger limit is clamped to 1 MiB. `Growing` says the log may still take output, which holds while the job or a process it left keeps its output open. When more of the log follows, a range does not split a character: it may end up to 3 bytes past the limit to finish one, and it is empty while a growing log holds only part of its first character. A range always moves forward otherwise, also with a limit of 1, and bytes that can no longer start a valid character count as read. The agent opens and reads a range under the log's lock, so removing the log never meets an open handle of its own, which Windows would refuse. When another program holds the file open, the removal fails with a warning, and the leftover sweep of a later agent run removes the file once it is 7 days old. Bytes that are not valid UTF-8 read as U+FFFD. The manager removes a log, and gives its bytes back to the quotas, when it forgets the process an hour after it exited and when the agent closes. One timer of the manager forgets exited processes that have logs, so a log does not wait for a list. The agent has no operation that clears the jobs of a chat. The first job log of an agent run removes the `<id>.log` files under `~/.coder/chats/*/jobs` older than 7 days by modification time, which an agent that crashed left behind; it follows no links. Another agent that shares the home directory keeps a log only while its job runs and for an hour after, so it loses one only for a job that wrote nothing for 7 days.

The grant lives as long as the stream: the TTL of the bash call, counted from the start. A timer closes the stream when it expires. Each call also has its own bound, `Limits.CallTimeoutMS`, which coderd enforces with a quartz timer whatever the agent does. A call that times out before it started ends `canceled` with code `timeout`, and one that times out after it started ends `uncertain` with code `timeout`, because its effects may have happened.

Every call runs through one `forkCLICoordinator` under that grant, so ordering, halting, hooks and billing work as for any script call. `whoami`, `list` and `describe` check the grant and the catalog digest on every request, so a policy change refuses them with `grant_expired`. `list` shows the entries the script may call and the standalone entries, which it must run as the only foreground command. The stream itself grants nothing.

The limits of one stream are fixed in code. At most 4 reads and 4 cancels are in flight, calls are bounded by `Limits.MaxConcurrentCalls`, and a request over a limit is refused `busy`. A stream runs at most 4096 calls, and later calls are refused `grant_expired`. A call with a request ID the stream already used is refused `invalid_input` at once and never runs, so a cancel always reaches the call that does. A cancel for a request ID with no call yet leaves a tombstone, at most 256 per stream with the oldest dropped first, and that call then ends `canceled` without running. A cancel of a running call waits up to 5 seconds for it, then reports `uncertain` when it has not ended. A result over `Limits.MaxResultBytes` is answered `uncertain`, since the call ran. The read limit is `Limits.MaxRequestBytes` plus 64 KiB for the frame envelope. A binary frame, a frame that does not parse, a response frame or a frame ID still in flight closes the stream with `PolicyViolation`. A response that cannot be written within 10 seconds closes the stream.

A dropped stream, a TTL expiry and `Close` all cancel every call before the stream closes, so no call starts after it is gone. A call that had not started ends `canceled`, and one that had started ends `uncertain`. A call canceled while its tool still runs ends as `uncertain` and gets no post hook, only its pre hook. A server stop ends a script's calls the same way, because a script call is never replay safe, so none of them is released. A call whose tool returned before a script cancel, its call timeout or the end of the bash call keeps its outcome and still runs its `post_tool_use` hooks, which only the hook dispatcher's timeout and the script's own context bound. A turn interrupt cuts those hooks, and the call keeps its outcome and the hook results it already had. A call that finished before the drop keeps its outcome, and its hook results, paths and billed runtime still count for the turn even when its response was never written. `Close` waits for the goroutine of every frame before it closes the coordinator, and returns a `forkCLIBridgeReport` with the hook results in the order the calls ended, the usage and the first error that failed the turn. It never touches the process, which keeps running when tool access ends. `TestForkCLIBridgeStart` and the tests next to it in `fork_cli_bridge_internal_test.go` cover the handshake, the dial fallback, the reads, a policy change, the limits, cancels, the call timeout, the TTL, a drop and invalid frames against a fake `ForkBridgedConn`. The script tests below run it against a real agent.

The script path in `fork_cli_bash.go` runs a script that the admission above left unanswered, as the `bash` tool on the upstream tool path, beside the other calls of the step. `forkCLITurn.script`, a `forkCLIScriptRuntime`, holds the dispatcher and the limits of the step's scripts. Like the other runtimes it comes from `Server.forkCLITurnSource`. `forkExecuteCLIControl` leaves a script to this path through `isScriptCall`. `executeLocalTools` calls `forkCLIScriptContext`, which puts a `forkCLIScriptStep` for the step's `bash` calls in the context of the tools, and `forkCLIBashTool.Run` hands each call to `step.run`. Without that step the tool answers "bash is not available in this chat yet".

- `run` decodes the persisted input and decides it again on the current tools, policy and shell state, with the `Admit` wrapper and `admitShell` and without hooks, since the pre hooks ran when the step was committed. A call that `admitShell` now rejects, such as a script whose workspace stopped since admission, gets the same refusal text that admission gives. It takes the tool call ID from the context, binds the workspace through `turnEnvironment.forkBinding` and runs `chattool.Execute` on the call. Execute sees `forkCLIScriptConn`, an agent connection whose `StartProcess` goes through `forkCLIScriptStarter`, so it reads the output and hands a long command off as it does for its own calls.
- The starter starts the process through `startForkCLIBridge`, with the bash call's tool call ID as the process ID. A dial that fails sent nothing, so it is tried again, at most 3 times. A start goes out only for a call that was surely never sent (`fork_cli_unsent.go`), because an agent that restarted forgets its tool call IDs and would run the command again. That is the first generation attempt on a history version equal to the revision of the call's message, or a call that `Server.forkCLIUnsent` remembers: the attempt right before on this server, at the same history version, sent nothing. For every other call, and after a start whose answer was lost, `takeOver` reads the process by its ID and sends nothing. A process the agent knows is taken over without tool access. Otherwise the call ends with `exit_code` -1 and an error that says the outcome is unknown: `errForkCLIScriptGone` when the agent answered 404, and `errForkCLIScriptUnknown`, which says the command may still run, when the process could not be read or the agent not reached. The server logs each such outcome at Info with the chat, the process, the attempt and whether the agent answered 404. A start without the bridge follows the same rule, and an error status from the agent means that nothing started. Only `errForkCLIBridgeUnsupported` on the first attempt starts the process without the bridge, and that answer is remembered through `forkCLIAgentFacts`, so later calls skip the dial. The step keeps it for the connection. When the agent row names its run, `Server.forkCLIAgents` also keeps it for the run, keyed by the agent ID, `started_at` and the version, so later steps and other chats on that run skip the dial too, and a restart or an update asks again. A row without `started_at` keeps the answer in the step. A cached connection binds the row that its status check just read, through `forkWithFreshAgent`, so the key follows a restart that kept the connection. Only that definite answer is remembered: a dial or start error that leaves the answer unknown is asked again by the next call. The memory drops its oldest runs past 1024, and its oldest chat and run pairs past 4096. A typed `version_mismatch` refusal counts as an agent that cannot bridge, so on the first attempt the call goes straight to the plain start and the answer is remembered as `forkCLIUnbridgedVersion`. Any other refusal from the agent is never tried again with the same start. An agent that cannot parse the start closes the stream with `PolicyViolation`. A close is a `forkCLIBridgeUnreadError`: the agent started nothing, so the starter steps down one `forkCLIStartLevel` and starts again, without counting an attempt. The levels, newest first, are the start that names `bash` and the plain start of the first bridge version. The step remembers the level for the connection through `levelOn` and `rememberLevel`, so later calls of the step skip a level the agent refused. A later step tries the newest level again. A close at the last level fails the call. A start without the bridge also names `bash`, and an agent from before #723 ignores it.
- A started process has a `job` object: the process ID, the shell, and, from the job an output read reported, the PID, the signal, the tracking mode, whether children run or left the group, and the log. The result carries it beside the execute fields only when it says something the execute fields do not: the call went to the background or truncated its output, the command ran with `sh`, a signal ended it, children still run or left the group, or the log was cut or evicted. A plain call on a current agent has the execute result as is, byte for byte. `forkCLIScriptConn.ProcessOutput` tells the starter each job it reads. A call whose execute read none, such as a background call, reads it once more with a 5 second bound, unless the agent reported no shell. An agent that reported no shell is from before #723, so the job says `sh` and the result gets a note that the agent kept no log. Notes also say when the command ran with `sh`, when the agent keeps no log (#807 to #810), when the log was evicted or cut and why, and, for a truncated output with a whole log, the log's path and that tail or grep reads it. The notes about an old agent, `sh` and a missing log show once per chat and agent run, or once per connection in a step when the row does not name the run; a later truncated or background call says again that no log was kept. When the shell exited and children still run, a note names the process ID and says that process_output reads them and process_signal stops them, as `coder tool` commands when the turn does not offer those tools. Work that left the group gets a note that it is not tracked. Notes join the note execute set, one per line.
- The start has a bound of its own. The dial, the handshake and the retries end with the context that execute passes to `StartProcess`, which ends at the foreground threshold. A background start has no deadline there, so the starter gives it the default threshold of 60 seconds. The bridge then serves the calls under the turn's context, so the end of the start context does not end tool access.
- The grant lives for the call's foreground threshold plus 10 seconds, within `forkclitool.MaxBridgedTTL`. The default limits are 1 MiB per request and per result, 4 calls at once and a call timeout of 5 minutes, clamped to the grant's lifetime. Each call of the script gets its own tool call ID, a UUIDv5 of the bash call's ID and the call's ID, so a tool sees the same ID on a replay.
- Tool access lasts as long as the bash call. The bridge closes when execute returns, even when the command keeps running, and a backgrounded result gets a note that its `coder tool` calls now fail. When the bridge's report has an error that fails the turn and the process may still run, the process group is killed with its own 10 second bound.
- Secret answers (`fork_cli_secret_answers.go`). Each bash call reads the chat's answers once, and the bridge checks every call of the script against that one set before it admits the call. Only `write_file` and `edit_files` get a value: the bridge walks the decoded input and replaces a clear value, whole and in a form the scrub knows, only inside string values, longest value first, so the journal binds the input with the placeholder. A value that appears as a key or a number, or in a form the walk cannot place, is refused. Every other tool, including a nested `execute`, an MCP tool, `spawn_agent` and `message_agent`, refuses a clear value with `invalid_input` "this tool cannot take a secret answer" and gets placeholder text as it is. Values under 8 bytes are not checked, so such a value in the input of a script's call is stored as clear text in the journal and reaches the hook payloads as clear text. Because the set is fixed per bash call, an answer that arrives between a call and its replay never runs the tool twice: the replay matches the bound input or is refused. The bash call's own command goes through the `execute` wrapper in `st.run`, bridged, unbridged or as `sh`, which substitutes the command and scrubs the output.
- A result of a process started without the bridge whose command names `coder tool` gets a note that says why: an outdated agent, which a restart of the workspace updates, an agent that speaks another bridge version, which a restart gives the server's version, or a platform that cannot bridge. All end with `forkCLIScriptLiteralHint`, which tells the model to run one `coder tool` command alone in the bash call, without a pipe and without `async_after_ms`, so the server runs it. It lists only what `TestForkCLILiteralStepUnbridgedHint` runs on an agent without the bridged route: a tool call with inline input, as flags or as a JSON object, and literal list, whoami and help. It says that input from `@file` or `--json -` is a script and so does not work there. A process that was taken over and whose command names `coder tool` gets a note that the first connection was lost, so the model checks what the command did before it runs it again. A start that the agent answered without a bridge gets a note that the agent could not open one.
- `forkPostToolUseResults` runs the post hooks of the step with the script results presented as execute results. The hook results of the scripts' calls come first, in call order, their runtime outside the bash call adds to the step's billed runtime, and the first script error fails the turn unless the step already failed it.
- An interrupt cancels a script once. `forkCLICancelName` cancels the call as the execute process it is, unless the chat declares its own `bash` tool, and `forkCLICancelToolCall` sends one cancel to the agent and reuses its answer.

A worker lost while a script runs does not run the script twice. `Server.Close` ends the worker's context and sends no cancel, so the stream drops and the process keeps running on the agent. The next worker finds the committed step unanswered and runs the call again under the same tool call ID, because `chattool.ToolCallIDs` derives it from the chat, the assistant message and the provider call ID, which are all persisted. The call was sent before, so the new worker sends no start: `takeOver` finds the process, and the worker reads its output and exit code. That process has no bridge, so its later `coder tool` calls fail. When the agent restarted too, or forgot the process an hour after its end, the call ends with an unknown outcome. The server cannot tell a call that waited for the agent when its worker was lost from one that ran, so such a call also ends that way when the agent does not know it.

With `forkCLIScriptRuntime.Journal` set, each call of a script claims in the nested call journal through `forkCLIStepJournal`, fenced to the task and generation attempt of the step and bound to the agent and the bash call's process ID. A replayed call runs no tool and no hook and charges nothing. A claim refused because the task no longer owns the chat or its generation records the step's fence and ends the bash call's context. The step then refuses that script call without running it, does not kill the process, commits nothing and refuses its later bash calls with "the turn moved to another worker". The process stays with the worker that owns the chat now, which runs the call again and reads its output. A claim that failed for another reason refuses only that call.

An agent restart while a script runs behaves as it does for a native `execute`: when the old agent dies before its last output response leaves, the output wait can hang on a connection that never closes, until the foreground threshold ends it, 60 seconds by default.

`fork_cli_bash_internal_test.go` covers the step against a fake agent. `fork_cli_bash_e2e_internal_test.go` runs a real agent and a re-executed test binary as the `coder tool` client: `TestForkCLIE2EForeground`, `TestForkCLIE2EDenied`, `TestForkCLIE2EScriptCancel`, `TestForkCLIE2EBackground`, `TestForkCLIE2ETurnFailure`, `TestForkCLIE2EInterrupt`, `TestForkCLIE2EReplay`, `TestForkCLIE2EWorkerLoss`, `TestForkCLIE2EAgentRestart`, `TestForkCLIE2ENoBridge` and `TestForkCLIE2ELostFence`. `fork_cli_bash_journal_internal_test.go` runs the journal against a real database: `TestForkCLIScriptJournalReplay` replays a script call without a second run or charge, and `TestForkCLIScriptJournalLostFence` refuses a call whose task lost the chat.

On a turn with a CLI source, the model sees the raster images it attaches (`fork_cli_model_media.go`, #726). `forkWithCLITurn` wraps the native `attach_file` as `forkModelMediaTool` after the source took its snapshot, so the calls of a script keep the unmarked tool. An MCP or dynamic tool of that name is not native and stays as it is, and `forkCLIUnwrapTool` removes the wrapper. The wrapper adds "An image is also shown to you in the tool result. Only the newest attached images stay in context." to the description. A successful result whose `media_type` is not a raster image, such as a PDF or a text file, stays as it is, with no marker and no note. For a raster image, the wrapper loads the stored file once and runs the full `view_image` check in `forkImageShowable`: a PNG, JPEG, GIF or WebP, a valid structure, at most 8000 pixels per side and 25 million pixels in total, pixels that decode, and a still GIF or WebP. A pass adds `"model_media": true` to the result. A failure, or a file that cannot be read, adds the reason as `"not_shown"` instead, and the attach still succeeds. Every prompt build reads the rows again, so `buildTurnEnvironment` calls `forkResultMedia` on each step, before `replaceUnsupportedMedia`, and a live step and a rebuilt one get the same prompt. It turns each marked result into tool result media with the result JSON as its text. A marked result counts only when the server alone wrote its tool row, a row with no `CreatedBy` (`forkServerToolResults`). A client posts the result of a dynamic tool and of a client call, and a dynamic tool can be named `bash` or `attach_file` on a turn without the native tool, so such a result stays text (`TestForkResultMedia/ClientResult`, `TestForkResultMediaBash/ClientResult`). A result is delivered only when its file is a file part of an assistant row the model sees, the chat links it, it has the owner and organization of the chat, it is a PNG, JPEG, GIF or WebP, the model accepts its type and it is within the model's image limit. The build does not decode the image, because the attach checked it once. Native `attach_file` stores the file under the organization of the workspace, which the API requires to be the organization of the chat, so a file of another organization fails safe as text. Every other marked result keeps its text, with a note in front: the file is not an attachment of this chat, no longer exists, is not a PNG, JPEG, GIF or WebP image, has a type the model does not accept, is too large, or is no longer in context. It keeps the newest 8 deliverable images within 10 MiB together, with one metadata query for the chat and a load of the bytes of the kept files only. A failed query leaves the prompt as it is. `limitViewedImages` then counts the delivered images with viewed images and other images in one count and one byte budget, and drops the oldest with "[image no longer in context: ...]". An attached image over the image limit of the model gets "[image omitted: ...]". When a caller-supplied `view_image` owns the name, its results stay as they are but count as other images, so attached images stay bounded in the prompt and in compaction. An unmarked result, such as one from before this change or from a turn without a CLI source, stays text. `TestForkResultMedia`, `TestForkModelMediaTool` and `TestForkModelMediaLimitViewedImages` in `fork_cli_model_media_internal_test.go` cover the rules, and `TestForkCLIE2EModelMedia` attaches an image with a real agent and checks that the prompt of the next step and a prompt rebuilt from the rows are equal.

A bash call also names the files its `coder tool` calls stored (`fork_cli_bash_result.go`). The script path and the literal step path pass the attachments of the call to `forkCLIBashWithRefs`, which adds them as `attachments` to the execute result JSON, in the order the calls ended, and links each file with an ID as an attachment of the result, so it is a file part of the assistant row. An attached raster image gets the same check as the native result, `forkAttachedImageNotShown`, and `model_media` or `not_shown` on its entry. A result that is not an execute result gets one line per file from `Attachment.Summary()`. File names come from the workspace, so `forkCLIBashSafeText` drops control and format characters and cuts them to 120 runes. A prompt build treats each marked image of a bash result as a candidate of `forkResultMedia`, with the same checks and the same budget as the native results. The bash result stays text. The images of one step go in one user message after the tool messages of that step, grouped by bash call in call order, with a line that names the call and says Coder added them, so the same rows give the same message on every build. That message carries the `forkBashMediaKey` provider option and exists only in the prompt, never in a row. `limitPromptImages` counts its file parts as attached images and replaces a dropped one with its note. The compaction estimate of the trailing tool results, `trailingToolResultTokens`, skips the marked messages at the end of the prompt and counts their bytes (`chatloop/fork_bash_media.go`, `TestForkTrailingToolResultTokensBashMedia`). `TestForkCLIBashWithRefs`, `TestForkResultMediaBash`, `TestForkModelMediaLimitBashImages` and `TestForkCLILiteralStepAttach` in `fork_cli_bash_media_internal_test.go` cover the rules, `TestForkCLIForegroundAttachFileLiteral` the literal route, and `TestForkCLIE2EBashAttach` and `TestForkCLIE2EBashAttachCap` run scripts on a real agent.

A bash call that is one literal `coder tool <tool>` call, a literal server call, gives the model the image its tool returned as the media of the bash result, as a native call of the tool does (`fork_cli_literal_media.go`). `forkCLIImageMedia` takes a PNG, JPEG, GIF or WebP from the tool result, and `forkCLILiteralImage` runs the `view_image` check of `forkImageShowable` on it. The result keeps the execute JSON as its text, and its notice says whether the image is shown and, when it is not, why. The image lives in the stored tool result, as a `view_image` image does, so a rebuilt prompt shows it too, and the chat stores no file for it. The journal keeps only the notice, so a replay of the call has no image, and its notice tells the model to run the call again. A script call gets only the notice, which says that scripts do not receive the media and that a whole bash call of the tool shows it. Other media, such as audio or a PDF, get only that notice on both routes. `limitPromptImages` counts the image of a bash result with the attached images, and a dropped one gets its own note. `TestForkCLIScriptMediaNotice`, `TestForkCLIImageMedia`, `TestForkCLILiteralImage`, `TestForkCLILiteralImageResponse` and `TestForkCLILiteralImageLimit` in `fork_cli_literal_media_internal_test.go` cover the rules, `TestForkCLILiteralStepImage` the step path, and `TestForkCLIE2ELiteralImage` a literal call and a script on a real agent.

The server control path in `fork_cli_control.go` runs one `bash` call that `admitShell` routes to a server control action, a bootstrap tool or a literal server call. Only the step path below calls it. No grant authorizes it, because it is the model's own call and not a call a script makes. `control` decides the persisted bash call again on the current tools and policy with `admitShell`, without hooks. It refuses the call when the decision is no longer a server control action, the bootstrap or a literal server call, and when it binds another tool than the one the step admitted. It also refuses a journal scope that names another bash call, chat, organization or actor than the dispatcher's, so a wiring mistake never claims a call under another chat's key. After that decision it shares `run` with `Dispatch`: the journal claim, the `pre_tool_use` hooks under the bound tool's name, the run through `chatloop.ExecuteLocalTools`, the `post_tool_use` hooks and `Finish`. A script call runs with the zero `forkCLIRunOptions`. The control path adds a publisher that addresses the tool's streamed parts to the bash call, and a billing recorder that gets the run under the place of the bash call in its step.

- The request ID is a UUIDv5 of the chat, the assistant message and the bash call ID, so every attempt of the call claims the same row. A recorded outcome replays with no hook, run or charge.
- The journal always records these calls. `forkCLIReplaySafe` sets `ReplaySafe` from the declaration of the bound tool: a built-in tool that is read only, idempotent or keyed by its call ID is replay safe. `spawn_agent` and `message_agent` are replay safe only when their replay safe wrappers apply, that is with fork-nested-subagents on or the Task tool active. Any other tool, and any tool that is not built in, is not. A call lost after its claim runs again under the new fence only when its row and the retry are both replay safe. Otherwise it never runs again: it ends `uncertain`, or reconciles what it recorded when it has associations. A call lost before its claim runs once.
- The caller owns the claim's transaction through `ClaimTx` on the journal scope. It runs `Journal.BeginTx` in a transaction it opens, such as one that fences the chat's generation, so the claim commits only while that check holds. An error of `ClaimTx` that is not the claim's own rolls the claim back and refuses the call as canceled before it started.
- A replay returns the journal's redacted and bounded copy of the result, not the result the run returned. The bash result carries no client metadata of the inner tool, so a card such as a child chat link must come from the journal (#727).

The step path in `fork_cli_control_step.go` runs a server control action that the admission above left unanswered. `executeLocalTools` calls `forkExecuteCLIControl` first, and it handles the step only when the turn has the control runtime and the projected `bash` tool and the step left exactly one unanswered call, a `bash` call that is neither a script nor a literal server or bootstrap call. Otherwise the step runs as upstream does. Every CLI step has the control runtime.

- The step is committed first, as upstream commits a step with local tool calls, with the effective input of the `bash` call through `Overrides` and no park. The `bash` pre hooks ran before that commit, once.
- The step decides the persisted call again on the current tools and policy, without hooks: the strict decode, the shell policy, `admitShell`, and the refusal of a server action that bash cannot run yet. A refusal commits an error result for the `bash` call with no journal row and no hook. `control` then decides it once more before any hook as well.
- The bound tool gets the tool call ID that upstream gives the `bash` call, `chattool.ToolCallID` of the chat, the assistant message and the `bash` call ID, through `workspacesdk.WithToolCallID` on the dispatcher's `ToolCallContext`. A tool that keys its effect by tool call ID sees the same ID on every attempt.
- The claim runs in `ClaimTx` under the generation fence: `machine.Lock`, `verifyTaskFence` with `requireHistory` on a `running` chat, `verifyGenerationFence` on the step's attempt, then `forkdb.From` and the journal claim in the same transaction. The claim commits only while this task owns the chat and the attempt.
- The hooks run in this order: the `bash` pre hooks as `execute` at admission, the bound tool's pre hooks, the tool, the bound tool's post hooks, and the `bash` post hooks as `execute`. The `bash` post hooks run once, after `Finish`, and only on the attempt that claimed the call.
- A call that another worker holds is `busy`. The step commits nothing, waits one renewal of the holder's lease (`RenewEvery`, or a third of the lease, 20 seconds by default) and claims again. The first wait logs at info and the later ones at debug. A holder that died frees the call within its lease and one renewal.
- A call whose holder died after its claim is lost, and `Begin` ends it `uncertain`. The step commits that outcome and the tool does not run again.
- A retry on any worker finds the call in history under the same request ID and gets `Replay`: the journal's copy of the result, committed with no hook, no run and no charge.
- A fence that moves, at the claim or later, or a context that ends, exits the task with `errTaskExpectedExit` and commits no result. An interrupt then answers the `bash` call with its synthetic cancellation, as for any local tool call, and the chat does not fail. A fence lost inside the claim's transaction rolls the claim back.
- A server stop ends the task with `errForkTaskReleased`, which the runner sets through `forkTaskContext` in `fork_cli_release.go`. A replay safe call such as `wait_agent` then gives up its lease with no outcome, as the dispatcher above describes, and the step commits nothing and bills nothing. The next worker runs the step again: the `bash` pre hooks ran at admission and do not run again, the bound tool's pre hooks do, and the run bills its own runtime. A call that is not replay safe keeps the outcome it recorded, and the rerun replays it. When an interrupt comes after the stop and before a worker takes the chat, the interrupt answers the `bash` call at once and nothing runs the call again. Its row stays open until the sweep ends it `uncertain`, about a minute after the stop, since the chat no longer runs that step and the rerun grace does not apply. `fork_cli_release_internal_test.go` stops a real server and starts a second one on the same database: a wait, two waits in one step, a literal read, a stop before the call started, and a stop followed by an interrupt, with an interrupt and a call that is not replay safe as the cases that end as before.
- A hook error after the claim fails the turn after the step commits. When the bound tool's hooks fail, the committed result is "the call failed the turn; its effects may already have happened". When only the `bash` post hooks fail, the committed result is the tool's result. The hook results are committed in both cases. When both fail, the first error fails the turn and the `bash` post hook failure is logged.

A hook failure is not recorded apart from the result. If the `bash` post hooks fail and the commit of that step then fails with a retryable error, the retry replays the journal's outcome and runs no `bash` post hook again, so it does not fail the turn. A durable record of hook failures belongs to the nested call journal work of #727.

The literal step path in `fork_cli_literal_step.go` runs literal server calls and bootstrap calls inside the step, beside the step's other calls, as upstream runs native tool calls. `forkCLIScriptContext` puts the step's state in the context once the attempt has begun, and `forkCLIScriptStep.run` sends each such call to `runLiteral`.

- Each call goes through `control` with its own journal key, the bash call's ID under the step's assistant message, and its own claim under the generation fence, `forkCLIStepJournal`. Every attempt of a call claims the same row, and a replay runs no hook and bills nothing.
- All literal calls of a step share one `forkCLICoordinator`, which only places their inner calls: reads run at the same time, and serial tools and calls with the same order key wait, as native calls do. `forkCLILiteralChain` makes the calls enter the coordinator in call order. A call releases the next one once it has placed its inner call or has ended, and a call that finds its claim `busy` first places its inner call and then releases it.
- A busy call waits one renewal of the holder's lease and claims again, as on the control step path. While it waits, the call keeps its place in the step's coordinator, so a later serial call or a later call with the same order key waits for it and the other calls go on. The wait is not billed. `chatloop.ForkBillCallSpan` bills the bash call for the inner run only, from its start to its end, so the hooks and the journal record are not billed either, and `ForkUnbillCall` bills nothing for a replay, a refusal or a call that never ran. The interrupt result bills from the start of the batch, as upstream does.
- A fence lost inside any call's claim sets the step's fence through `setFence`. That stops the coordinator, which cancels the step's other literal calls but not its scripts, and `executeLocalTools` returns `forkCLIStepFenceError` before it commits anything, so no sibling result commits. A sibling canceled this way records `canceled` or `uncertain`, and the rerun replays that outcome, because its task did not end and so the call is not released. A turn failure of one call also stops the coordinator. A call that waited for the call before it does not start when the fence or the coordinator has ended.
- An interrupt cancels the running literal calls, and as for native tools, every call of the step gets the interrupt result. A call that finished keeps its `completed` journal row and does not run again.
- The interrupt result of a literal call comes from `forkCLICancelLiteral` in `fork_cli_literal.go`, which the cancel path of the upstream task and generation code reaches with the assistant message ID. No turn snapshot exists at interrupt time, so it decides from the call's journal row, not from `admitShell`. A call with no row is not a literal call and is canceled as a script. A literal `write_file` or `edit_files` call is canceled on the agent as that tool, under the bash call's ID, and gets the bash result the literal call gives. Any other literal call, and a finished one whose cancel the agent did not receive, gets the default interrupt result, so the result never says that a call which ran made no changes.
- The outer `bash` post hook runs once for a call that claimed its row on this attempt. It runs for an admit refusal too, and not for a replay or a call that never claimed.

The same path runs a stepped control action: a server control action that `steppedControl` in `fork_cli_control_shared.go` admits. `forkCLIStepControlTools` lists the tools explicitly: the subagent, ACP, wait, automation, notification, family, chat search, workflow and memory tools. The entry must have ID `builtin:` and its name, and the turn must not stop after the tool or require it to be the only call of its step. So several `wait_agent` or `spawn_agent` calls of one step run at the same time, as native calls do. A new standalone builtin runs alone until it is added to the list. The pause names, the workspace lifecycle tools and `advisor` stay alone, and a step that holds one of them refuses only that call while its other calls run. A stepped control action follows the rules of the bullets above, with two differences: its result is the inner call's result, not `coder tool` output, and `StepResult` keeps that result off the stream, because the step commits and publishes it. The unbilled subagent tools stay unbilled. The coordinator orders a stepped control action against the other server calls of the step, but not against a native call of the same step, so a native call and a bash call with the same order key may run in either order.

The advisor sees the conversation up to its own call, and on the flat path that call is marked pending. As a control action, its call in the conversation is the bash call, which has another ID. `control` puts both IDs in the context, and `forkCLIAdvisorTool` gives the advisor a snapshot in which the bash call carries the inner call's ID, so the advisor sees that bash call as pending, not as interrupted. The advisor runtime is built anew for each step with the uses of the current turn. `forkAdvisorUses` adds the advisor calls that bash ran, which it finds in the history and confirms in the journal, so the limit holds for the whole turn. A failed run and a call over the limit do not count, and a purged result does.

`create_workspace`, `start_workspace` and `stop_workspace` run on this step path as server control actions, so a chat with no shell can create or start its workspace, and the next step reads the new shell state. One call never creates two workspaces. The journal claim and its fence let one worker run the call. The three tools are declared idempotent, so they are replay safe, and a lost call runs again under the new fence when the retry is still replay safe. `chatCreateWorkspace` in `coderd/exp_chats.go` binds the chat in the transaction that creates the workspace, and `checkExistingWorkspace` in `chattool/createworkspace.go` reads the chat again before it creates, so a second call returns the bound workspace. A lease renewal that fails cancels the running call's context, so a create whose transaction has not committed rolls back.

One window stays open, the same as for the native tool. When the old worker's transaction is still open as its lease expires, a new call reads no workspace, both commit, and `UpdateChatWorkspaceBinding`, which has no condition, leaves the first workspace unbound. `forkCLIUncertainHint` adds to an `uncertain` result of these tools that the workspace may have changed and that the same command is safe to run again, because each tool reads the chat's workspace first and changes nothing that is already done. For an at least once built-in tool it adds that the command may have taken effect and that the model should check before it runs it again.

`fork_cli_lifecycle_step_internal_test.go` covers them: `TestForkCLILifecycleStep` runs create, stop, start and a second create, with the shell state of the step after each, `TestForkCLILifecycleStepLostLease` a lease taken during a create, which cancels its context and ends the call `uncertain` with the hint, `TestForkCLILifecycleStepInterrupt` an interrupt during a create, and `TestForkCLIUncertainHint` the hint. `fork_cli_rerun_internal_test.go` runs a lost replay safe call again for `spawn_agent`, the Task tool, a workflow and a shared step. The tests use a fake create, so they do not run the rollback of the real transaction.

The pause mapping in `fork_cli_control_pause.go` lets a `bash` call run `ask_user_question`, `propose_plan`, `new_context` and `workflow_report` as server control actions. Each pauses, ends or redirects the turn, and the readers of history that look for these tools by the name of their result also take a `bash` call that ran one. The names are reserved for builtins, so a call that ran one carries the journal tool ID `builtin:<name>` whatever the catalog of a later turn holds, and a change of catalog or policy never loses a stop.

- `forkCLIControlPauses` is pure. It returns the `bash` calls whose persisted effective command parses to one literal `coder tool` call of a wanted name and whose result is not an error, in the order of their results. A script, a compound command and any other command never match. Tool help of such a name is a candidate, and its query finds no journal row. A call pairs with its own result through a queue per call ID, as for duplicate call IDs in one batch.
- `forkCLIControlPaused` is the one store-backed check. It reads the journal row of each candidate, latest first, under the control request ID, and takes it only when the row is in this chat, under the same assistant message and call ID, with tool ID `builtin:<name>`, state `completed` and a result whose status is `completed`. A payload purge keeps the status, so the check holds after a purge. A history with no candidate reads nothing, so an ordinary chat runs no extra query. A store error is returned.
- `forkDecideGenerationAction` wraps `decideGenerationAction` in `generation.go`. It looks for a stop-after pause name in the rows of the current turn. When one ran through bash, it counts `bash` as a stop-after tool for that decision, so the same checks end the turn with `stop_after_tool`. It returns a store error. A worker that takes the chat over decides the same, because the check reads only the history and the journal.
- `forkNewContextRequested` serves the four readers of `new_context`: `tokenBudgetTriggers`, the compaction, `contextWindowRollover` and the token budget message. `tokenBudgetMessage` reads the journal only when `tokenBudgetRequestDue` says a request is due. `contextWindowRollover` logs a store error and keeps the old label. A CLI turn offers the model only `bash`, so the compaction judges its token budget by the snapshot's tools (`tokenBudgetTurnTools`), the list `tokenBudgetTriggers` saw.
- An async `ask_user_question` that ran through bash sends its question in the web push, as a direct call does, through `lastAsyncQuestion` on the inner result.
- `workflowStepReport` falls back to a `bash` call that ran `workflow_report` when no direct report comes later. A history with no candidate reads nothing, and a chat that `workflowStepDef` does not take as a step gets no value. The value is the parsed input of the persisted command, accepted only when its journal input digest matches. The journal's input digest is the one before the bound tool's pre hooks, so when a pre hook of `workflow_report` rewrote the input, the value is the journal's effective input instead, the input the tool ran with, as the live run takes it. When the journal holds that input only by its length, because it is over the limit, or no longer holds it, after the payload purge or `dbcrypt delete`, the report is not available: `workflowStepReport` returns `errForkCLIWorkflowReportUnavailable`, and the history scan of a resume fails the step with that reason and stops its child. It never falls back to the persisted command or to an earlier report, so a hook that redacts the value never leaks the unredacted one through a resume.
- A secret answer stays a placeholder. The control path runs `ask_user_question` through `secretAnswerTool` with substitution off, so the clear text never reaches the `bash` result, the journal or a hook payload.
- The UI readers of these tools (the tool renderers, the question dock and the context window divider) read only direct calls. #727 maps them. The descendant question row, the questions route and the secret answer route key on the inner request ID, which the bash part does not carry, so #727 must expose it.

`fork_cli_control_pause_internal_test.go` covers the pure match, the store-backed check, the decision and each reader. `TestForkCLIControlPauseProposePlan`, `TestForkCLIControlPauseNewContextLive` and `TestForkCLIControlPauseWorkflowReportLive` run `propose_plan`, `new_context` and a step child's `workflow_report` end to end through a live chat.

`forkCLIControlStatus` in `fork_cli_control_status.go` makes a bash call fail when an orchestration tool reports failed work as a plain result. `wait_agent` and `Task` fail on status `error`, and `run_workflow` and `await_workflow` fail on `failed`, `interrupted` and `stopped`. The bash call then answers with a tool failure whose message is the tool's full JSON result, so the model still reads every field. A wait that times out with status `running` stays a success, because the work still runs. The journal keeps the completed result, so a replay maps it the same way. `acp_wait_agent` already returns an error result for a failed child and needs no mapping.

`fork_cli_control_internal_test.go` covers the request ID, a run whose hooks see the bound tool's name, the bootstrap with no workspace, each refusal, a script that still cannot reach a control action, a crash before and after the claim, and a `ClaimTx` refusal. `fork_cli_control_step_internal_test.go` runs the step path through dbauthz with the worker's context: `TestForkCLIControlStepBootstrap` the `list_templates` bootstrap with no workspace and the hook order, `TestForkCLIControlStepToolCallID` the tool call ID, `TestForkCLIControlStepRewrite` a rewrite by the `bash` pre hook that the bound tool's pre hook sees, `TestForkCLIControlStepInnerDeny` a denial by the bound tool's hook, `TestForkCLIControlStepHookTurnFailure` a turn failure after the claim, `TestForkCLIControlStepBusy` a call that another worker holds, `TestForkCLIControlStepFenceLost` a fence lost inside the claim, `TestForkCLIControlStepRetry` a replay after a failed commit, `TestForkCLIControlStepInterrupt` an interrupt during the run, `TestForkCLIControlStepPolicyChange` a policy that refuses the call by the time it runs, and `TestForkCLIControlStepRefusals` and `TestForkCLIControlUnsupported` the refusals. `fork_cli_control_status_internal_test.go` has `TestForkCLIControlStatus`, the status table and its replay, and `TestForkCLIControlStepStatus`, a `wait_agent` on the step path whose child failed and one that timed out. `fork_cli_shell_step_internal_test.go` adds `TestForkCLIControlStepReadTemplate`, the `read_template` bootstrap for a template that exists and one that does not, where the model sees only what the tool returned, and `TestForkCLIControlStepArchive`, an archive during the bound tool's pre hook, after which the tool has not run and no model step follows. It also has `TestForkCLIControlStepBootstrapReady`, a `list_templates` bootstrap that runs on the server with a ready shell, `TestForkCLIShellStepAgentRow`, where a ready shell gives a script the step's answer whatever the agent row says, and `TestForkCLIShellStepBuildReadFails`, a failed build read that fails the step and retries. `fork_cli_literal_internal_test.go` has `TestForkCLILiteralResultParity`, which renders call results through `forkCLILiteralResult` and through the real `coder tool` command and requires the same output and exit code, with `--output json`, a tool error, an uncertain call, a notice and a result over the shell's size limit. `fork_cli_literal_step_internal_test.go` runs literal calls through the step path: `TestForkCLILiteralStep` a `read_file` with a ready, stopped and building workspace, where no build starts, `TestForkCLILiteralStepJSON` `--output json`, `TestForkCLILiteralStepTwoReads` two reads that run at the same time, `TestForkCLILiteralStepTwoEdits` two `edit_files` calls on one file, `TestForkCLILiteralStepBesideScript` a literal call beside a script, `TestForkCLILiteralStepBesideAttach` a literal call beside a native `attach_file`, `TestForkCLILiteralStepInterruptSibling` an interrupt while one call waits and another has finished, `TestForkCLILiteralStepFenceLost` a fence lost in the first claim, which commits neither result, `TestForkCLILiteralStepAsync` calls with `async_after_ms`, `TestForkCLILiteralStepInterrupt` an interrupt during a long `process_output` that cancels the inner call, `TestForkCLILiteralStepLostLease` a `write_file` whose lease another worker takes, which ends uncertain and writes once, and `TestForkCLILiteralStepBilling` three reads where one waits on a busy claim and then replays, so the step bills only the two calls that ran and only the time they ran. `TestForkCLICancelLiteral` covers the interrupt result of a literal call from its journal row. `TestBeginTx` in `forkclijournal` covers a claim that commits and one that rolls back with the caller's transaction.

Two fork tables sit close enough to execution to describe here. `chatd.chat_descendant_questions` (fork-nested-subagents) holds the question a descendant chat asked with its blocking `ask_user_question`: one row per chat, replaced by each new question. Each row also stores the family root in `root_chat_id`, so the questions endpoint lists a family's open questions without reading chat messages. A question is pending while `answered_at` is NULL. The chatstate message insert sets `answered_at` and `answered_by` through a fork hook, in the same transaction as the message that retires the question: a visible user message for a question that is not secret (`message`), a user message that answers this call of a secret question (`secret_answer`), or a compressed context boundary such as a clear or a compaction (`context_boundary`). A message edit also retires a question that was asked after the edited message (`context_boundary`), because the edit takes it out of the history. Apart from a context boundary and an edit, only an answer to this call retires a secret question, and a model-only message retires a question only as a context boundary. A new question clears both columns. With `fork-chat-activity`, a root chat stores its own question in this row too (`fork_root_question.go`), in the transaction that commits the step with the tool result, so a step that fails to commit leaves no row. `fork_activity.waits_for_answer` reads it. Its items have `"async"`, which is true for a question that does not stop the turn. Only an answer from the user that names the call, a clear or an edit retires a question with `"async": true`. An ordinary message, a wake-up, a message of another chat and a compaction leave it pending. A plan mode question of a root chat (`"async": false`) follows the rules of a descendant's question, except that a message that answers another call leaves it pending. A chat has one row, so a `request_workspace` call replaces an open question of the root chat, and `waits_for_answer` then ends with the request. Questions that were asked before the experiment was on have no row. Fork code reads it around transitions: while a chat has a pending secret question, message sends other than the answer are refused, and `wait_agent` blocks on a child's pending question. `chatd.chat_secret_answers` (fork-nested-subagents) holds the secret answers to those questions, encrypted at rest by dbcrypt. Their values never enter chat messages: the secret-answer route stores the value and sends a user message that only reports that a secret answer was given, and the model sees only a `{{secret:<tool call ID>}}` placeholder substituted into tool inputs. Reads apply a 24 hour TTL, and dbpurge deletes expired values.

The wake-up tables drive work on their own schedule. When a wake-up comes due and its chat is not busy, the waker of a chat worker (see "Wake-up delivery" below) sends the prompt through `SendMessage` as the chat owner; an events wake-up whose watched events are not ready just moves its next run time. The delivered run row and the next run time commit in the send's transaction. The run row deduplicates occurrences, and a trigger on `chat_wakeup_runs` counts each delivered run in the chat's hourly run count, which is what the daily caps read.

An events wake-up stores each watched entry as one `chat_wakeup_watches` row: a child chat (`child_done`), a process (`process`) or a pull request (`pull_request`), with its baselines in `spec`. `delivered_at` marks an entry that sent its last message, `failed_at` keeps the first failed send since the last delivery, and `deliveries` counts the messages it sent. A delivery lists ready child watches with one query (`ListReadyChatWakeupWatches`) over the view `chat_wakeup_ready_watches`, which holds the one readiness rule: the open watch belongs to an active wake-up of a chat that would not queue a message, and either an event fired for it or its child is archived, or settled outside `running`, `interrupting` and `paused` with no open watch of its own and no unanswered question (`chat_descendant_questions.answered_at IS NULL`). The due query of the waker reads the same view, so a done child makes its parent's wake-up due without a poll. The workspace agent fires open process watches with the events it reports (see "Background process events" below), and the pull request poller reads open pull request watches from GitHub. A delivery locks the wake-up row, and then sets `delivered_at` (or bumps `deliveries` and clears the fired event) and inserts the run row, all in the transaction of the chat message. The write checks the `deliveries` value the poll read, so a second worker that read the same row delivers nothing. Run keys (`watch:<id>:<deliveries>`) keep run rows unique, so one occurrence counts once; delivery never reads them back. Watches are deleted with their wake-up or with a deleted child chat. The backfill that replaced the old `events` JSON pauses an active events wake-up that got no watch with reason `invalid_events` when its JSON is not an array or holds an entry it cannot turn into a watch, as the old decoder did.

The event wake-ups (`wait_for_events`) reach outside the database:

- With `pull_request_url`, one pull request poller per replica (`fork_pull_request_poller.go`) reads the pull request with the chat owner's GitHub external auth token. A delivery never reads it. Every 15 seconds the poller claims the due watches, 25 at a time (`ClaimDuePullRequestWatches`, by `spec.next_poll_at`, `FOR UPDATE SKIP LOCKED`), and moves their `next_poll_at` five minutes past the claim as a lease. Each claim of a pass takes only the watches due when the pass started. The poller reads each pull request once per chat owner, with the watches that also watch checks in a read of their own, and runs at most four reads at once, each with a 30 second timeout. The reads are conditional requests through the provider's in-memory ETag cache, with a `since` that stays at the watch's baseline. The token's login is kept in `spec.viewer_login`, bound to the external auth link, so a poll does not read `/user`. A watch is read once a minute, and its last read before the expiry runs at the expiry. A failed read retries in five minutes; a rate-limited read retries at the provider's `RetryAfter`, at least a minute; a read that GitHub answers 401 because the token is invalid or was revoked retries in an hour and logs that the owner must re-link the provider, since re-linking is the only fix and an earlier poll only spends requests. New activity sets `fired_at` and `fired_payload` (the message text) and pokes the waker, and the delivery sends the stored text. A fired watch is read on until its delivery, and each read replaces the text, so a chat that stays busy still gets the activity up to the last read. The final poll, after the wake-up's expiry, waits until the poller read through the expiry (`spec.polled_at`), for a fired watch too, and retries every 15 seconds for at most an hour after the expiry (`pullRequestFinalRetryWindow`). It reports only the activity up to the expiry.
- With `process_ids` (fork-chat-wakeups), the workspace agent reports when a watched process exits, and the chat wakes once for it with its exit code and the tail of its output. No delivery reads the agent. When the workspace stopped or was rebuilt, or its agent restarted, or the agent no longer knows the process when the tool registers the watch, the chat gets a lost-watch message instead.
- With `process_output_pattern`, the agent matches the new complete output lines of the watched process and reports the matching ones, at most once per cool-down per process and at most `process_output_max_events` times per process. A line is split at LF, and a CR immediately before the LF is dropped from the text the pattern sees, so CRLF output matches patterns with an end anchor such as `^READY$`; positions still count raw bytes, so a poll never reports or skips a line twice. The lines that the agent reported and no message delivered yet collect in the watch's `fired_payload`, so one message carries them all. An exit or a loss that fires while such a batch is held back, by a failed send, the cool-down or a busy chat, folds it into its message instead of dropping it, so the last message of the watch carries the lines. A folded batch is not a message of its own: it does not append the last-message text of the lines, and the final poll delivers it, since the lines were collected before the event that ends the watch, unless a late final poll cuts the exit or loss itself off. A message for lines also waits for the cool-down after the wake-up's last message (`last_run_at`), since a busy chat can hold a report for most of a cool-down: `ListDueChatWakeups` does not count such a fired watch as due, and the wake-up's run time is the end of the cool-down (`processLinesCooling`).

We call it **metadata**. The core state machine concerns itself with **execution state**. As a general guideline, a piece of data is execution state if the core state machine needs it to decide what the next state transition may be, or if it's directly modified by a state transition. For example, a queued message is part of the execution state because it impacts what the next action of the agent loop can be. If the agent loop finishes processing a user message and would otherwise stop, but there's a queued message, the agent loop will start processing the queued message instead. On the other hand, a chat's title does not impact the agent loop at all - it's just a label that helps the user identify the chat.

Each title has a source: `fallback` for a title derived from the first prompt or the default title of a chat created without one, `generated` for a title written by automatic title generation, and `user` for a title the caller supplied. A title write applies only when the current source ranks the same as or lower than the incoming one, in the order `fallback`, `generated`, `user`. Title writes set `title_updated_at` and do not change `updated_at`; clients order title events by `title_updated_at`.

File links are metadata, but they are written inside transitions: if a transition persists message content that references uploaded files (chat create, message send, queued send, or message edit), it records the file links in the same transaction. Two invariants are enforced when links are written. A file belongs to at most one chat: attaching a file that another chat already holds is refused in the same way as attaching a file that no longer exists. There is an upper bound on the number of files a chat holds, set by the `CODER_CHAT_MAX_ATTACHMENTS_PER_CHAT` deployment option (50 by default). The core state machine does not read deployment configuration: every caller that writes links passes the cap in, and a cap below 1 fails the write instead of selecting a default. When a message's files would push the chat over the cap, the chat's earliest-uploaded files are deleted to make room, and their links go with them. Files in the same message are never evicted by that message, so only a message that is on its own larger than the cap is rejected. Files created by tools during a run take the same path, so a tool's attachment can evict a user's upload and vice versa. Desktop recordings and their thumbnails are linked to the parent chat the same way, one file per transaction; with a cap of 1 the thumbnail is skipped so it cannot evict its own recording.

Eviction means that a persisted message may reference a file that no longer exists. That's expected: the UI shows the attachment as expired, and when the history is sent to the model, an evicted user upload is replaced with a short placeholder saying the content has expired, while evicted assistant and tool files are dropped. Editing a message that still references an evicted file is refused until the attachment is removed from the edit.

With the `fork-chat-stored-files` experiment, the upload `POST /api/v2/chats/files` also stores files that the model cannot read (`coderd/fork_chat_stored_files.go`): files of a type that is not a prompt input type, and files over 10 MiB. An admin sets their maximum size with `PUT /api/v2/chats/fork/config/stored-files`; the default is 50 MiB and the ceiling is 100 MiB. No column marks such a file. `chatfiles.IsStoredOnly` decides from the type and the size, and the fork query `GetChatFileInfo` returns both without the bytes. The file is always downloaded as an attachment. While the experiment is off, a message that refers to one is refused before its bytes are loaded. A server holds a whole upload in memory, so each server takes at most two uploads over 10 MiB at once and answers the next one with 503 and `Retry-After`.

The upload response carries `stored_file_size` for such a file, so the server alone decides what is stored. The composer (`site/src/pages/AgentsPage/utils/forkStoredFiles.ts`) uploads a file that the model cannot read into the running workspace, and without one into the chat. It checks a maximum over 10 MiB before the upload when it could read the setting and leaves a lower one to the server, waits and tries again after a 503, and keeps the size in the draft.

With the experiment on, a message takes such a file from the user who uploaded it. `forkStoredChatFilePart` sets `stored_file_size` on its file part, and a size that the client sends is ignored. Every later reader tells the part by that field and never loads the bytes. `forkModelParts` turns it into a text before the prompt collects file IDs, so the model, compaction and the debug data get the name, type, size and file ID, and the command that saves the file. Titles skip it. The name is JSON inside its quotes. The text depends only on the part and the experiment, which keeps the prompt cache. After the experiment is turned off, the text says that the file cannot be saved now.

`save_chat_file` (`fork_save_chat_file.go`) copies such a file into the workspace with `forkchatfiles.Reader` over the agent route of the direct upload, so the agent uses the same folder, adds `_2` to a name that is taken and keeps no partial file. It takes only a file ID, because the agent can move the file in the shell. After it has a connection, it checks that the workspace is still the one of the chat, that the chat owner may write to it (`forkAuthorizeWorkspaceUpload`, the SSH check of the direct upload) and may read the file, and that this chat or an ancestor links the file. A parent can so name a file ID in the prompt of a child, while another chat of the same owner cannot save the file. A replayed call saves a second copy and returns its path. A file belongs to one chat, so a message in a second chat that refers to it is refused, and a file that the attachment limit deleted gives an error that asks for a new upload.

Every download of a chat file over 10 MiB reads it in pieces of 4 MiB with `forkchatfiles.Reader`, so a download holds one piece in coderd and not the file. At most two piece queries run at once per server, because Postgres decompresses a compressed file up to the end of the piece for each query. The next query waits with the context of its request, and no reader keeps its place while a slow client takes the bytes. A file that is deleted during a download breaks the response off before its `Content-Length`.

Files uploaded into the chat's workspace through `POST /api/v2/chats/{chat}/workspace-files` get no file links, so they don't count toward the cap and are never evicted. Their bytes live in the workspace, not in coderd, and a message refers to one with a `workspace-file-reference` part that describes the file, including its path and the workspace it was uploaded to. A message can include a reference only if its path names a file in this chat's upload directory and its workspace is the one the chat is currently bound to. The model gets the description as text, never the bytes, and reads the file with its workspace tools. After the chat's workspace binding changes, existing references are shown to the model as no longer accessible.

Project instructions are optional context injected into all chats in a project. Stored in `chat_project_instructions`. Subagents have no `project_id`, so they use the root chat's project. A root chat can move into a project, between projects, or out of its project after it's created. The move is written inside the `SetProject` transition so that it happens only while no step of the chat runs.

Project skills are the project's enabled skills, which every chat in the project gets as a project skill source alongside personal, organization, and workspace skills. Each turn checks ChatProjectUsableBy once for the chat owner, and that one result gates both project instructions and skills, so a chat gets both or neither. Skills are then read as chatd, so role grants do not count. Subagents use the root chat's project. If loading fails, the turn continues without them.

Project templates are the limit and the default template that a project sets for the workspaces of its chats, behind the fork-project-templates experiment. `forkTemplatePolicy` reads them on every call of `list_templates` and `create_workspace`, with the templates as the chat owner sees them, so a changed setting or a lost permission applies at once. A `ForkTemplatePolicy` refuses a template outside the limit, uses the default when the call names no template, and asks for a reason for any other one. The two tools carry the policy themselves, so a call through `bash` cannot go around it. `spawn_agent` with `isolation: workspace` checks only the limit, because it copies the parent's template and the model does not choose one. A failed read refuses the call, and an owner who lost access to the project keeps its limit but sees none of its templates.

With the `fork-workspace-reuse` experiment, a root chat has `list_workspaces` (`fork_list_workspaces.go`), which lists the existing workspaces that the chat can use instead of a new one. A workspace is listed when it is in the chat's organization, the chat owner owns it or was given it, the owner may reach it over SSH, it is not dormant or being deleted, and its template allows agents, is readable by the owner and passes the project's `ForkTemplatePolicy`. `forkWorkspaceCandidates` holds these rules. All reads act as the chat owner. An administrator can read every workspace, so the read also names the owner and their shares in its filter, and the list of an administrator is not longer than the rules give. For a workspace that a rule refuses, the result says at most that the exact name in the query cannot be used, and never which rule refused it. A name that the owner neither owns nor was given counts as no match. One call reads at most 100 workspaces and shows at most 25, and `complete` is false when there are more. The tool is standalone, so a script cannot collect the list, and it runs on the server, so it needs no workspace and no shell. It changes nothing.

`request_workspace` (`fork_request_workspace.go`) asks the user for one of these workspaces. It takes the ID and `owner/name`, applies the same rules, and stores what the user approves: the workspace as the server read it, not text of the model. The request uses the `chat_descendant_questions` row of the root chat, so a chat has at most one, it survives a restart, and the next user message retires it. The call ends the turn. `POST /api/v2/chats/fork/{chat}/workspace-request/answer` takes the answer from the chat owner, `GET /api/v2/chats/fork/{chat}/workspace-request` returns the waiting request for the card in the chat, and `AnswerWorkspaceRequest` sends it as a user message. An approval checks, under the row lock of the chat, that the chat is idle, that this request is still pending, that the chat has no workspace, and that the workspace passes every rule with the same owner and name. It then binds the workspace in the transaction that inserts the message, so a failed check changes nothing and sends nothing. A second answer finds no pending request and gets a 409. `skipWorkspaceConfirmation` (`fork_workspace_reuse.go`) skips the question when the chat owner owns the workspace and chose that (`user_configs`), no administrator requires the question (`site_configs`), and every text part of the newest message that started or steered the turn has the origin `user`. A message without an origin does not count, so with `fork-versioned-parts` off every request asks. `attachWorkspace` then checks the rules again and binds the workspace under the row lock of the chat, and the turn selects it as `create_workspace` does. The result has the outcome `attached` instead of `waiting`. The turn-end check reads this field from the stored native result or from the journal row of the bash call, never from the output of a command, and the turn goes on. A call that runs again after a restart finds the workspace bound and returns the same outcome. A turn with both tools and no workspace gets `forkWorkspaceReuseNote` in its addendum: look for an existing workspace only when the user or the project instructions name one. The note is built on every turn and is never stored in the chat, so it follows the experiment.

If the distinction isn't completely clear to you at this point, don't worry. It should become clearer as you learn more about the core state machine.

## Execution states

A chat's execution state lets the chat worker and the HTTP endpoints decide what they can do with the chat. In total, there are 19 execution states. The states are decided by what's in the database:

- By whether a chat exists;
- By all the chat statuses on the `chats` table: `waiting`, `running`, `interrupting`, `requires_action`, `error`, and `paused`;
- By the `archived` marker on the `chats` table;
- By the queued messages in the `chat_queued_messages` table.

The shorthands in the table below use the convention that the first 1 or 2 letters indicate the status, then `1` or `0` indicate the presence or absence of queued messages, and a trailing `P` indicates that the queue head is blocked. The head is blocked while a pause condition holds for it. A `steer` message under edit counts as the head, because it holds the whole `steer` lane. The only pause condition is `editing_since`, set while the owner edits the row; at most one queued message per chat is under edit. A blocked head is not promoted: the turn that would promote it ends in `paused`, and the chat stays `paused` until the head's edit ends or the head is promoted or removed.

| Shorthand | Status | Queue | Archived | Meaning |
| --- | --- | --- | --- | --- |
| `N` | - | - | - | Chat does not exist |
| `W` | `waiting` | empty | `false` | There's no work to be done by the chat worker |
| `E0` | `error` | empty | `false` | The worker encountered an unrecoverable error while processing the chat. There's no more work to be done by the chat worker |
| `E1` | `error` | non-empty | `false` | The worker encountered an unrecoverable error while processing the chat, and there's currently no work to be done by the chat worker. There's a queued message that should be processed once the error is cleared |
| `E1P` | `error` | non-empty, head blocked | `false` | The worker encountered an unrecoverable error while processing the chat, and the queue head is under edit. There's no work to be done by the chat worker |
| `R0` | `running` | empty | `false` | Running state with no queued messages: a chat worker should be processing the chat |
| `R1` | `running` | non-empty | `false` | Running state with queued messages: a chat worker should be processing the chat, and there's a queued message that should be processed next |
| `R1P` | `running` | non-empty, head blocked | `false` | Running state with the queue head under edit: a chat worker should be processing the chat. When the turn finishes, the chat enters `paused` |
| `I0` | `interrupting` | empty | `false` | The chat was interrupted by the user, and the chat worker should commit any partial message that had been generated before the interruption |
| `I1` | `interrupting` | non-empty | `false` | The chat was interrupted by the user, and the chat worker should commit any partial message that had been generated before the interruption, and there's a queued message that should be processed next |
| `I1P` | `interrupting` | non-empty, head blocked | `false` | The chat was interrupted by the user, the chat worker should commit any partial message that had been generated before the interruption, and the queue head is under edit. When the interruption finishes, the chat enters `paused` |
| `A0` | `requires_action` | empty | `false` | The chat worker is waiting until the user submits tool results; this state is used only by the “dynamic tools” feature |
| `A1` | `requires_action` | non-empty | `false` | The chat worker is waiting until the user submits tool results, and there's a queued message that should be processed next; this state is used only by the “dynamic tools” feature |
| `A1P` | `requires_action` | non-empty, head blocked | `false` | The chat worker is waiting until the user submits tool results, and the queue head is under edit. Tool results or their cancellation continue the current turn and leave the head queued; this state is used only by the “dynamic tools” feature |
| `P` | `paused` | non-empty, head blocked | `false` | A turn finished while the queue head was under edit. There's no work to be done by the chat worker |
| `XW` | `waiting` | empty | `true` | The chat was archived while it was in the `waiting` state, it will go back to `waiting` once unarchived |
| `XE0` | `error` | empty | `true` | The chat was archived while it was in the `error` state, it will go back to `error` once unarchived |
| `XE1` | `error` | non-empty | `true` | The chat was archived while it was in the `error` state, it will go back to `error` once unarchived, and there's a queued message that should be processed once the error is cleared |
| `XE1P` | `error` | non-empty, head blocked | `true` | The chat was archived while it was in the `error` state with the queue head under edit; it will go back to `E1P` once unarchived |

If these states seem arbitrary and abstract at this point, that's expected. Each one of these states is needed by some runtime component of chatd for some specific use case, and their purpose will emerge as we discuss the implementation of the HTTP endpoints and the chat worker.

At a high-level, these states let us reason about what should be possible to happen with a chat at a given point in time. For example, a chat in the `R0` state can be picked up by a chat worker, an LLM message can be appended to its history. On the other hand, a chat in the `XW` state must be ignored by the chat worker, and most of the HTTP endpoints must refuse to interact with it. We'll define precisely what is possible in each state in the [Transitions](#transitions) section.

## Ownership states

A chat's ownership state lets the chat worker decide whether a chat can be acquired or not. It's decided by the `worker_id` field on the `chats` table. In total there are 2 ownership states.

| Shorthand | Worker ID | Meaning |
| --- | --- | --- |
| `U` | null | Unowned chat |
| `O` | not null | Owned chat |

## Transitions

Now that we've defined the states, we can define the transitions between them. In practice, **a transition is just a sequence of SQL queries that modify the database state in a transaction**. That transaction first takes a row lock on the chat to ensure that it's serialized with respect to other transactions that modify the chat. Multiple transitions can be executed atomically in a single transaction.

Remember!
> a transition is just a sequence of SQL queries that modify the database state in a transaction

We will not define the SQL queries that correspond to each transition - it'd take too much space and it's not central to the document's purpose. Instead, we focus on what each transition does to the database state, and how it affects the execution and ownership states.

Each transaction that applies one or more transitions advances the `snapshot_version` field on the `chats` table by 1 immediately after locking the chat row and before mutating any tables. This lets us version the chat's execution state. The chat worker and the stream loop rely on it to ensure they do not process outdated or out of order notifications.

Chat-message changes update `history_version` on the `chats` table and the `revision` fields on the `chat_messages` table automatically via Postgres triggers described in [Message revisions and history version](#message-revisions-and-history-version). `history_version` stores the latest `snapshot_version` in which chat message history changed. The chat runner and the stream loop rely on it to ensure they are fully aware of the chat's history changes. See [Event processing](#event-processing) for how the runner uses `history_version` differently from `snapshot_version`.

Queue changes update `queue_version` automatically via Postgres triggers described in [Queue version](#queue-version).

I don't recommend reading the rest of section thoroughly if this is your first time reading this document. It's an information dump that only makes sense once you pair it with a specific runtime component of chatd. Give it a cursory look, and treat it as a reference that you can return to later when you're analyzing how an HTTP endpoint or a chat worker implements a specific feature.

### Queued message lanes

Queued messages wait in two lanes. These rules apply to every transition that queues or delivers them:

1. `busy_behavior` names the lane, `steer` or `queue`. Inside a lane, `position` gives the order.
2. The whole `steer` lane goes first, in position order, then the `queue` lane. Every queue list shows this delivery order: the HTTP API, the `queue_update` stream event, and the `coder_get_chat_messages` MCP tool.
3. Queued messages go into history only at delivery points. Before each assistant LLM API call, the whole `steer` lane goes in, and never a `queue` message. At `FinishTurn` and `FinishInterruption`, the whole `steer` lane goes in; if it is empty, the first `queue` message goes in. Delivery stops at a message under edit: it and every message behind it wait, and a `steer` message under edit also holds the `steer` messages ahead of it. In an errored or paused chat with queued messages, each send or `SteerQueuedMessage` is a delivery point with the same rule; a `steer` send delivers the `steer` lane with the new message at its end. When one delivery inserts several messages, the chat takes the model and the reasoning effort of the last message that sets each (`InsertChatMessages`).
4. `SendMessage` and `SteerQueuedMessage` never interrupt. The fork's async `ask_user_question` answer rides the `steer` lane: the web UI sends it as a plain user message without a `busy_behavior`, so the endpoint's `steer` default delivers it before the chat's next model call instead of at the end of the turn. The user-facing side is described in `docs/coder-agents/index.md` under "Questions outside plan mode".

### Transitions used by the HTTP endpoints

- `Create(initialMessages, initialStatus)` creates a new chat, initializes `snapshot_version` to 1, inserts its initial history, and lands in `initialStatus`. The initial status defaults to `running`; a caller can request `waiting` instead to create an idle chat, which starts running with its first `SendMessage`. The inserted initial history sets `history_version` to 1. Since the queue has not changed, `queue_version` remains 0. This transition is a special case: since the chat does not exist at the time it's run, the chat row cannot be locked before the transition is applied.
- When `Create(initialMessages, initialStatus)` creates a child chat, it first locks the family's root chat row with `FOR SHARE` and fails if the root is archived, so a new child never joins an archived family.
  - Fork-nested-subagents replay safe spawns: a `spawn_agent` call creates its child with a deterministic SHA-1 ID derived from the call's tool call ID, selected before the user prompt hooks dispatch. If an unarchived chat with that ID already exists under the calling chat and is started, the call returns it and creates nothing, so a replayed tool batch (see the at least once note in [Generation goroutine](#generation-goroutine)) spawns each child once. A workspace child counts as started once its `chat_subagents` row has the workspace, which `startSubagentWorkspace` records in the transaction that sends the prompt. An archived child, or a workspace child that is not started (which the call archives), makes the call move on to the next ID, derived from the previous one. So does a worktree conflict on a spawn whose child does not exist, which means an earlier run created the worktree and stopped before its child was inserted. The call archives an unstarted child under the child's lock and keeps it when its workspace got recorded meanwhile. A run that still starts that child then finds it archived, sends no prompt and stops any workspace it bound, because discarding an already archived child still stops its workspace. A failed spawn whose child exists and is started afterwards, because another run of the same call won the insert, returns that child. A call tries at most four IDs. The insert of the child first takes a share lock on the root and the parent and refuses the child when the parent's `worker_id` or `runner_id` differs from the turn's, so a run that a takeover replaced creates no child while the new run replays the call.
  - Fork-nested-subagents depth tracking: with the experiment on, the spawn records the child's `chat_subagents` row (`depth` = parent depth + 1) in the same transaction as the chat insert (`createSubagentChatWithID`) and rechecks the maximum subagent depth there; the check before the transaction is advisory, this one is authoritative.
  - `chatd.chat_organization_subagent_limits` holds per-organization overrides (`max_depth`, `max_concurrent`, `max_concurrent_per_family`, `max_live_per_family`). A set `max_depth` only lowers the deployment maximum (`--chat-max-subagent-depth`, 2 by default, hard cap 16); a NULL column uses the deployment value. The capacity columns can also impose a limit where the deployment sets none.
  - The fork caps subagent concurrency three ways: the deployment (`--chat-max-concurrent-subagents`, lowered to the upstream subagent pool limit when that pool is smaller), the organization (`max_concurrent`), and the family (`max_concurrent_per_family`). The candidate and its ancestors never count against a chat's admission: a coordinator blocked in `wait_agent` holds a slot, so its own descendants must never wait for it. A held subagent stays `running` without a worker; single-chat reads derive `queued_for_capacity` from that state, and each `list_agents` entry reports `waiting_for_capacity`. One statement, `GetSubagentCapacityCounts`, counts the active subagents for a list of candidates, so admission, a single-chat read, the family sidebar and a `list_agents` call each read the organization limits once and run one count, whatever the number of children. Admission with a deployment or organization limit takes the deployment admission lock exclusively. With only the family limit, it takes a per-family capacity lock exclusively and then the deployment lock in shared mode, so admissions of different families run in parallel, an admission that waits for its family does not delay heartbeat renewal, and renewal still waits for an admission that counts. The capacity lock is not the per-family lock of the live subagent cap: spawns and resumes never change the active count, and an admission that waited for them while it held the shared deployment lock could deadlock with a resume and a lease takeover. A takeover of an expired lease always takes the deployment lock exclusively, because its lease recheck does.
  - With fork-nested-subagents on, `list_agents` also takes `chat_id` and `recursive`. `chat_id` lists the children of the caller or of one of its descendants, checked with `isSubagentDescendant`, so a chat never lists outside its own subtree. `recursive` lists every unarchived descendant reached through unarchived chats, at most 64 levels down. Either option reads the listed chat's subtree in one `GetDescendantChatsByRootIDs` statement. It follows `parent_chat_id` through unarchived chats only, so an archived chat hides its own subtree. These entries add `parent_chat_id`. A call with neither option runs the upstream tool unchanged.
  - The fork also caps live subagents per family (`--chat-max-live-subagents-per-family`, plus `max_live_per_family`), checked when a child spawns, when `message_agent` resumes a finished child, and when a wake-up resumes a finished child on its own. Each check runs in its own transaction under one per-family advisory lock (`pg_advisory_xact_lock` keyed by the family root). A `message_agent` resume waits at most 5 seconds for that lock, like admission, and then clears the timeout for the rest of the send. A workflow step child whose step is reported no longer counts as live, because the report wakes the workflow while the child still ends its turn, and a sequential workflow must be able to start its next step then. A user message after the report, such as a `message_agent` that resumes the child, makes it count again.
  - Fork-runaway-guard (`fork_creation_limits.go`) limits how many chats agents and automations create in a rolling hour: 100 per root chat and 200 per user in an organization. Subagents, workflow steps and the chats of automations count, archived ones too. A chat that a person starts and a spawn that failed do not. The `chats` rows are the record. The check runs in the transaction that inserts the chat, under an advisory lock per user and organization, so concurrent spawns cannot pass together. A transaction takes the root chat row first, then the family lock or the automation lock, then this lock. It never takes the capacity admission lock. A replay returns its existing child before the check. A refused `spawn_agent` call returns `creation_limit`, a workflow run ends as failed with the same text, and an automation run ends as refused. `coderd_chatd_creation_limited_total` counts the refusals. With the experiment off, no query and no lock runs.
  - The same experiment limits the workspaces that chats create (`fork_workspace_creation_limits.go`): 10 per root chat and 20 per user in an organization in a rolling hour. No existing row says which chat created a workspace, so `chatd.chat_workspace_creations` records each one in the transaction that creates the workspace and binds the chat. A creation that rolls back does not count. A workspace whose build fails later exists and counts. The transaction takes the creating chat's row first, then its own advisory lock per user and organization. An insert deletes the owner's rows that are older than a day. A child with `isolation: workspace` whose workspace is refused returns `creation_limit` from `spawn_agent`, and `create_workspace` returns the same text. Workspaces that a script creates through the API or the CLI are not limited.
  - The same experiment counts repeated tool calls (`fork_runaway.go`). In mode `observe`, the default, the model, the chat and the UI see nothing. Mode `pause` sends the model a hint and then starts the [safety pause](#safety-pause). After each load of the history, the generation loop counts the last 200 finished calls since the last message of a person, an automation or a wake-up. A command that is not among the last 50 calls is progress and starts the counts again. The rules are the same command with the same result (hint at 15, pause at 30), the same failure without its numbers (10 and 20, or 30 and 60 for calls of 20 s or more), and fast calls without a new command (50 and 100). `coderd_chatd_runaway_total` counts where a hint or a pause would come (`would_hint`, `would_pause`) or came (`hint`, `pause`), and `coderd_chatd_runaway_turn_max_repeats` has the highest count of each turn, also of a turn that a person stopped. `origin_known` is false without `fork-versioned-parts`, because then every user message starts the counts again. The runner keeps these calls in memory as small records, about 6 KB per chat. A new runner reads them again from the history and records nothing twice. The log has the chat, the rule, the count and the tool name, and never a command, a result or a hash.
  - `chatd.chat_organization_runaway_settings` (`fork_runaway_settings.go`) has the mode, the thresholds and the creation limits of an organization, and NULL uses the default. A stored threshold wins over a default one: when only the hint or only the pause of a rule is stored, the default of the other one moves so that the hint stays below the pause. The creation check reads the row in its transaction after the lock, and a failed read fails the creation. The detection reads it once at the start of each turn, and a failed read logs a warning and uses the defaults. Mode `off` stops only the detection. A later turn with the mode on counts the history again and records nothing twice. With the experiment off, nothing reads the row.
  - Fork-nested-subagents replay safe `message_agent`: each `message_agent` call that has a tool call ID records a row in `chatd.chat_subagent_messages` (`id` = the tool call ID, `organization_id` copied from the sender chat, `sender_chat_id`, `recipient_chat_id`, `created_at`) in the `SendMessage` transaction that delivers the message. A replayed call (see the at least once note in [Generation goroutine](#generation-goroutine)) finds its row by `id`, organization and sender, returns the recipient and does not deliver again. When two runs of one call both miss the row, because a takeover left the earlier run going, the second send fails on the row's primary key and rolls back, and that run looks up the row again and returns the recipient. Other sends through the same path, such as workflow steps, record nothing. The same transaction deletes the sender's rows that are 24 hours old or older, and the rows cascade on delete of either chat and of the organization.
  - With the `fork-family-messages` experiment on, a chat gets the `message_family_chat` tool. It sends a message to another chat with the same root through `SendMessage` with `steer` busy behavior, as `message_agent` does, so no turn is interrupted. A missing chat and a chat of another family return the same error, an archived recipient is refused, and a message that resumes a finished child counts against the family live subagent cap. Each message has a row in `chatd.chat_family_messages`: `id` (the tool call ID), `organization_id` (copied from the sender chat), `sender_chat_id`, `recipient_chat_id` and `created_at`. A tool call that is replayed after a worker restart finds its row by `id` and does not deliver again. When two overlapping runs of the same call race on the insert, the run that loses the unique key re-reads the row and reports the recipient that the winning run delivered to, instead of a failure the model would retry. Before the send, chatd counts the sender's rows of the last hour on the `(sender_chat_id, organization_id, created_at)` index, which also serves the cascade from a deleted  sender chat, and refuses the message when there are 60. In the `SendMessage` transaction, the send deletes the sender's rows that are one hour old or older and inserts the new row. The rows cascade on delete of either chat and of the organization.
  - The same experiment adds the `list_family_chats` tool. It lists the unarchived chats of the caller's family with `ListChatFamilyMembers`: the root, every chat whose `root_chat_id` is the root, and the root's children that have no `root_chat_id`, the root first and then by creation time. Each entry has the chat ID, title, status, parent chat ID and the chat's relation to the caller: `self`, `parent`, `root`, `child`, `sibling` or `other`, the first that matches. The list holds at most 100 chats and 12 KiB of entries, below the smallest tool result budget, and sets `truncated` when it leaves chats out.
  - The same experiment ends a `wait_agent` call early when a family message waits for the waiting chat. Steer messages reach the model only at a delivery point, such as the step before each model call, and `wait_agent` blocks inside one tool call, so without this a family message sent to a waiting coordinator stays queued until the wait ends, up to its timeout. `appendForkTools` wraps the upstream `wait_agent` tool last, so a family message also ends a fork-nested-subagents wait for a child's question. For a chat the caller may wait on, the wrapper subscribes to the waiting chat's state channel, which every queued send publishes on through the chat state machine, reads the queue once, then reads it again on each notification and on a 5 second fallback tick. When the steer lane holds a message that starts with the `message_family_chat` envelope (`<agent-message from_chat_id="`), it cancels the inner wait and returns the child's ID, title and status with `family_message_pending` set to true and a note that the wait ended before the child finished. A steer under edit holds the whole lane, so the wrapper keeps waiting while one exists. The wrapper never changes the queue: the next delivery point moves the message into history once, as for any steer, so no message is lost or delivered twice, and a `wait_agent` call replayed after a restart reads the queue again and returns at once if the message is still queued. A wait that completes while a message arrives keeps its own result, and the message follows it. An inner fork wrapper can still be reading more when the cancel lands, such as a child's pending question, and then reports an error instead of the child's result; when the child has finished, the wrapper therefore runs the wait again, bounded to 5 seconds, and returns that result. User steers and every other queued message leave the wait running. The check reads the message text, so a user message with a text part that begins with the envelope text also ends the wait; that only delivers the steer sooner. With the experiment off, or for a chat the caller may not wait on, the inner wait runs unchanged.
  - Fork-agent-definitions: `spawn_agent` resolves custom agent types from the chat's pinned subagent context resources after the built-in types, and records the custom type in the child's `chat_subagents` row.
  - Fork-agent-definitions spawn model: `spawn_agent` also takes an optional `model` string that conflicts with `model_config_id`, accepting a model slug, display name, alias, or effort suffix from `list_subagent_models`, plus `auto` (no override) and `inherit` (the parent chat's current model and effort). `fork_spawn_model.go` owns the wrapper and resolver; the result reaches `resolveExplicitSpawnOverrides` as a context override, so the existing model config ID path keeps validating and authorizing it. The precedence entry under Subagent model and effort resolution documents the full behavior.
  - Fork-agent-definitions stored tiers: `spawn_agent` also offers the chat owner's personal and organization definitions, read as the owner through dbauthz, and the project's definitions, read as chatd after the usable-project check. A name that several tiers define is only reachable by its tier-qualified alias (`personal/`, `org/`, `project/`, `workspace/`), as with skills.
  - With fork-agent-definitions on, the subagent tool results (`spawn_agent`, `wait_agent`, `message_agent`, `interrupt_agent`, `list_agents`) report each child's stored `chat_subagents` agent type instead of the type its chat mode implies.
  - Fork-agent-definitions tool policy: spawn stores the custom agent's `read_only`, `tools`, `disallowed_tools` and `mcp` policy on its `chat_subagents` row, and every child turn filters its tools and deferred MCP tools by that policy.
  - `ResolveRootAgent` resolves a new root chat's agent type from the built-in `general` and `explore`, then the owner's personal, organization and project definitions, with the same tier-qualified names as `spawn_agent`. Workspace definitions are refused for roots because a chat pins its workspace's definitions only after the workspace agent connects, which is after the chat is created.
  - `CreateChat` stores a depth 0 `chat_subagents` row for a root chat created as an agent type, and depth 0 keeps the root out of every subagent count. `CreateChat` refuses a root agent type for a child chat, because a child's depth 0 row would hide it from every subagent count.
  - A root chat's turns apply the tool policy on its depth 0 row like a child's. `CreateChat` drops the subagent orchestration guidance from the system prompt when the type cannot spawn, and the ACP guidance follows the filtered tools.
  - Fork-subagent-isolation worktree mode: `spawn_agent` with `isolation: worktree` creates a git worktree on a new branch (`agent/<slug>-<8 hex of the chat ID>`) through the parent's workspace agent before the child chat transaction, records `isolation`, `worktree_path` and `branch` on the child's `chat_subagents` row, and removes the worktree if the transaction fails.
  - Fork-subagent-isolation binding: a worktree child, and every shared descendant below it, gets a system message naming the worktree and branch. Its file tools resolve relative paths against the worktree, `execute` and the workspace context use it as the working directory, and a worktree grandchild branches from its parent's worktree.
  - The fork-subagent-isolation wait report: `wait_agent` on a worktree child adds its `isolation`, `branch` and `worktree_path`, and, once the child finishes, a `diff_summary` that chatd reads from the child's workspace agent with one bounded request (counters only: commits, files changed, insertions, deletions, uncommitted changes), or `diff_summary_error` when that request fails; a timed-out wait reports only the isolation fields.
  - Fork-subagent-isolation workspace mode: `spawn_agent` with `isolation: workspace` creates the child `waiting`, without its prompt and workspace, then runs `create_workspace` for it from the parent workspace's template (the template's active version) and latest build parameters. One transaction records `workspace_id` on the child's `chat_subagents` row and sends the prompt; if that fails, the child is archived and its workspace stopped.
  - Fork-spawn-failures (`fork_spawn_failures.go`): a failed `spawn_agent` call returns a JSON error with `code`, `error`, `retryable`, `next_step`, and `field` or `limit` where one applies. A site that knows the class wraps its error with `forkSpawnFailure`; any other error is an `internal_error`, whose real text goes only to the server log, as does the text of agent and provisioner errors. A long `error` is cut so that the JSON fits into the error message of the journal, which the chat reads. Only `capacity_exceeded`, `workspace_unavailable` and `internal_error` are retryable. A failed hook dispatch still fails the turn, and the Task tool keeps the text error.
  - The fork-subagent-isolation definition default: a custom agent definition's `isolation` front-matter is the isolation of a spawn that sets none; only `worktree` and `workspace` are adopted this way, and an explicit isolation, `shared` included, wins.
  - Fork-workflows step chats: a step child is created with a deterministic SHA-1 ID derived from the run ID and the step spec (spec key and occurrence), selected before the user prompt hooks dispatch so hook events correlate by the persisted chat ID. It carries the run ID in its labels (`coder_workflow_run`) and the `workflow_report` definition in its dynamic tools, and a resumed run reuses the existing child chat instead of spawning a duplicate.
  - Fork-workflows runs: `run_workflow` returns at once and the Starlark program continues in a chatd inflight goroutine; its `agent()` and `spawn()` built-ins create step children, and `wait()` blocks on them. A step that stops without a `workflow_report` call gets one reminder and then fails. `await_workflow` blocks until the run ends or its wait elapses; awaiters that see the run finish get the same result, and one that times out first gets a snapshot as of its timeout. The run notifies the parent only when no awaiter was waiting at the finish: the notice is queued when the parent is busy, and the next `await_workflow` deletes it, while an idle parent receives it directly and starts a new turn. The run registry is per-process memory, so a coderd restart loses a live run, and the model resumes it with `resume_run_id`, which recomputes the step IDs and reuses the finished step chats (the write-through journal in `workflow_runs` and `workflow_steps` carries the script, the steps and the result across the restart).
  - Fork-workflows step reports (`fork_workflow_signal.go`): a waiting step learns of its report from the `workflow_report` tool, not from the child chat's history. On the process that executes the run, the tool hands the value to the live run, which wakes the step's wait at once, even while the child's turn still runs, and then journals the step row. A report that comes in before the run added its step waits in the run's memory and applies when the step is added. On any other process the tool journals the report and publishes a `report` event on the owner's pubsub channel, and the owner reads the step row; the owner also reads the row when the child stops, in case the event was lost. While the run is `running`, the first report wins: a later call keeps the first value, on the owner and in the journal, and answers that nothing changed, because the script may already hold the first value. The journal decides which report is first: the step write of a running run does not replace a `reported` row, the owner wakes the wait only for a report whose write landed, and a write that lands nothing reads the row instead. A step that is about to fail reads its row first, so a report another process journaled wins even when its owner event lags. A report that lands in the small window after that read keeps the row `reported` while the live run fails the step. A report to an interrupted run lands in the journal, where the latest call wins, the way a resume reads the history. The wait reads the child's status, never its history, to send the reminder or fail the step; only a child in the error status reads its last message, for the reason. The history scan runs once per open step on a resume, including a step the resume adopts from a row another runner inserted, for a report that reached the history but not the journal (a crash between the two, or a report sent before this version), and journals what it finds. A scan that fails is read again when the child stops or fails, before the step is reminded or failed.
  - Fork-workflows run ownership: several chatd processes can share one database, as replicas or as the old and new process of a restart. A journaled run records its owner in `owner_id`, the chatd worker ID (coderd's per-process replica ID, new for every process), and the owner's last heartbeat in `heartbeat_at`. The owner renews the heartbeat of its live runs every 10 seconds, and of the runs a resume claims and still rehydrates or a journaled stop claims and still stops, and a running run whose heartbeat is older than 30 seconds belongs to a dead process. At startup and on every heartbeat tick, each process marks those stale runs `interrupted`; the partial index `workflow_runs_running_idx` on `heartbeat_at` of running rows keeps that sweep off a full scan. A new process therefore leaves the live runs of other processes alone. `Close` releases the runs this process still owns: after the script goroutines drain, it marks them `interrupted` at once, so the next process of a graceful restart resumes them without waiting out the stale window. After a crash nothing releases them, so they stay `running` until a heartbeat tick of another process sees them stale, up to about 40 seconds. A rule that treats every heartbeat older than the process start as dead was rejected: with live replicas it would interrupt runs another replica still executes. The heartbeat and the sweep compare times from each process's own clock, so clock skew between replicas shrinks or widens the stale window. The engine's journal writes of a run (status, phases, step inserts and updates, failing open steps, logs) carry the owner and only land while the row is `running` and owned by this process; a fenced write that lands nothing cancels the run as lost. A terminal write that fails keeps the row `running`: the heartbeat keeps renewing it and retries the write on every tick, and `Close` tries once more before it releases the runs, so no sweep reopens a run that already ended. Before the runner interrupts the child chats of open steps, and before a local stop, it renews the heartbeat of its run. When the journal cannot be read the cleanup retries the check every heartbeat interval and the run does not end until it can touch the children or knows it lost them, and a stop answers with an error. When another process took the run the stop goes to the new owner. Two resumes of one run on the same process reserve the run from the claim until the run is registered, so only one executes it; the reservation is per run, so resumes of other runs do not wait. A lost run ends without writing or notifying, and its awaiters read the journal, which the new owner writes. The `workflow_report` tool and the reuse mark of a resumed step write without the owner, so a report reaches the row whoever runs the step, and the tool tells the owner over its channel (see the step reports note above). A resume claims the run in one statement: an `interrupted` run, a `running` run of this process, or a `running` run with a stale heartbeat. When the claim finds a live owner elsewhere, or loses a race with another resume, `run_workflow` returns the run's journal snapshot instead of executing the script, so two resumes of one run cannot both execute it. A heartbeat that no longer matches a live run makes the owner read the row, and a row that another process owns or a sweep interrupted cancels the run. A stop on a process that does not own a live run publishes a stop event on the owner's pubsub channel (`fork_workflow_owner:<owner>`), and the owner stops the run as if the stop had come in locally; the sender reads the row every 250 ms for up to 5 seconds for the end. The journaled stop path, which writes `stopped` itself, serves only runs whose owner is gone: the stop claims such a run first, under the same per-run reservation as the resumes of this process, so a resume between its claim and its registration finishes first and the stop then stops the run it registered. A failed `stopped` write of that path fails the stop, since no registry retries it. An ended run whose terminal write never landed and whose row another process claimed leaves the registry, so `await_workflow` reads the journal of the new owner. Known gaps: `await_workflow` on a process that does not own the run returns the journal snapshot at once instead of waiting for the end, and a runner may send one step reminder before its next heartbeat notices that it lost the run. With fork-workflows off, no heartbeat tick runs, so only the startup sweep marks stale runs.
  - Fork-workflows live logs: the run keeps the lines its script `log()`s in memory and writes them through to the `logs` column of `workflow_runs`, so a mid-run run detail and a restart read the same tail. Each line is cut to 4 KiB on a rune boundary, and the run retains at most 50 lines or 64 KiB, whichever the burst overflows first: the cap loop drops the oldest lines, so the column and the result snapshot hold the same tail. A restart restores that tail, and the resumed script's replay of the already-printed lines is suppressed by a count (`logEchoLeft`, rehydrated as the journal sequence or the line count, whichever is larger): each replayed line spends one unit of the count and is dropped no matter what it says, so the replay prefix cannot duplicate or drop lines even when a capped baseline starts mid-stream. The failure lines a live run's stop and failed steps append are engine-generated, so they bypass that count; the replay of a journaled failed step re-emits its failure line through the same counted path, so the count holds there too. The write-through paces the script's lines to one journal write per 2 seconds: the first line of a burst starts a flush at once when the last attempt is older than the interval, otherwise it arms a timer, and exactly those two paced paths stamp their attempt (the failStep flush and the terminal flush of the end do not), so lines that land between the writes wait out the rest of the interval and a burst lands as one write. Every write takes a per-run write slot before it reads the lines and releases it after the write, so a stalled write of an older snapshot cannot replace newer lines, and the journal query on top ignores a payload older than the stored sequence. A flush that finds the slot taken arms a paced fallback that carries the lines once the holder is gone, and each re-arm paces to the interval, so a taken slot cannot spin. The end of the run cancels the timer, marks the flushes closed and writes the final burst itself (a stop also appends the failure lines of the steps it failed first), so a fallback cannot outlive the run or write a snapshot the terminal flush already carried.
  - Fork-workflows retention: dbpurge deletes completed, failed, stopped and interrupted rows of `workflow_runs` whose `updated_at` is older than 30 days on the database clock, at most 100 per tick, and their `workflow_steps` cascade. A running run is never deleted, since a live replica may still write it. Every write to a run's row stamps `updated_at`, and so does a step update (`UpdateWorkflowStep`), so a `workflow_report` that a recovered step child sends to an interrupted run restarts the 30 days. `resume_run_id` resumes an interrupted run only inside that window: once its row is gone, the call finds no journal row and starts a fresh run under that ID, which fails with `script is required` unless the call sends a script or a saved workflow `name` again. The step child chats of the old run are not purged, and a step ID derives from the run ID and the step spec, so a step of the fresh run whose spec matches an old step reuses that child and the report it already sent, as a resume inside the window would. While no fresh run under that ID is live, a late `workflow_report` from one of the old run's step children answers that the run is not in the journal.
  - <!-- TODO: workflow phases. The `phase()` built-in and the optional top-level `PHASES` list add journaled run state to this section and to the Fork-workflows runs note above. Document the display-order rule (declared names first in declared order, then undeclared names in first-reach order), the step tagging (a step carries the phase current when it started), the lock discipline (`phases` and `currentPhase` live under the run lock), and that a resume restores the phase state from the journal row. -->
- `SetArchived(archived)` sets or clears the archived marker for one chat.
- `SetProject(project)` sets or clears the project of one chat without changing its execution state. A move of a root chat applies it to the root and each descendant in one transaction, and fails without changing any chat if one of them isn't in `W`, `E0`, `E1`, `E1P` or `P`. Only the root's `project_id` changes; subagents go through `SetProject` only so that their execution state is checked too. As in a family archive, the root row is locked first, so a concurrent child creation either joins the move or waits for it. A move to the root's current project applies no transition.
- `SendMessage(m, busy_behavior)` inserts a user message directly when the chat is idle, or queues it when the chat is busy. `busy_behavior` names the lane and must be `queue` or `steer` (see [Queued message lanes](#queued-message-lanes)). Outside `E1`, a busy send stores `m` in its lane and keeps the status, except a `steer` send from `E1P` or `P`. From `E1`, `E1P`, and `P`, `busy_behavior=steer` inserts the queued `steer` messages and then `m` into history, and `queue` messages stay queued. From `E1`, `busy_behavior=queue` queues `m` as a `queue` message and promotes the next messages. A `queue` send never runs before a message under edit.
- `EditMessage(k, replacement)` clears queued messages, cancels or obsoletes active work, marks the truncated active-history suffix as deleted, inserts the replacement turn followed by any caller-provided suffix messages, and lands in `running`.
- `DeleteQueuedMessage(qid)` removes one queued message without changing the active history. From `P`, removing the head promotes the message behind it and reaches `running`, or reaches `waiting` when the head was the last queued message.
- `SteerQueuedMessage(qid)` moves a queued message to the end of the `steer` lane. A `steer` message keeps its place. Steering a message under edit ends its edit. From `E1`, `E1P`, and `P`, it closes open tool calls with synthetic cancellation results, delivers the whole `steer` lane into history, and reaches `running`. When another `steer` message under edit is the head, nothing is delivered and the chat keeps its state. From the other states it keeps the chat status, and the `steer` lane waits for the next delivery point.
- `EditQueuedMessage(qid, content?, editing?)` rewrites a queued message's content, begins or ends its edit, or both. Beginning an edit ends any other edit on the chat. From `P`, ending the head's edit promotes it and reaches `running`; beginning an edit on a different message is refused.
- `Interrupt(reason)` requests cancellation of an active generation or closes pending dynamic-tool action. It preserves queued backlog. When no worker owns a `running` or `interrupting` chat, nothing is generating, so the same transaction also applies `FinishInterruption`, passing synthetic cancellation results for any outstanding tool calls as the interrupted suffix. In `W`, `E0`, `E1`, `E1P`, and `P` no turn is active, and an owned `I0`, `I1`, or `I1P` chat is left for the chat worker to finish. In these states there is nothing to interrupt, so it succeeds and changes no execution state.
- `CompleteRequiresAction(results)` inserts submitted tool-result messages followed by any caller-provided suffix messages, clears `requires_action_deadline_at`, and lands in `running`. It preserves queued messages. The fork refuses it when the last assistant message has a client pending marker or row, and `ForkCompleteClientPending` answers that call instead.
- `RequestCompaction` records a manual compaction request on an idle or errored chat by setting `compaction_requested_at` and landing in `running` without inserting any message. It clears `last_error` per the leave-error rule, advances `history_version` to the transaction's new `snapshot_version`, and resets `generation_attempt`, so the compaction turn gets a full retry budget and message part episode keys that cannot collide with episodes retained from the previous turn. The chat worker picks the chat up like any other running chat and consumes the request. See [Manual compaction](#manual-compaction).
- `ClearContext(messages)` commits a manual context reset synchronously, without involving the chat worker. It inserts the caller-built compressed clear boundary triplet (a hidden model-only sentinel user row, plus visible synthetic `chat_cleared` tool-call and tool-result messages), clears `last_error` and any pending `compaction_requested_at`, leaves ownership untouched, and lands in `waiting`. No worker turn or model call follows; the message insert trigger advances `history_version` and resets `generation_attempt`. `E1` is rejected because no waiting-with-queue state exists and a synchronous clear has no turn after which the queue would drain.
- TODO(human): chat automation runs use `SendMessage(m, queue)` only from `W` and `E0`, under the chat row lock and then the automation advisory lock, and `Create(initialMessages, running)` for `new_chat` targets. The message, and a created chat, carry `automation_id`.

### Transitions used by the chat worker

- `Acquire(worker_id, runner_id)` locks the chat row, sets `chats.worker_id` and `chats.runner_id`, and inserts an initial heartbeat row for `(chat_id, runner_id)`.
- `Abandon` clears `worker_id` and `runner_id` on the chat row.
- `CommitStep(step)` inserts one durable message suffix while remaining `running`. A committed step may insert ordinary assistant/tool messages, and a compaction step may insert a compressed summary boundary plus visible compaction tool-call and tool-result messages, optionally followed by uncompressed model-only user rows replaying the pending-user segment (see [Manual compaction](#manual-compaction)).
- `EnterRequiresAction` records a pending-action episode by relying on the committed assistant tool-call messages as the durable call set, sets `requires_action_deadline_at`, which is a timestamp 5 minutes in the future, and lands in `requires_action`.
- `FinishInterruption(optionalPartialStep)` inserts one final interrupted assistant/tool suffix if present, or finalizes interruption without a suffix if none is available, clears the interrupting state, and reaches `waiting` when the queue is empty, `paused` when the queue head is blocked, or `running` after promoting every `steer` message, or the queue head if there are none, into history.
- `RecordGenerationAttempt` verifies the chat is still `running`, increments `generation_attempt`, and returns the updated chat snapshot.
- `DeliverSteerMessages` verifies the chat is still `running`, removes the `steer` messages from the queue, inserts them into history in queue order, and stays in `running`. `queue` messages stay queued.
- `RecordRetryState(payload)` verifies the chat is still `running`, stores the retry payload sent to clients as `retry_state`, and returns the updated chat snapshot.
- `FinishTurn` completes the current generation turn atomically. If the queue is empty, it reaches `waiting`. If the queue head is blocked, it reaches `paused` with the queue intact. Otherwise it removes every `steer` message, or the queue head if there are none, inserts them into history as a user turn, and reaches `running`.
- `FinishError(err)` parks the chat in `error` and persists `last_error = err`, replacing any previously stored error. It is allowed when an unarchived chat is waiting or running.
- `CancelRequiresAction(reason)` closes pending dynamic tool calls, or the fork client pending Bash call, with synthetic cancellation tool results, satisfies the pending-action projection, clears `requires_action_deadline_at`, and lands in `running`.
- `ReconcileInvalidState` reconciles a chat in an invalid state by setting it to a valid state. Defined in the [Invalid states](#invalid-states) section.

Every transition that promotes a queued message into history stores the queue row's ID in `chat_messages.queued_message_id`, and fails if deleting that queue row doesn't remove exactly one row. Other messages leave it NULL.

### Execution state transition diagram

Now comes maybe the densest part of this document. It's a diagram that shows all the possible transitions between all the execution states. Again, I don't recommend reading the diagram thoroughly at first. Take a quick look to get a sense of what it's about and treat is as a reference you can return to later. I recommend reading the diagram as text and not looking at the rendered visual. The text is clearer.

A transition between input state `A` and output state `B` is allowed only if it's listed in the diagram below (`A --> B: Transition Name`). If a transition is not allowed, the core state machine implementation must reject it.

```mermaid
stateDiagram-v2
    direction LR

    [*] --> N

    N --> R0: Create(running)
    N --> W: Create(waiting)

    W --> R0: SendMessage
    W --> R0: EditMessage
    W --> R0: RequestCompaction
    W --> W: ClearContext
    W --> W: Interrupt
    W --> E0: FinishError
    W --> XW: SetArchived(true)
    W --> W: SetProject

    E0 --> R0: SendMessage
    E0 --> E1: SendMessage / held by the safety pause
    E0 --> R0: EditMessage
    E0 --> R0: RequestCompaction
    E0 --> W: ClearContext
    E0 --> E0: Interrupt
    E0 --> XE0: SetArchived(true)
    E0 --> E0: SetProject

    E1 --> R1: SendMessage(queue)
    E1 --> E1: SendMessage / held by the safety pause
    E1 --> R0: SendMessage(steer) / promoted last queued
    E1 --> R1: SendMessage(steer) / queue still non-empty
    E1 --> R1P: SendMessage / new head under edit
    E1 --> R0: EditMessage
    E1 --> R1: RequestCompaction
    E1 --> E0: DeleteQueuedMessage / removed last queued
    E1 --> E1: DeleteQueuedMessage / queue still non-empty
    E1 --> E1P: DeleteQueuedMessage / new head under edit
    E1 --> R0: SteerQueuedMessage / promoted last queued
    E1 --> R1: SteerQueuedMessage / queue still non-empty
    E1 --> R1P: SteerQueuedMessage / new head under edit
    E1 --> E1: EditQueuedMessage / content edit or edit behind head
    E1 --> E1P: EditQueuedMessage / begin edit on head
    E1 --> E1: Interrupt
    E1 --> XE1: SetArchived(true)
    E1 --> E1: SetProject

    E1P --> E1P: SendMessage(queue)
    E1P --> R1P: SendMessage(steer)
    E1P --> E1P: SendMessage / held by the safety pause
    E1P --> E1P: SetProject
    E1P --> R0: EditMessage
    E1P --> R1P: RequestCompaction
    E1P --> E0: DeleteQueuedMessage / removed last queued
    E1P --> E1: DeleteQueuedMessage / new head ready
    E1P --> E1P: DeleteQueuedMessage / removed row behind head
    E1P --> R0: SteerQueuedMessage / promoted last queued
    E1P --> R1: SteerQueuedMessage / queue still non-empty
    E1P --> R1P: SteerQueuedMessage / steered row behind head
    E1P --> E1P: EditQueuedMessage / content edit
    E1P --> E1: EditQueuedMessage / end head edit or begin edit behind head
    E1P --> E1P: Interrupt
    E1P --> XE1P: SetArchived(true)

    R0 --> R0: RecordGenerationAttempt
    R0 --> R0: RecordRetryState
    R0 --> R0: CommitStep
    R0 --> A0: EnterRequiresAction
    R0 --> I0: Interrupt
    R0 --> R0: EditMessage
    R0 --> W: FinishTurn / queue empty
    R0 --> E0: FinishError
    R0 --> R1: SendMessage(queue)
    R0 --> R1: SendMessage(steer)
    R0 --> R0: DeliverSteerMessages

    R1 --> R1: RecordGenerationAttempt
    R1 --> R1: RecordRetryState
    R1 --> R1: CommitStep
    R1 --> A1: EnterRequiresAction
    R1 --> I1: Interrupt
    R1 --> R0: EditMessage
    R1 --> E1: FinishError
    R1 --> R1: SendMessage(queue)
    R1 --> R1: SendMessage(steer)
    R1 --> R0: DeliverSteerMessages / promoted last queued
    R1 --> R1: DeliverSteerMessages / queue still non-empty
    R1 --> R0: DeleteQueuedMessage / removed last queued
    R1 --> R1: DeleteQueuedMessage / queue still non-empty
    R1 --> R1P: DeleteQueuedMessage / new head under edit
    R1 --> R1: SteerQueuedMessage
    R1 --> R1: EditQueuedMessage / content edit or edit behind head
    R1 --> R1P: EditQueuedMessage / begin edit on head
    R1 --> R0: FinishTurn / promoted last queued
    R1 --> R1: FinishTurn / queue still non-empty after promoting
    R1 --> R1P: FinishTurn / new head under edit

    R1P --> R1P: RecordGenerationAttempt
    R1P --> R1P: RecordRetryState
    R1P --> R1P: CommitStep
    R1P --> A1P: EnterRequiresAction
    R1P --> I1P: Interrupt
    R1P --> R0: EditMessage
    R1P --> E1P: FinishError
    R1P --> R1P: SendMessage(queue)
    R1P --> R1: SendMessage(steer)
    R1P --> R0: DeleteQueuedMessage / removed last queued
    R1P --> R1: DeleteQueuedMessage / new head ready
    R1P --> R1P: DeleteQueuedMessage / removed row behind head
    R1P --> R1: SteerQueuedMessage
    R1P --> R1P: EditQueuedMessage / content edit
    R1P --> R1: EditQueuedMessage / end head edit or begin edit behind head
    R1P --> P: FinishTurn

    I0 --> I1: SendMessage
    I0 --> R0: EditMessage
    I0 --> I0: Interrupt
    I0 --> W: FinishInterruption

    I1 --> I1: SendMessage
    I1 --> R0: EditMessage
    I1 --> I0: DeleteQueuedMessage / removed last queued
    I1 --> I1: DeleteQueuedMessage / queue still non-empty
    I1 --> I1P: DeleteQueuedMessage / new head under edit
    I1 --> I1: SteerQueuedMessage
    I1 --> I1: EditQueuedMessage / content edit or edit behind head
    I1 --> I1P: EditQueuedMessage / begin edit on head
    I1 --> I1: Interrupt
    I1 --> R0: FinishInterruption / promoted last queued
    I1 --> R1: FinishInterruption / queue still non-empty after promoting
    I1 --> R1P: FinishInterruption / new head under edit

    I1P --> I1P: SendMessage(queue)
    I1P --> I1: SendMessage(steer)
    I1P --> R0: EditMessage
    I1P --> I0: DeleteQueuedMessage / removed last queued
    I1P --> I1: DeleteQueuedMessage / new head ready
    I1P --> I1P: DeleteQueuedMessage / removed row behind head
    I1P --> I1: SteerQueuedMessage
    I1P --> I1P: EditQueuedMessage / content edit
    I1P --> I1: EditQueuedMessage / end head edit or begin edit behind head
    I1P --> I1P: Interrupt
    I1P --> P: FinishInterruption

    A0 --> R0: CompleteRequiresAction
    A0 --> R0: Interrupt
    A0 --> R0: CancelRequiresAction
    A0 --> A1: SendMessage(queue)
    A0 --> A1: SendMessage(steer)
    A0 --> R0: EditMessage

    A1 --> R1: CompleteRequiresAction
    A1 --> R1: Interrupt
    A1 --> R1: CancelRequiresAction
    A1 --> A1: SendMessage(queue)
    A1 --> A1: SendMessage(steer)
    A1 --> R0: EditMessage
    A1 --> A0: DeleteQueuedMessage / removed last queued
    A1 --> A1: DeleteQueuedMessage / queue still non-empty
    A1 --> A1P: DeleteQueuedMessage / new head under edit
    A1 --> A1: SteerQueuedMessage
    A1 --> A1: EditQueuedMessage / content edit or edit behind head
    A1 --> A1P: EditQueuedMessage / begin edit on head

    A1P --> R1P: CompleteRequiresAction
    A1P --> R1P: Interrupt
    A1P --> R1P: CancelRequiresAction
    A1P --> A1P: SendMessage(queue)
    A1P --> A1: SendMessage(steer)
    A1P --> R0: EditMessage
    A1P --> A0: DeleteQueuedMessage / removed last queued
    A1P --> A1: DeleteQueuedMessage / new head ready
    A1P --> A1P: DeleteQueuedMessage / removed row behind head
    A1P --> A1: SteerQueuedMessage
    A1P --> A1P: EditQueuedMessage / content edit
    A1P --> A1: EditQueuedMessage / end head edit or begin edit behind head

    P --> P: SendMessage(queue)
    P --> R1P: SendMessage(steer)
    P --> P: SetProject
    P --> R0: EditMessage
    P --> W: DeleteQueuedMessage / removed last queued
    P --> R0: DeleteQueuedMessage / removed head, promoted last queued
    P --> R1: DeleteQueuedMessage / removed head, queue still non-empty after promoting next
    P --> P: DeleteQueuedMessage / removed row behind head
    P --> R0: SteerQueuedMessage / promoted last queued
    P --> R1: SteerQueuedMessage / queue still non-empty
    P --> R1P: SteerQueuedMessage / steered row behind head
    P --> P: EditQueuedMessage / content edit
    P --> R0: EditQueuedMessage / end head edit, promoted last queued
    P --> R1: EditQueuedMessage / end head edit, queue still non-empty
    P --> P: Interrupt

    XW --> W: SetArchived(false)
    XE0 --> E0: SetArchived(false)
    XE1 --> E1: SetArchived(false)
    XE1P --> E1P: SetArchived(false)

    [Invalid] --> E0: ReconcileInvalidState / no queued messages
    [Invalid] --> E1: ReconcileInvalidState / ready head
    [Invalid] --> E1P: ReconcileInvalidState / head under edit
```

### Ownership state transition diagram

The ownership state transition diagram is much simpler. It shows all the possible transitions between all the ownership states.

```mermaid
stateDiagram-v2
    direction LR

    [*] --> U

    U --> O: Acquire(worker_id, runner_id)
    O --> O: Acquire(worker_id, runner_id)
    O --> U: Abandon
```

Notice that the `Acquire` and `Abandon` transitions only affect ownership state, and not execution state. They are fully orthogonal to the execution state transitions and have separate diagrams. This means that the chat's execution state can change independently of its ownership state, and vice versa. An archived chat may be acquired by a chat worker, and the core state machine's data model does not prevent that. The actual implementation of the chat worker will ignore chats that are in execution states that don't need processing, but it's not a concern of the core state machine.

### Miscellaneous transition rules

- Any transition that's not `CompleteRequiresAction` which supports `A0`, `A1`, or `A1P` as input states, and lands in output states different from `A0`, `A1`, or `A1P`, must insert synthetic, cancellation tool-call results for pending dynamic tool calls to avoid corrupting the message history.
- Any transition that inserts a new user message into active history must answer outstanding tool calls in active history before inserting the user message. It may do this by inserting synthetic cancellation tool-call results.
- Any transition leaving `E0`, `E1`, or `E1P` (except `SetArchived(true)`) should clear the `last_error` field.

### Invalid states

Right after the refactor described in this document is complete, some chats may be in invalid states. For example, a chat may have `archived` set to `true` and status to `running`, which isn't allowed by the new state machine, or a chat may have status `paused` while its queue is empty or its queue head is not under edit. To get the chat out of an invalid state, the `ReconcileInvalidState` transition is used, which does the following:

1. Increment `snapshot_version` by 1.
2. Set `archived = false`.
3. Set `status = 'error'`.
4. Set `last_error` to an error message describing the chat was in an invalid state and a new message should be submitted or the message history should be edited to continue.
5. Set `requires_action_deadline_at = null`.
6. If the chat has pending dynamic tool calls, insert synthetic cancellation results for them.

This reaches `E0`, `E1`, or `E1P`, depending on whether it has queued messages and whether the queue head is under edit.

Users can reconcile a chat's state by calling the `POST /api/v2/chats/{chat}/reconcile-invalid` endpoint.

## Message revisions and history version

Each row in `chat_messages` has a `revision` column. It stores the `chats.snapshot_version` of the transition that last inserted or meaningfully updated that message row. `revision` is mutable, trigger-managed, and not unique. Multiple message rows can share the same revision when they are changed in the same transaction.

`chats.history_version` stores the latest `snapshot_version` in which chat message history changed. It starts at `0`, remains unchanged for non-history transitions, and is set to the current `snapshot_version` whenever a message is inserted or meaningfully updated. A newly created chat starts with `snapshot_version = 1`; because `Create` inserts initial history in that snapshot, the created chat's `history_version` becomes `1`. No-op message updates do not advance message `revision`, advance `history_version`, or reset `generation_attempt`. Whenever `history_version` changes, `generation_attempt` is reset to `0`; generation attempts are scoped to the current history version.

Message revision triggers depend on the transition invariant that `snapshot_version` is allocated immediately after the chat row is locked and before any message mutation happens. Runtime code must not assign `chat_messages.revision` directly, and every `chat_messages` insert or update must go through a state machine transition: the triggers advance `history_version` on any write, so an out-of-band write (even of a hidden or soft-deleted row) moves `history_version` without a matching `snapshot_version` bump and breaks the fence of an in-flight generation task.

A `BEFORE INSERT` trigger assigns the current chat `snapshot_version` to the inserted message row and records the same value as the chat's latest history version:

```sql
CREATE FUNCTION set_chat_message_revision()
RETURNS trigger AS $$
DECLARE
  chat_snapshot_version bigint;
BEGIN
  IF TG_OP = 'INSERT' AND NEW.revision IS NOT NULL THEN
    RAISE EXCEPTION 'chat_messages.revision must be assigned by trigger';
  END IF;

  IF TG_OP = 'UPDATE' THEN
    IF OLD.chat_id IS DISTINCT FROM NEW.chat_id THEN
      RAISE EXCEPTION 'chat_messages.chat_id is immutable';
    END IF;

    IF OLD.revision IS DISTINCT FROM NEW.revision THEN
      RAISE EXCEPTION 'chat_messages.revision must be assigned by trigger';
    END IF;

    IF OLD IS NOT DISTINCT FROM NEW THEN
      RETURN NEW;
    END IF;
  END IF;

  UPDATE chats
  SET
    history_version = snapshot_version,
    generation_attempt = 0
  WHERE id = NEW.chat_id
  RETURNING snapshot_version INTO chat_snapshot_version;

  IF chat_snapshot_version IS NULL THEN
    RAISE EXCEPTION 'chat % does not exist', NEW.chat_id;
  END IF;

  NEW.revision = chat_snapshot_version;
  RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trigger_set_chat_message_revision_on_insert
BEFORE INSERT ON chat_messages
FOR EACH ROW
EXECUTE FUNCTION set_chat_message_revision();
```

A `BEFORE UPDATE` trigger uses the same function for message row updates:

```sql
CREATE TRIGGER trigger_set_chat_message_revision_on_update
BEFORE UPDATE ON chat_messages
FOR EACH ROW
EXECUTE FUNCTION set_chat_message_revision();
```

## Queue version

`chats.queue_version` stores the latest `snapshot_version` in which the queue changed. It starts at `0`, remains unchanged for non-queue transitions, and is set to the current `snapshot_version` whenever a queued message is inserted, updated, reordered, or deleted. A newly created chat with no queued messages has `queue_version = 0`.

An `AFTER INSERT`, `AFTER UPDATE`, and `AFTER DELETE` trigger records that the queue changed:

```sql
CREATE FUNCTION bump_chat_queue_version_on_queued_message_change()
RETURNS trigger AS $$
DECLARE
  changed_chat_id uuid;
BEGIN
  IF TG_OP = 'DELETE' THEN
    changed_chat_id = OLD.chat_id;
  ELSE
    changed_chat_id = NEW.chat_id;
  END IF;

  UPDATE chats
  SET queue_version = snapshot_version
  WHERE id = changed_chat_id;

  IF TG_OP = 'DELETE' THEN
    RETURN OLD;
  END IF;
  RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trigger_bump_chat_queue_version_on_queued_message_insert
AFTER INSERT ON chat_queued_messages
FOR EACH ROW
EXECUTE FUNCTION bump_chat_queue_version_on_queued_message_change();

CREATE TRIGGER trigger_bump_chat_queue_version_on_queued_message_update
AFTER UPDATE OF content, model_config_id, position, created_by, editing_since
ON chat_queued_messages
FOR EACH ROW
EXECUTE FUNCTION bump_chat_queue_version_on_queued_message_change();

CREATE TRIGGER trigger_bump_chat_queue_version_on_queued_message_delete
AFTER DELETE ON chat_queued_messages
FOR EACH ROW
EXECUTE FUNCTION bump_chat_queue_version_on_queued_message_change();
```

## Retry state version

`chats.retry_state_version` stores the latest `snapshot_version` in which `retry_state` changed. It starts at `0`, remains unchanged for transitions that do not affect retry state, and is set to the current `snapshot_version` whenever `retry_state` changes. A newly created chat starts with `retry_state = null` and `retry_state_version = 0`.

Retry state is scoped to the current generation attempt. Whenever `generation_attempt` changes, `retry_state` is cleared automatically. If that clear changes the value of `retry_state`, `retry_state_version` is set to the current `snapshot_version`.

Retry state is also scoped to the running turn. `UpdateChatExecutionState` clears `retry_state` whenever it writes a status other than `running`, so transitions that leave `running` (for example `Interrupt`, `EnterRequiresAction`, and `FinishError`) drop a pending retry. The same trigger then sets `retry_state_version` to the current `snapshot_version`.

A single `BEFORE UPDATE` trigger handles both clearing `retry_state` on generation-attempt changes and bumping `retry_state_version` on retry-state changes. The trigger mutates `NEW` directly and does not run an `UPDATE chats ...` statement, so it does not recursively trigger itself:

```sql
CREATE FUNCTION sync_chat_retry_state()
RETURNS trigger AS $$
BEGIN
  IF OLD.retry_state_version IS DISTINCT FROM NEW.retry_state_version THEN
    RAISE EXCEPTION 'chats.retry_state_version must be assigned by trigger';
  END IF;

  IF NEW.generation_attempt IS DISTINCT FROM OLD.generation_attempt THEN
    NEW.retry_state = NULL;
  END IF;

  IF NEW.retry_state IS DISTINCT FROM OLD.retry_state THEN
    NEW.retry_state_version = NEW.snapshot_version;
  END IF;

  RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trigger_sync_chat_retry_state
BEFORE UPDATE OF retry_state, retry_state_version, generation_attempt
ON chats
FOR EACH ROW
EXECUTE FUNCTION sync_chat_retry_state();
```

## HTTP endpoints

This section maps the public endpoints that mutate chat state to the transitions they use.

Chat routes are registered by `registerChatAPIRoutes` and mounted under `/api/v2`. The routes that were not promoted are registered by `registerExperimentalChatRoutes` and answer only on `/api/experimental`: `GET /chats/{chat}/stream/desktop` and `GET /chats/{chat}/debug/runs` with `GET /chats/{chat}/debug/runs/{debugRun}`. The `/api/v2` mount reserves `/chats/model-configs` so it returns 404 instead of matching the `{chat}` wildcard and failing UUID parsing.

Fork-only chat routes are registered by `registerForkChatRoutes` and mounted under `/api/v2/chats/fork`. The mount reserves that segment even when no fork route is registered: it answers `httpapi.RouteNotFound` instead of matching the `{chat}` wildcard and failing UUID parsing. Each route group is gated by `httpmw.RequireExperiment` for its fork experiment, and covers chat todos, the family tree, descendant and secret questions, wake-ups and their controls, organization subagent limits and wake-up caps, agent definitions, plugin packs and their enablement, pinned skills, and workflow runs with a stop route.

With fork-chat-recall on, the mount also serves `/organizations/{organization}/recall`, the setting of the [chat recall index](#chat-recall-index).

With fork-dashboard-guide on, the mount also serves `POST /organizations/{organization}/dashboard-guide/ask`. Every request checks that the caller is a member of the organization and may create a chat there. `Server.AnswerDashboardGuide` then answers the how-to question with one quickgen call: the model comes from `resolveQuickgenModel`, which reads model configs with the caller's ACLs, as title generation does. The call uses a chat struct that is never stored, and it binds no workspace, runs no tool and changes no chat state, so it uses no transition. Only the question reaches the model, marked as data. The answer may name a guide only from `codersdk.ForkDashboardGuideIDs`, and any other `guide_id` is dropped.

With fork-workflows on, the mount also serves saved workflows, stored in `chatd.saved_workflows`. `/organizations/{organization}/members/{user}/workflows` lists, creates, reads, updates and deletes a member's personal workflows by name. A saved workflow has a name (lowercase dash-separated words, at most 128 bytes), a description (at most 4096 bytes, without NUL, invalid UTF-8, control or Unicode format characters such as bidi overrides and zero-width spaces, except line breaks and tabs, the rule a phase name follows with that exception, since both reach the model through `list_workflows`), a Starlark script that must compile and define `main(args)`, an optional args schema with an object top level (at most 12 KiB in compact form and nested at most 64 levels, so one `list_workflows` result holds it), and up to 32 declared phases. dbauthz checks a personal row like a personal skill of its owner in that organization, so another member can neither read nor change it. A trigger caps each member at 100 personal workflows per organization, and the routes answer 400 for a field over its limit, a field holding a NUL character, a description holding a control or Unicode format (Cf) character other than a line break or tab, or a phase name holding a control or Unicode format (Cf) character, and 409 for a duplicate name or a full cap. `/organizations/{organization}/workflows` serves organization workflows with the same routes. dbauthz checks an organization row like an organization skill with the row's `group_acl` and `user_acl`: org admins create, change and delete them, and a new one is shared with the Everyone group, so every member can read it. `/{workflow}/acl`, `/{workflow}/acl/available` and a `PATCH` of `/{workflow}/acl` read the grants, list users who can be granted, and change the grants; they need the share action, and a reader without it gets 404. A member who cannot read a workflow gets 404 from every route of it, and a reader who cannot change it gets 403. The trigger caps organization workflows at 100 per organization, and a personal workflow and an organization workflow can have the same name. A `POST` of `/organizations/{organization}/members/{user}/workflows/{workflow}/share` moves a personal workflow to the organization in one statement: it deletes the personal row and inserts an organization row with the same name, description, script, args schema and phases, created by the owner, whose `user_acl` grants the owner read, update and delete and whose `group_acl` grants the Everyone group read. Only the owner can share: any other caller, a site owner or an admin who may delete the row included, gets 403 before any row is read, so the route neither reveals whether the workflow exists nor publishes it under the owner's name. The owner also needs delete and read on the personal row. The route answers 201 with the organization workflow, 404 when the member has no personal workflow of that name, and 409 when the organization already has a workflow of that name or is full, which keeps the personal row. The optional `expect_id` query parameter answers 409 when the personal row has another ID. The owner then edits and deletes the workflow through the organization routes, and an admin who removes the owner's grant revokes that.

The saved workflow PATCH and DELETE routes take an optional expect_id query
parameter for a conditional write: the request writes only when the stored
workflow still has that id. A stored id that differs answers 409 when the
stored workflow exists and the caller may write it, so a stale writer cannot
overwrite a replacement under the same name; a workflow deleted before the
write, or a row or replacement the caller may not see, answers the plain
not-found 404 instead of a conflict. A caller who reads the row but may not
write it gets 403. An explicit but invalid
expect_id, including an empty one, is a 400, and so is a query string that
does not parse, so a client can never silently drop its concurrency guard.
The conditional check lives in the authorized write query for the member PATCH
and organization DELETE routes, so there a caller whose read scope cannot see
the row still gets its write: a mismatch answers 409 when the caller may write
the row, 403 when the caller reads it but may not write it, and 404 when the
row is hidden from the caller, never a conflict that reveals a hidden
replacement. The organization PATCH route reads the row first, so a caller who
cannot read it gets a 404 before the conditional write runs.

The `fork-html-attachments` route `GET /api/v2/chats/fork/files/{file}/html` is registered by `registerForkChatRoutes` outside that mount, so its sandbox headers run before authentication, the files rate limit, and the experiment check, and cover every response. It serves a stored `.html` or `.htm` chat file as `text/html` with `Content-Security-Policy: sandbox allow-scripts; default-src 'none'`, `nosniff`, and `no-referrer`.

### Organization-scoped model discovery

Clients discover models through `GET /api/v2/organizations/{organization}/chats/models`. The handler requires either full API token scope or chat model configuration read scope, then queries only configs in the requested organization that pass the caller's RBAC filter.

Provider configuration remains deployment-scoped and belongs to AI Gateway. The handler reads provider summaries, a database view that leaves out each provider's base URL, keys, and settings, under an identity that holds only `ai_provider:read`. The response projects providers to redacted descriptors rather than exposing credentials, endpoints, or custom headers. It evaluates availability for the caller from deployment credentials and user-provided keys, and returns the readable model configs, provider availability, and unsupported provider types.

### Model configuration write serialization

Model configuration writes are serialized per organization by `inChatModelConfigWriteTx`. The helper opens a `ReadCommitted` transaction and takes a Postgres advisory lock keyed by the organization ID before re-reading or changing model configs. `ReadCommitted` is required so reads after acquiring the lock observe writes committed by the previous lock holder.

The write paths maintain exactly one default whenever an organization has at least one live model config. The partial unique index permits at most one default per organization, while the locked write logic self-promotes the first config, unsets an old default before replacing it, and elects a replacement when the current default is demoted or deleted. Election prefers an enabled config whose provider is enabled, then falls back to another live config. If the only config is explicitly demoted, it is promoted again to preserve the invariant.

`createOrganizationAIModel` in `enterprise/coderd/aimodels.go` takes the same lock through `WithChatModelConfigWriteLock`. It creates the AI Governance model, its price and its Coder Agents configurations in one transaction, and inserts each configuration through `CreateChatModelConfigInTx`, so the single default holds across all of them.

### `POST /api/v2/chats`

This endpoint uses `Create(initialMessages, initialStatus)`:

- `N -> Create(initialMessages, running) -> R0` if `content` is non-empty
- `N -> Create(initialMessages, waiting) -> W` if `content` is empty

With empty `content`, the chat starts idle with only system messages. This lets a client get the chat ID before the first turn, for example to upload files into the chat's workspace, and then start generation with its first `POST /api/v2/chats/{chat}/messages`.

No other input states are supported.

If the request sets `title`, the chat is created with a `user` title and automatic title generation does not run. Otherwise the chat is created with a `fallback` title derived from the prompt, after any `UserPromptSubmit` override, and automatic title generation starts; the response does not wait for the title model call. With an empty `content` array the `fallback` title is `New Chat`, and both steps happen at the first `POST /api/v2/chats/{chat}/messages` instead.

`CreateOptions.ACPLaunch` (`fork_acp_launch.go`, #614) makes an ACP agent the first action of the chat. The request sets it with `acp_launch`, behind the `fork-acp-launch` experiment. Before the insert, `PrepareACPLaunch` (`fork_acp_launch_preflight.go`) reads the workspace and the harnesses that its agent reported, as the chat owner, and refuses a launch that cannot work now. It dials nothing. It binds the chat to the agent it checked, so the chat pins those harnesses when it is created. `CreateChat` then inserts one more message in the same transaction, behind the user message: an assistant message with a server-made `bash` call of `acp_spawn_agent`. Its prompt is the text of the user message after the `UserPromptSubmit` hook, 32 KiB at most, and a `/loop` command in it is not read. The generation goroutine runs the call like any call without a result, before a model step, so it recovers as every `acp_spawn_agent` call through `bash` does: the call journal and the workspace agent know it by its ID, and one session starts. The workspace agent keeps its record in memory, so when it restarts too before the result is stored, a second session starts. The hooks see `acp_spawn_agent` and no `bash` call. When the call has its result, `forkACPLaunchDecision` finishes the turn without a model step, or finishes it with an error when the launch failed. The transcript keeps the call and its result. In a prompt, `forkACPCallText` in `chatprompt` makes both text of the user role with the origin `external`, because some providers refuse a tool call without the reasoning that made it. It finds the call by the prefix of its ID, which no request can set.

With `ACPLaunch.WaitForResult` (`fork_acp_wait.go`), the ID of the launch call records that the turn waits. Once the launch has its session, the next step starts with `syncACPWait` in `syncForkContext`: it commits a second server-made `bash` call, `acp_wait_agent` with a limit of 30 minutes, under the generation fence. It takes the directory from the journal when a hook rewrote the input of the launch. When the journal does not hold that input, the turn ends with an error instead of a wait on another directory. The generation goroutine runs the wait, and a server that stops during it runs it again. Then the turn goes on as usual: the model answers from the result, also when the agent failed or the time ran out. A stop during the wait ends the turn and leaves the ACP agent running.

### `PATCH /api/v2/chats/{chat}`

When archiving or unarchiving a root chat, the operation applies `SetArchived(archived)` to the root and all descendants atomically. If any chat in the family cannot apply the requested archived-state transition, the whole operation fails without changing any chat. Unarchiving an individual child chat remains guarded: it must fail while its parent is archived

The family update locks the root chat row first, and creating a child chat takes a shared lock on the same row. A concurrent child creation therefore either commits first and is included in the family update, or waits for it and fails if the root is now archived.

With fork-nested-subagents on, the family archive takes its locks in an order that cannot deadlock with a member's own transition: the root row is locked `FOR NO KEY UPDATE`, which does not conflict with the `FOR KEY SHARE` locks that a member transition's foreign-key checks take on the parent and the root, and each descendant is locked leaves first, after the root. Upstream's `FOR UPDATE` lock on the root can deadlock against a member transition, so the fork replaces it when the experiment is on.

With fork-nested-subagents on, the `archive_agent` tool archives one direct child of the calling chat and that child's descendants, a subtree archive. It interrupts the child, which cascades to its descendants, and waits up to 30 seconds for the subtree to settle, as a family archive does. One transaction then locks the root `FOR NO KEY UPDATE`, locks the child's descendants leaves first and then the child, and applies `SetArchived(true)` to each member that is not archived yet. A member that cannot apply it fails the whole subtree archive. The root and the child's siblings stay unarchived, so a later family archive skips the archived members, and a family unarchive unarchives them with the rest of the family. While the root stays unarchived, nothing unarchives them, because the chat API changes archive state only on a root chat and refuses a root that already has the requested value. Archived members leave `list_agents` and the family live subagent count.

Fork-subagent-isolation archive cleanup: after the family archive commits, a background task asks each worktree subagent's workspace agent to remove its worktree and branch, and posts a user-visible system notice on the root, through chatstate `ForkAppendNotice` (which changes no execution state), listing each worktree it kept and why: the agent was unreachable, the agent is older than the server and cannot remove worktrees, or the removal failed. The same task then stops the workspace of each workspace subagent as the chat owner with the `stop_workspace` tool, which waits for an active build to finish and does nothing when the workspace is already stopped. It skips a subagent whose chat is now bound to another workspace. Unarchiving the family does not start the workspace again.
Before each worktree removal or workspace stop, cleanup reads the chat's archived state again and skips an unarchived chat without listing it. A read error keeps the resource and is logged. A concurrent unarchive can still happen after the check and before the agent call.

A subtree archive runs the same worktree removal before `archive_agent` returns and reports the kept worktrees in the tool result instead of a notice, then stops the workspaces in the background. A later family archive tries the kept worktrees again, and a worktree that is already gone counts as removed.

With fork-chat-wakeups on, a family archive cancels the active and paused wake-ups of every member (reason `archived`) in the archive transaction, and a subtree archive does the same for the members it archives. Unarchiving does not resume them.

For `archived` updates, the supported input and output states are:

- `W -> SetArchived(true) -> XW`
- `E0 -> SetArchived(true) -> XE0`
- `E1 -> SetArchived(true) -> XE1`
- `E1P -> SetArchived(true) -> XE1P`
- `XW -> SetArchived(false) -> W`
- `XE0 -> SetArchived(false) -> E0`
- `XE1 -> SetArchived(false) -> E1`
- `XE1P -> SetArchived(false) -> E1P`

If the request changes neither `archived` nor `project_id`, this endpoint doesn't emit any state transitions.

Other execution-state classes are not supported for archive/unarchive. Archiving is refused while the chat or a member of its family is `paused`.

Setting `project_id` on a root chat moves it into that project, and the nil UUID moves it out of its project. The move applies `SetProject(project)` to the root and all descendants atomically, with the same root-first lock as an archive. It's the request's last write, so a refused move keeps the request's other changes. The supported input and output states are:

- `W -> SetProject(project) -> W`
- `E0 -> SetProject(project) -> E0`
- `E1 -> SetProject(project) -> E1`
- `E1P -> SetProject(project) -> E1P`
- `P -> SetProject(project) -> P`

A move to the chat's current project succeeds without a transition, even while the chat runs. Child chats and archived chats can't be moved, and neither can a chat that the same request archives.

Setting `title` writes a `user` title. The write happens even when the text is unchanged, unless the title is already a `user` title.

### `POST /api/v2/chats/{chat}/messages`

`busy_behavior` must be `steer` or `queue`. If the request omits it, the endpoint uses `steer`. The endpoint rejects `busy_behavior=interrupt` with a 400 error.

With fork-chat-wakeups on, a message whose single part is a text part starting with the `/loop` command, `/loop [interval] <prompt>`, stores only the prompt and creates an interval wake-up (source `loop`) in the same transaction, so a refused send creates none; a message with any other part is stored verbatim and creates no wake-up. The interval defaults to 10 minutes and is bounded to 1 minute through 30 days; an invalid command answers HTTP 400 (`Invalid /loop command.`) and stores nothing. A chat holds at most 10 active or paused wake-ups. A paused wake-up past its expiry can never run again, so it holds no slot. The limit error names each wake-up that holds a slot, with its kind, status and reason, next run and expiry, so the caller knows which one to cancel.

For `busy_behavior=queue`, `SendMessage(m, queue)` supports:

- `W -> SendMessage(m, queue) -> R0`
- `E0 -> SendMessage(m, queue) -> R0` (or `E1` when the [safety pause](#safety-pause) holds `m`)
- `E1 -> SendMessage(m, queue) -> R1` (or `R1P` when the message behind the promoted head is under edit): this appends `m` to the end of the queue, promotes every `steer` message, or the current queue head if there are none, and clears the error. The scenario where this happens is:
  - the user queued some messages
  - the chat ran into an error and stopped, for example because of an unretriable problem with the LLM provider
  - the user then sends a new message, but there is a non-empty queue. As defined here, the UX will be “add the new message to the end of the queue and promote every `steer` message, or the queue head if there are none.” With `busy_behavior=steer`, the default, the endpoint instead adds the new message to the chat immediately and starts running it, after the queued `steer` messages.
- `E1P -> SendMessage(m, queue) -> E1P`
- `R0 -> SendMessage(m, queue) -> R1`
- `R1 -> SendMessage(m, queue) -> R1`
- `R1P -> SendMessage(m, queue) -> R1P`
- `I0 -> SendMessage(m, queue) -> I1`
- `I1 -> SendMessage(m, queue) -> I1`
- `I1P -> SendMessage(m, queue) -> I1P`
- `A0 -> SendMessage(m, queue) -> A1`
- `A1 -> SendMessage(m, queue) -> A1`
- `A1P -> SendMessage(m, queue) -> A1P`
- `P -> SendMessage(m, queue) -> P`

For `busy_behavior=steer`, `SendMessage(m, steer)` supports the same input states as `queue`, with the same output states except from `E1`, `E1P`, `R1P`, `I1P`, `A1P`, and `P`. From `E1`, it inserts the queued `steer` messages and then `m` into history, keeps `queue` messages queued, and clears the error: `E1 -> SendMessage(m, steer) -> R0` if no queued messages remain, or `R1` if `queue` messages remain (or `R1P` when the first of them is under edit). `E1P` and `P` take the same path and reach `R1P`. From the busy states, it stores `m` in the `steer` lane. From `R1P`, `I1P`, and `A1P`, `m` becomes the queue head, so the chat lands in `R1`, `I1`, and `A1`. When the message under edit is a `steer` message, `m` waits behind it, and the chat keeps its state.

In the [safety pause](#safety-pause), a message that the user did not send is held: with either `busy_behavior`, it goes into its lane, nothing is promoted and `last_error` stays, so `E0` becomes `E1`, and `E1` and `E1P` stay.

Other input states are not supported.

### `PATCH /api/v2/chats/{chat}/messages/{message}`

Skill invocations with an unknown `skill_source` or an unavailable skill become plain `/name` text. Creating a chat or sending a new message with either returns `400`.

This endpoint uses `EditMessage(k, replacement)`:

- `W -> EditMessage(k, replacement) -> R0`
- `E0 -> EditMessage(k, replacement) -> R0`
- `E1 -> EditMessage(k, replacement) -> R0`
- `E1P -> EditMessage(k, replacement) -> R0`
- `R0 -> EditMessage(k, replacement) -> R0`
- `R1 -> EditMessage(k, replacement) -> R0`
- `R1P -> EditMessage(k, replacement) -> R0`
- `I0 -> EditMessage(k, replacement) -> R0`
- `I1 -> EditMessage(k, replacement) -> R0`
- `I1P -> EditMessage(k, replacement) -> R0`
- `A0 -> EditMessage(k, replacement) -> R0`
- `A1 -> EditMessage(k, replacement) -> R0`
- `A1P -> EditMessage(k, replacement) -> R0`
- `P -> EditMessage(k, replacement) -> R0`

`EditMessage` clears queued messages, cancels or obsoletes active work without preserving partial output, clears pending dynamic-tool action if present, marks the truncated active-history suffix as deleted, inserts the replacement turn, and lands in `running`.

Other input states are not supported.

### `DELETE /api/v2/chats/{chat}/queue/{queuedMessage}`

This endpoint uses `DeleteQueuedMessage(qid)`:

- `E1 -> DeleteQueuedMessage(qid) -> E0` if removing the last queued message
- `E1 -> DeleteQueuedMessage(qid) -> E1` if the queue remains non-empty
- `E1 -> DeleteQueuedMessage(qid) -> E1P` if the message behind the removed head is under edit
- `E1P -> DeleteQueuedMessage(qid) -> E0 | E1 | E1P`: `E0` if removing the last queued message, `E1` if removing the head, `E1P` if removing a message behind the head
- `R1 -> DeleteQueuedMessage(qid) -> R0` if removing the last queued message
- `R1 -> DeleteQueuedMessage(qid) -> R1` if the queue remains non-empty
- `R1 -> DeleteQueuedMessage(qid) -> R1P` if the message behind the removed head is under edit
- `R1P -> DeleteQueuedMessage(qid) -> R0 | R1 | R1P`: `R0` if removing the last queued message, `R1` if removing the head, `R1P` if removing a message behind the head
- `I1 -> DeleteQueuedMessage(qid) -> I0` if removing the last queued message
- `I1 -> DeleteQueuedMessage(qid) -> I1` if the queue remains non-empty
- `I1 -> DeleteQueuedMessage(qid) -> I1P` if the message behind the removed head is under edit
- `I1P -> DeleteQueuedMessage(qid) -> I0 | I1 | I1P`: `I0` if removing the last queued message, `I1` if removing the head, `I1P` if removing a message behind the head
- `A1 -> DeleteQueuedMessage(qid) -> A0` if removing the last queued message
- `A1 -> DeleteQueuedMessage(qid) -> A1` if the queue remains non-empty
- `A1 -> DeleteQueuedMessage(qid) -> A1P` if the message behind the removed head is under edit
- `A1P -> DeleteQueuedMessage(qid) -> A0 | A1 | A1P`: `A0` if removing the last queued message, `A1` if removing the head, `A1P` if removing a message behind the head
- `P -> DeleteQueuedMessage(qid) -> W` if removing the last queued message
- `P -> DeleteQueuedMessage(qid) -> R0 | R1` if removing the head: the message behind it is promoted into history, and the queue is then empty (`R0`) or not (`R1`)
- `P -> DeleteQueuedMessage(qid) -> P` if removing a message behind the head

The endpoint is owner-only because removing the head from `P` promotes the message behind it, which runs LLM inference with the owner's delegated credentials.

No other input states are supported. In the other unarchived states the queue is empty, so the endpoint returns `404`, as it does for a missing `qid`. An archived chat returns `400`.

### `POST /api/v2/chats/{chat}/queue/{queuedMessage}/promote`

This endpoint is "Send now". It applies `SteerQueuedMessage(qid)` and never interrupts:

- `E1 -> SteerQueuedMessage(qid) -> R0 | R1 | R1P`
- `E1P -> SteerQueuedMessage(qid) -> E1P | R0 | R1 | R1P`
- `R1 -> SteerQueuedMessage(qid) -> R1`
- `R1P -> SteerQueuedMessage(qid) -> R1 | R1P`
- `I1 -> SteerQueuedMessage(qid) -> I1`
- `I1P -> SteerQueuedMessage(qid) -> I1 | I1P`
- `A1 -> SteerQueuedMessage(qid) -> A1`
- `A1P -> SteerQueuedMessage(qid) -> A1 | A1P`
- `P -> SteerQueuedMessage(qid) -> P | R0 | R1 | R1P`

`SteerQueuedMessage` moves `qid` to the end of the `steer` lane with a new, highest `position`. If `qid` is already a `steer` message, it keeps its place. From `E1`, `E1P`, and `P`, it closes open tool calls with synthetic cancellation results and delivers the whole `steer` lane into history: `R0` if no queued messages remain, or `R1` if `queue` messages remain (or `R1P` when the first of them is under edit). From the other states it keeps the chat status. The state keeps its `P` when `qid` waits behind a `steer` message under edit.

From `R1`, `R1P`, `I1`, `I1P`, `A1`, and `A1P`, the `steer` lane goes in at the next delivery point: `DeliverSteerMessages` before the next LLM API call, `FinishTurn`, or `FinishInterruption`.

When `qid` goes into history, the history message has `queued_message_id = qid`.

No other input states are supported. In the other unarchived states the queue is empty, so the endpoint returns `404`, as it does for a missing `qid`. An archived chat returns `400`.

### `PATCH /api/v2/chats/{chat}/queue/{queuedMessage}`

This endpoint uses `EditQueuedMessage(qid, content?, editing?)`. It is owner-only because ending the head's edit from `P` promotes it, which runs LLM inference with the owner's delegated credentials. The request accepts any of `content`, `model_config_id`, `reasoning_effort`, and `editing`; at least one of `content` or `editing` is required, and empty `content` is rejected. When provided, `content` goes through the same input validation, `user_prompt_submit` hook, model and effort checks, and file linking as `POST /api/v2/chats/{chat}/messages`. Skill invocations follow the same fallback rules as message edits. The response is `204`; the outcome arrives through the stream as a `queue_update` event and, when the status changes, a status event.

- `E1 -> EditQueuedMessage(qid, content?, editing?) -> E1P` if `qid` is the head and its edit begins, otherwise `E1`
- `R1 -> EditQueuedMessage(qid, content?, editing?) -> R1P` if `qid` is the head and its edit begins, otherwise `R1`
- `I1 -> EditQueuedMessage(qid, content?, editing?) -> I1P` if `qid` is the head and its edit begins, otherwise `I1`
- `A1 -> EditQueuedMessage(qid, content?, editing?) -> A1P` if `qid` is the head and its edit begins, otherwise `A1`
- `E1P -> EditQueuedMessage(qid, content?, editing?) -> E1` if the head's edit ends, otherwise `E1P`
- `R1P -> EditQueuedMessage(qid, content?, editing?) -> R1` if the head's edit ends, otherwise `R1P`
- `I1P -> EditQueuedMessage(qid, content?, editing?) -> I1` if the head's edit ends, otherwise `I1P`
- `A1P -> EditQueuedMessage(qid, content?, editing?) -> A1` if the head's edit ends, otherwise `A1P`
- `P -> EditQueuedMessage(qid, content?, editing=false) -> R0 | R1` when the head's edit ends: the head is promoted into history, and the queue is then empty (`R0`) or not (`R1`)
- `P -> EditQueuedMessage(qid, content) -> P` for content edits
- From `P`, beginning an edit on a message other than the head is refused with `409`: it would end the head's edit and promote the head.

Clients begin an edit with `{"editing": true}`, save with `{"content": ..., "editing": false}`, and cancel with `{"editing": false}`. A `404` means the queued message no longer exists: it was promoted into history or removed.

No other input states are supported.

### `POST /api/v2/chats/{chat}/interrupt`

This endpoint uses `Interrupt(user_cancel)`:

- `R0 -> Interrupt(user_cancel) -> I0`
- `R1 -> Interrupt(user_cancel) -> I1`
- `R1P -> Interrupt(user_cancel) -> I1P`
- `A0 -> Interrupt(user_cancel) -> R0`
- `A1 -> Interrupt(user_cancel) -> R1`
- `A1P -> Interrupt(user_cancel) -> R1P`

When `Interrupt(user_cancel)` reaches `I0`, `I1`, or `I1P`, the chat is later picked up by a `ChatRunner` to apply `FinishInterruption(partial?)`.

When no worker owns the chat (`worker_id` is null), for example because it is waiting for capacity, nothing is generating and no runner would finish the interruption without first taking a capacity slot. The endpoint therefore applies `FinishInterruption` in the same transaction: `R0` lands in `W`, `R1` promotes every `steer` message, or the queue head if there are none, and lands in `R0`, `R1`, or `R1P` without an owner, so the promoted turn still goes through capacity admission, and `R1P` lands in `P`.

The endpoint also accepts an unowned chat that is already in `I0`, `I1`, or `I1P`, for example after a worker acquired the chat and then abandoned it. It applies `FinishInterruption` in the same transaction: `I0` lands in `W`, `I1` promotes every `steer` message, or the queue head if there are none, and lands in `R0`, `R1`, or `R1P` without an owner, and `I1P` lands in `P`.

When there is nothing to interrupt, for example because the turn already ended, the endpoint returns the chat unchanged:

- `W -> Interrupt(user_cancel) -> W`
- `E0 -> Interrupt(user_cancel) -> E0`
- `E1 -> Interrupt(user_cancel) -> E1`
- `E1P -> Interrupt(user_cancel) -> E1P`
- `I0 -> Interrupt(user_cancel) -> I0` if a worker owns the chat
- `I1 -> Interrupt(user_cancel) -> I1` if a worker owns the chat
- `I1P -> Interrupt(user_cancel) -> I1P` if a worker owns the chat
- `P -> Interrupt(user_cancel) -> P`

No other input states are supported.

With fork-nested-subagents on, this endpoint cascades: it interrupts every active descendant of the chat, leaves first, and tolerates members that refuse the transition (a `requires_action` member returns to `running` through the `A0`, `A1` and `A1P` transitions above). Archiving a family with active members first interrupts every active member and waits for the family to settle under one family-wide 30 second deadline, so the archive transaction finds no member in a state that refuses `SetArchived`; on timeout it proceeds anyway and fails as upstream does.

### `POST /api/v2/chats/{chat}/tool-results`

This endpoint uses `CompleteRequiresAction(results)`:

- `A0 -> CompleteRequiresAction(results) -> R0`
- `A1 -> CompleteRequiresAction(results) -> R1`
- `A1P -> CompleteRequiresAction(results) -> R1P`

No other input states are supported.

### `POST /api/v2/chats/{chat}/compact`

This endpoint uses `RequestCompaction`:

- `W -> RequestCompaction -> R0`
- `E0 -> RequestCompaction -> R0`
- `E1 -> RequestCompaction -> R1`
- `E1P -> RequestCompaction -> R1P`

No other input states are supported: generating chats get a conflict error, and archived chats are rejected. Requesting compaction from an error state clears `last_error`, so a context-overflowed chat can recover by compacting instead of re-running the same oversized prompt. The endpoint is owner-only because the compaction runs LLM inference with the owner's delegated credentials. Inside the same transaction, after the transition succeeds, the endpoint verifies there is at least one uncompressed assistant message after the latest compaction boundary and rolls back with a "nothing to compact" conflict otherwise, so no LLM call is ever started for an empty or already-compacted chat. See [Manual compaction](#manual-compaction) for how the worker consumes the request.

### `POST /api/v2/chats/{chat}/clear`

This endpoint uses `ClearContext`:

- `W -> ClearContext -> W`
- `E0 -> ClearContext -> W`

No other input states are supported: generating chats and chats with queued messages get a conflict error, and archived chats are rejected. Unlike `/compact`, there is no worker round-trip and no model call: the endpoint builds the boundary triplet itself and commits it synchronously inside the API transaction. The transcript is preserved; only future prompts stop seeing pre-clear history. Clearing from an error state clears `last_error`, so a context-overflowed chat gets an instant recovery path that discards the oversized history instead of summarizing it. The prompt-assembly query needs no changes because the clear boundary reuses the compressed model-only anchor shape produced by compaction. Boundary detection (`latestContextBoundaryIndex`) recognizes both `chat_summarized` and `chat_cleared` boundaries, so clear and compaction never reach across each other's boundary. If no active model-visible non-system message follows the latest boundary, the transaction rolls back with a "nothing to clear" conflict, so an empty or already-cleared chat never gains a duplicate boundary. The endpoint is owner-only for symmetry with `/compact`. The web UI surfaces it as the `/clear` slash command.

### Safety pause

With fork-runaway-guard on, a chat is paused when its status is `error` and the kind of its `last_error` is `safety_pause` (`fork_safety_pause.go`). The `detail` of that error names the repeated tool, never the command. On the page, the **Continue** button of `ForkSafetyPauseCard.tsx` reads the chat again and sends the message "Continue." only when it is still paused. Only the user can continue it. The API stamps every request as the user's, so the API key decides who sent it. A key counts as the user's when it is from a login in the browser or with `coder login`, or when it is an OAuth2 key of an app that has only the redirect URIs of our two mobile apps. API tokens, the keys of workspaces and plugins, keys of an unknown type and requests without a key do not count. This stops accidents, not an attacker. A message, an answer to an open question, an edit, "send now" and a clear of the user end the pause. Every other message waits in the queue, and the response has a warning that says why. An edit, "send now" and a clear that the user did not send get 409, and `/compact` gets 409 for everyone. A row in `chatd.chat_safety_pauses` only holds the details of a pause: the rule, the tool name, the counts and how it ended. The status and `last_error` decide. Workflow steps are never held, because the user cannot message them. With the experiment off, a paused chat behaves like after any other error.

In mode `pause`, the generation loop acts right before a model call (`fork_runaway_pause.go`), so no tool call is without a result. At the hint count of a rule, `syncForkContext` saves a model-only message with the count and the pause limit, once per rule until a new command. At the pause count, `pauseRunaway` takes the place of the model call: one transaction checks the fence, moves the chat to `error` and writes the row. When steer messages wait, the model call delivers them first. The next pass pauses the chat, unless one of them started the counts again. A new runner that reads the history again does not pause by itself. The next call that repeats does. The texts have only the rule and numbers, never a tool name, a command or a result.

Other agents cannot continue a paused chat, so `fork_safety_pause_agents.go` tells them why it is paused and that their messages wait. `wait_agent` returns at once with that text, `message_agent` and `message_family_chat` return it as `notice`, and a `child_done` event has it. A paused workflow step fails with the reason. A wake-up of a paused chat stays due, and the end of the pause pokes the waker. One that expires meanwhile sends nothing and ends as `expired` then, but an events wake-up still gets its final read. An automation is refused as `chat_busy`, like for a chat that runs.

### `POST /api/v2/chats/{chat}/workspace-files`

This endpoint uses no transition and writes nothing to the chat. Only the chat owner can upload, and they must have SSH access to the chat's workspace. It rejects archived chats and works in every other execution state, including while a turn is running. It streams the request body into the chat's workspace through a workspace agent and returns the file's path for the client to reference from a later message. The upload prefers the agent the chat is bound to. Otherwise it picks one with the chat worker's deterministic agent selection without binding the chat, so the file lands on the agent whose tools will read it.

## Pubsub

The chat worker and the stream loop need real-time notifications when the chat state changes to ensure they are responsive. To achieve this, we use pubsub.

As with the transitions section, I don't recommend reading the rest of this section thoroughly at first. Give it a cursory look, and treat it as a reference that you can return to later when you're analyzing the `GET /api/v2/chats/{chat}/stream` endpoint or the chat worker.

### Notification channels

There are 2 notification channels:

- `chat:ownership` is a global channel consumed by chat workers. Its payload is:
  - `chat_id`
  - `snapshot_version`
    It notifies chat workers about chats that need processing by a chat worker, but aren't owned by a chat worker. A worker then picks the chat up.
- `chat:update:{chat_id}` is a per-chat channel consumed by a chat worker that owns the chat and by active stream loops. Its payload is:
  - `snapshot_version`
  - `worker_id`
  - `runner_id`
  - `history_version`
  - `queue_version`
  - `retry_state_version`
  - `generation_attempt`
  - `status`
  - `archived`

    It notifies receivers that a chat's execution state changed. Receivers use the payload as a hint to decide whether they should fetch the latest state from the database.

### Notification emission rules

- `chat:update:{chat_id}` is emitted after every successful transition bundle that advances `snapshot_version`.
- The `chat:update:{chat_id}` payload contains the committed post-transition values for the notification fields.
- `chat:ownership` is emitted when a transition leaves the chat in a runnable state, defined in [Acquisition loop](#acquisition-loop), and no worker owns it. That means either `worker_id` or `runner_id` is NULL, or there is no fresh heartbeat row for the current `(chat_id, runner_id)`.
- Notifications are post-commit, best-effort, and versioned via the `snapshot_version` field.
- The current pubsub API is not assumed to provide transaction atomicity or commit-order delivery. Receivers must tolerate duplicates, drops, and reordering.
- Every receiver tracks the highest `snapshot_version` it has processed per chat. Notifications with `snapshot_version` less than or equal to that watermark are discarded.

### Fork panel events

The fork panels of the agents page (descendant questions, wake-ups, workflow runs and run details, family capacity) read fork tables that no chat state transition covers. Instead of polling them every few seconds, the web UI refetches a panel when chatd publishes a `fork_change` event on the chat watch channel of the chat's owner, `chat:owner:{owner_id}` (`fork_panel_events.go`). The event reuses the watch event shape with an empty `chat`, so a client that does not know the kind merges nothing. Its `fork_change` payload names the chat whose state changed, the root of its family, the facets that changed and, for the workflow facets, the run.

chatd publishes after the write commits, from the code that owns the write:

- `questions`: a descendant's blocking `ask_user_question` recorded its question (`recordDescendantQuestion`).
- `wakeups`: a wake-up was created by `schedule_wakeup`, `wait_for_events` or a `/loop` message, paused, resumed or canceled through the API, or a delivery sent its prompt, failed, or finished. A poll of an events wake-up that finds nothing changes no state the panel shows and publishes nothing.
- `workflows`: a workflow journal write changed a run or a step: the run insert, a status, phase, claim, step insert, step update, step report, step reuse, or the close of open steps on a failure. A write that matched no row publishes nothing.
- `workflow_logs`: the journal stored a run's logs, at most every two seconds while the run writes them.

With `fork-chat-activity`, coderd adds one more facet, `activity` (`fork_chat_activity_events.go`). It carries the new `fork_activity` of the changed chats and their ancestors, so the client refetches nothing. A server reads the family 500 ms after the first event that a watch socket of the owner got and that can change a count: a chat that was created, archived, unarchived or changed its status, or the facets `questions` and `wakeups`. This includes a root, because archiving it ends its wake-ups without a `wakeups` event, and the message, the clear or the compaction that ends its own question sends only a `status_change`. One read serves every event and socket in that window. The exit of a watched command also starts a read, since a busy chat gets no wake-up for it. Events can arrive out of order and from more than one server, so the client keeps for each chat the value with the latest `activity_read_at`. A list or GET response has no such time: its value wins only if the request started after the client received the last activity event of that chat. A failed read sends no event or leaves `fork_activity` absent, and absent never clears a value. Only zero counts do.

The watch channel carries only the owner's chats, so another user who can read a chat sees its panels through their resync poll. Bulk writes that no single chat owns, such as the stale run sweep and the archive cascade of wake-ups, publish nothing. The client also refetches a family's capacity and its root's questions on every `status_change`, `created` or `deleted` event of a descendant, since a descendant that starts, ends or is archived changes the family's live count and answers or drops its question, and a chat's wake-ups on its `deleted` event. It refetches each panel at most once per three seconds, with one trailing refetch for a burst, and refetches every fork panel when the stream opens, so an event published before the subscription is not lost. The panel polls remain as a resync: every 60 seconds, and every 30 seconds for family capacity, because admitting a subagent held for capacity and freeing a slot in another family raise no event, and for wake-ups while an events wake-up is active, because its empty polls move its next check without an event. The embedded agent page renders outside the agents layout, so it opens its own chat watch socket for these events (`useForkChatWatch`).

# Chat worker

A chat worker lives inside every coderd replica. It acquires chats, calls the LLM API, executes tools, handles interrupts and tool-result waits, and commits completed outcomes through the core state machine.

The chat worker is responsible for:

- acquiring chats when the chat is in a runnable state and no worker owns it, by listening to `chat:ownership` notifications and doing periodical checks via database queries;
- spawning a chat runner for each acquired chat: the chat runner is scoped to a single chat and is responsible for driving a chat forward by calling the LLM API and executing tools;
- renewing heartbeat rows in `chat_heartbeats` for runners owned by the worker;
- maintaining in-memory buffers of in-flight message parts for each chat;
- cleaning up runners when a chat is no longer owned by the runner, which it detects by inspecting `chat:update:{chat_id}` notifications and database sync results.

With fork-chat-wakeups on, every chat worker also runs the waker of its Server, which delivers due wake-ups as described in "Wake-up delivery" below.

The fork wake-up owner controls (`fork_wakeup_controls.go`) are fork routes: `PATCH /api/v2/chats/fork/{chat}/wakeups/{wakeup}` pauses, resumes or cancels a wake-up. The handler runs in a transaction that locks the chat row and then the wake-up row (`GetChatWakeupByIDForUpdate`), in the order deliveries use, and the change bumps `updated_at`, so a delivery that listed the wake-up before the change writes nothing. After the commit the handler pokes the waker for the chat. Callers need chat update permission rather than ownership; an attempted status change on a finished wake-up answers 409, while setting the status a finished wake-up already has is a no-op.

A chat worker is identified by a **worker ID**, which is regenerated on worker startup.

### Wake-up delivery

With fork-chat-wakeups on, each Server has one waker (`fork_waker.go`), which its chat worker runs. The waker lists due `chatd.chat_wakeups` rows with one plain `SELECT` (`ListDueChatWakeups`) and delivers each one in its own transaction. It holds no claim and no lease: the row locks of the delivery transaction decide which replica delivers.

Three signals start a pass:

- **Pokes.** `New` wraps the Server's pubsub (`withForkWaker`). Each `chat:update:{chat_id}` event the Server publishes also pokes the waker with that chat. chatstate publishes those events after the outermost commit, so a poke never runs before the change it reports is visible. The end of a turn and every other chat status change poke this way. A wake-up control change, the commit of a new wake-up by `schedule_wakeup` or `wait_for_events`, and the end of a delivery that ran poke the waker directly. A poke lists the due wake-ups of that one chat. Pokes are in-process only: a change on another replica reaches this waker through its timer or its sweep.
- **The timer.** Each pass also returns the earliest active wake-up that is not yet due, and the waker arms one timer for its `next_run_at`. A full pass replaces the timer; a pass over one chat only moves it earlier.
- **The sweep.** Every minute the waker runs a full pass over every chat. It catches what pokes and the timer missed: changes on other replicas and a failed delivery. `/loop` creates its wake-up inside the message send, whose commit publishes and so pokes the chat. A waiting wake-up costs nothing between passes, so a pass costs one statement per 64 due rows, whatever the number of waiting ones.

The due query skips chats that would queue the prompt (`running`, `interrupting`, `requires_action`, `paused`, or `error` with queued messages), and with fork-runaway-guard on also a chat in the [safety pause](#safety-pause). Their wake-ups stay due, with `next_run_at` unchanged, and the commit that ends the turn pokes the waker, which delivers at once. A chat that turns busy between the list and the send gets nothing, nothing is written, and the end of its turn pokes again. Archived chats are listed, so their wake-ups get canceled.

At most 8 deliveries run at once, and at most one per chat; a pass that finds more for a chat with a running delivery pokes it again when that delivery ends. A pass never waits for a slot: when all 8 are taken, it skips the due wake-up and records its chat in a queue. While every slot is taken, a pass over a poked chat does not query: it queues the chat in the same way. When a delivery ends, the loop gives each free slot to the queued chat that waited longest, with one pass over that chat. While chats wait in the queue, a poked chat joins its end with no query, and a pass that finds a due wake-up of another chat queues that chat too, so no chat takes a slot ahead of a queued one. So slow deliveries cannot hold up pokes, the timer or the sweep, a skipped wake-up gets one more try when its turn comes, not a tight loop, and a freed slot costs about one pass and one query however many chats wait. A full pass still runs while the slots are taken, so it keeps the timer right. Each delivery has a two minute deadline, so a slow read of a workspace agent holds one slot and cannot block the others for long. A delivery of an events wake-up reads only the database: the pull request poller and the workspace agents write what it sends. A waker whose run returned can run again, and its new run starts with a full pass; a second run while one is active returns at once.

A delivery locks the chat row first and then the wake-up row, and every other writer of a wake-up (the owner controls, the caps, the capped wake-up resumer, the archive cancel) takes them in the same order. The wake-up lock is `FOR UPDATE SKIP LOCKED` with `status = 'active'` (`LockActiveChatWakeup`), and the delivery re-checks that `run_count`, `next_run_at` and `updated_at` still match the row it listed. A row that another transaction holds, or that changed since the list, ends the delivery with nothing written (`errWakeupNotDue`): whoever changed it decides it. So two wakers on one database deliver one message, and a pause between the list and the delivery sends none. The prompt goes through `SendMessage` as the chat owner, on the `queue` lane, and the run row (keyed by the occurrence's `next_run_at` or the watch's delivery count), the run count and the next run time commit in the send's transaction. A reached cap pauses the wake-up instead, with the cap as its `status_reason`.

The capped wake-up resumer (`runCappedWakeupResumer` in `fork_wakeup_caps.go`) ends those pauses. Each chat worker runs it once at start and then every 5 minutes. It pages through the wake-ups paused for one of the four cap reasons (`ListPausedChatWakeupsByReasons`, 100 rows at a time by ID) and decides each one: a wake-up past its expiry completes as `expired`, with no final poll; a wake-up whose pause is older than the stale limit (two cap windows, 48 hours, measured from `updated_at`, which the pause itself set and which no other writer of a paused row changes) completes as `stale` instead of delivering its prompt weeks after the work it described. Two cap windows leave the full window plus the hour bucket the run caps can count up to an hour more of, and the 5-minute resume passes, for a cap to make room before a pause turns stale; a wake-up of an archived chat is canceled (`archived`); a wake-up whose chat and organization are under every cap (`wakeupCapReached`) resumes as an owner resume would (`resumedWakeupRun`); any other stays paused for a later pass. A pass records no run, so it checks the caps once per chat. The write locks the chat row and then the wake-up row, in the order deliveries use, and writes nothing unless the row is still paused with the `updated_at` it listed, so an owner control in between wins. A resumed wake-up pokes the waker. A wake-up paused by its owner (`paused_by_user`) or for a reason that is not a cap is never listed, and an owner pause of a wake-up a cap paused changes its reason to `paused_by_user`, so it stays paused until its owner resumes it. Replicas run the resumer side by side; the row locks and the guard decide each wake-up once.

Before a send, `wakeupCapReached` (`fork_wakeup_caps.go`) checks the caps in a fixed order and stops at the first one reached: it reads the organization's caps row, then chat runs, organization runs, chat spend and organization spend over the last 24 hours. The run caps read `chatd.chat_wakeup_run_counts`, which holds one row per chat and UTC hour (`hour`, truncated to the hour) with the runs delivered in that hour. A trigger on `chat_wakeup_runs` (`count_delivered_chat_wakeup_run`) upserts the row for each inserted delivered run, in the send's transaction, so a send that rolls back counts nothing and a replica that predates the table still counts its deliveries. One statement (`SumChatWakeupRunCountsSince`) sums the chat's rows on the primary key and the organization's rows on the `(organization_id, hour) INCLUDE (runs)` index, at most 25 rows per chat. The window starts at the hour that holds the time 24 hours ago, so it can count up to one hour more than 24 hours and never less. Organization spend is the cost of the chat messages of the last 24 hours in the chats that have a run count in that window. Each Server caches it per organization for 60 seconds on its quartz clock (`wakeupSpendCache`), so a check with the spend cached issues three statements, and the organization spend cap can lag by up to a minute and per replica. A cached spend at the cap is read again before it pauses a wake-up. dbpurge deletes run counts older than 7 days.

An events wake-up is due at its `next_run_at` like any other, and also, before its expiry, as soon as one of its `child_done` watches, or a `pull_request` watch that the poller fired, is in `chat_wakeup_ready_watches` with no failed send (`failed_at IS NULL`). A poke for a chat lists the wake-ups of that chat and the wake-ups that watch it as a child, so the commit that ends a child's turn, archives it or answers its question delivers the parent's wake-up at once. So does the end of the child's own events wake-up, by a delivery, a final poll at its expiry or a cancel, since each of those pokes the child. Its run time then means only the next poll:

- A wake-up that watches only children has no poll before its expiry, which `wait_for_events` always sets. Its run time is `expires_at`, where the final poll reports what is left and completes it.
- A process watch adds no poll to the wake-up either. The report of its workspace agent fires it and pokes the waker, and the process sweep fires the watches that no agent can report on any more or whose process the agent says has exited (see "Background process events").
- A pull request watch adds no poll to the wake-up. The pull request poller reads GitHub off the delivery path once a minute, with the retries described above, and its poke delivers a fired watch at once.
- A failed send keeps its watch out of the due query and retries at the run time the failure set, 15 seconds later, so a failing send cannot spin the waker.

A delivery that the readiness rule started, before the run time, delivers the ready watch and keeps the run time. The lease column of `chat_wakeups` is gone: no wake-up row is claimed, and the migration that dropped it changed no wake-up's status or run time.

### Background process events

With fork-chat-wakeups on, a `wait_for_events` call with `process_ids` makes the workspace agent push what its processes do. No delivery dials the agent. Only the recheck of the process sweep does, beside the waker loop, so an offline agent cannot slow down the wake-ups of other chats.

- **The exit.** The process API of the agent (`agent/agentproc/fork_process_events.go`) remembers each process started with a chat ID, whether a wake-up watches it or not, and queues an exit event when it ends: the exit code (-1 for a signal), the last 8192 bytes of its output and the exit time. A job started with a shell ends when its process group ends. When its shell exits before that, the agent queues an exit with `descendants_running` at once, and the exit of the job, with the shell's exit code and the time of the group end, later. A repeated start of the same tool call finds the same process and queues no other exits. One Agent API routine (`agent/fork_process_events.go`) sends the queue in batches of at most 100 over `ReportChatProcessEvents` and removes an event only after coderd acked it. A failed call retries with backoff from 1 second to 1 minute, and the next connection sends whatever the last one left without an ack, so a dropped connection or a coderd restart loses no exit. The queue holds at most 1000 events. Past that the agent drops the oldest output match with a warning. An exit past the cap carries no output, and the agent drops an exit only past 10000 events (`forkMaxPendingProcessExits`), the oldest first, since the empty report that follows the drain would tell coderd that none waits. That bound keeps the memory of an agent whose coderd does not ack, because it is down or too old, at a few megabytes; the recheck of the process sweep (below) still fires the watch of a dropped exit with the exit that the agent still knows. Output that is not valid UTF-8 is sent with replacement characters, since a protobuf string must be valid UTF-8 and a report that cannot encode would block the queue. The manager forgets an exited process after an hour, and a later start of the same tool call makes a new process with the same ID; that start drops the queued events of the old process for its chat and ID, so a stale exit cannot fire a watch of the new one.
- **The output.** The tool call registers each watch with the agent after the wake-up commits (`registerProcessWatches`, `POST /api/v0/processes/{id}/watch`). For a watch with `process_output_pattern`, the agent reads the output of the process every second and reports the new complete lines that match: the first match at once, later ones at most once per cool-down per process. One report carries the count of matching lines and at most the last 100 of them, each cut to 4096 bytes after the match, so the pattern sees the whole kept line. Its time grows with each report of the watch, a microsecond past the last one when the clock goes back (`forkReportTime`), since coderd drops a report that is not newer than the last one it took. It matches the raw bytes that the output buffer keeps, not the text that the process tools show, so the separator that joins the head and the tail of the buffer is not taken for a line end. A line is split at LF, and a CR immediately before the LF is dropped from the text the pattern sees, so CRLF output matches patterns with an end anchor such as `^READY$`; positions still count raw bytes, so a poll never reports or skips a line twice. Once bytes between them are omitted, only lines of the tail count. The agent does not count the reports, since coderd coalesces several into one message: the response of `ReportChatProcessEvents` names the output events that no open watch takes lines for (`closed_output_events`, from `ChatProcessWatchTakesLines`), when the messages reached `process_output_max_events`, the watch ended or its wake-up is gone, and the agent stops those watches. The watch on the agent also ends when the process exits, or when it is the oldest of more than four watches of the process (`forkMaxOutputWatches`). Each wake-up keeps its own watch, so a wake-up that was paused while a later one watched the same process still gets its lines after a resume. A watch of a wake-up that was canceled keeps reading until its next report, which coderd names closed; its reports fire nothing.
- **The fire.** `coderd/agentapi/fork_process_events.go` handles the RPC. It fires the open process watches of active or paused wake-ups on that chat, process and reporting agent (`FireChatProcessWatches`) and pokes the waker of this replica for each chat it fired. The agent drops an event once it is acked, so a paused wake-up keeps what fired for it and delivers it after a resume. The waker of another replica finds the fired watch on its next sweep, within a minute. An exit or a loss merges into `fired_payload` and ends the watch, keeping the matching lines the payload already holds so the delivery folds them into its exit or loss message; matching lines alone add to the lines the payload holds until a delivery, keeping the last 16384 characters. Events that match no watch change nothing. The first exit of a watch stays: a later exit or loss changes nothing, so the end of a job after the exit of its shell sends no second message, and a resent batch delivers an exit once. A batch that fails halfway still pokes the chats it fired, since its resend fires nothing for them. A report of matching lines carries the time the agent matched them, which the watch keeps in `spec.output_at`; lines whose ack was lost come again with the same time and change nothing, so a message neither repeats nor misses a line, and a resent report does not count against `process_output_max_events`. The delivery writes the payload it read back as a guard (`MarkChatWakeupWatchDelivered` with `fired_payload`): a report that changed the payload in between makes the delivery write nothing, and the poke of that report delivers both.
- **No missed exit.** The tool commits the watch rows first and registers them with the agent after the commit, reading the state of the process once in the same request. A process that exited before the registration fires its watch from that answer; one that exits after it fires its watch through the report of the agent, which finds the committed row. Both paths write the same exit, and the first write keeps its `fired_at`, so either order sends one message. When the registration fails, the tool still returns the wake-up, with a `warning`: the exit report still fires the watch, but an exit before the call or matching output can be missed.
- **The expiry.** An exit that the agent queued before the expiry can arrive after it, when the connection of the agent was down around the expiry or its reports fail. Only the agent knows whether it holds such an exit, so it says so: while a chat process runs and its queue is empty, it sends two reports without events every 30 seconds (`forkProcessEventsHeartbeat`). Every response carries coderd's time as `acked_at`, and the next report sends it back as `last_acked_at`. The agent reads its queue after it got that response, so an empty report says that every exit queued before that time of coderd was acked; the first of the two reports gets a fresh `acked_at`, which the second sends back. The time of receipt would not do: a report can take long to arrive, and the agent can queue an exit after it read the queue. Nor would a time of the agent, whose clock can differ from coderd's. coderd writes `min(last_acked_at, now)` in `spec.reported_at` of the open process watches of that agent (`MarkChatProcessWatchesReported`); a report without `last_acked_at`, the first of a connection, writes nothing. The final poll of a wake-up with a process watch that no exit or loss fired completes only once that time is at least `processReportMargin` (5 seconds) after the expiry (`processReported`), so neither a lost connection nor a report that keeps failing passes for it. The margin covers the time between an exit and its queueing. Until then the poll runs again every 15 seconds, for at most `processFinalReportWindow` (10 minutes) after the expiry; an agent that stays away longer loses the exit. With a healthy agent the wait ends within about 35 seconds of the expiry plus one poll, or one heartbeat more when the first report after the expiry carries an `acked_at` from before it. The cutoff of a late final poll still leaves out an exit after the expiry. A wake-up never ends in silence on a process it watches: when the final poll completes it, or a message completes it, with a process watch that no exit or loss fired, the chat gets one message (`processEndedNotice`) that names those processes, says that no exit event arrived, and points to `process_output`. A final poll with nothing else to send sends it as its own message, with the run key `ended:<next_run_at>`, and a message that ends the wake-up carries it at its end.
- **Lost watches.** Every 5 minutes the waker runs the process sweep (`MarkLostChatProcessWatches`). It fires as lost the watches of active or paused wake-ups whose workspace stopped or was rebuilt, whose chat has no workspace, or whose agent started after the watch was created. The agent sets `started_at` only when its own process starts, not when it reconnects, so a later `started_at` means the agent restarted and no longer runs the process. The sweep compares the agent's clock with coderd's, so an agent clock well ahead of coderd's could mark a watch created right after the agent started as lost. A watch that the agent does not know at registration fires as lost at once.
- **The recheck.** An exit that never reaches coderd, for a reason that the report path does not see, would otherwise wait for the expiry. So after each process sweep the waker starts one recheck beside its loop (`recheckProcessWatches`), unless the last one still runs. It claims up to 100 open process watches of active wake-ups that no exit or loss fired and that nobody asked the agent about for 2 minutes (`processRecheckAfter`), the ones that waited longest first (`ClaimChatProcessWatchRechecks`, which moves `spec.rechecked_at` to now, so another replica skips them). For each chat and agent it dials the agent once, with the 30 second bound of the tool, and asks the watch route again without a pattern, which only reads the process (`registerProcessWatch`). An exited process fires its watch with the real exit, and a process the agent no longer knows fires it as lost, both through `FireChatProcessWatches`, and the recheck pokes the chat. A process that still runs keeps its watch, and an agent that does not answer leaves its watches to the report path and the expiry. So a lost exit wakes the chat within about 7 minutes, and a watch costs one agent read per sweep while its process runs.
- **A shell that leaves processes behind.** A job ends for the agent only when its process group ends, so a server that a script started and did not stop keeps the job running after its shell exited. A chat waits for the command, so the registration and the recheck count the exit of the shell as the exit of the process: when the watch route answers that the process runs and has an exit code, `registerProcessWatch` reads its output once, and `forkShellExited`, the rule of a foreground `bash` call, decides. The message then says that processes the command started still run. A watch with an output pattern that began after the shell had exited, as after `server &`, keeps `shell_exited` in its spec and waits for the output of those processes, so only their end ends it: `FireChatProcessWatches` skips it for an exit with `descendants_running`, which can still wait in the queue of the agent when the watch begins. With an agent that does not report the exit of the shell, only the registration and the recheck see it.

Compatibility follows from where each part runs:

- `ReportChatProcessEvents` lives in its own DRPC service next to the numbered Agent API (`agent/proto/fork_agent_drpc.go`), so the Agent API version does not change. A coderd that does not know `descendants_running` takes the exit of a shell as the exit of the process, so its message leaves out that processes still run. A coderd without it answers an unknown RPC with an error; the agent then logs at debug level and backs off up to a minute.
- An agent too old to report process events has no `ForkProcessEventsConn` or answers the watch route with 404. The tool then fails the call with `processAgentTooOld`, and its description says so. A failed call is honest: the chat knows at once that it must poll the process or restart the workspace, instead of a wake-up that silently waits until its expiry.
- The agent always reports; coderd decides. With the experiment off, the handler acks every report without a write, and nothing reads the watches.
- Watches created before this design was deployed have no output watch on the agent, so they report exits only, and only from agents that report.
TODO(human): describe the automation loop. Every 30 seconds each worker claims the due chat automation schedules with `FOR UPDATE SKIP LOCKED`, moves each to its next occurrence in the claim transaction, and runs it: an idle target chat gets the message, a busy one is skipped, and an occurrence more than two ticks late is skipped as missed.

TODO(human): describe the MCP event work kinds of the automation loop. `event_poll` leases due poll subscriptions with `FOR UPDATE SKIP LOCKED`, polls each with one events session per owner and MCP server, and appends the events, a gap row for a truncated result or for events that it cannot store, and the cursor to `chat_automation_event_inbox` under the automation lock. `event_drain` sends up to 50 pending rows to an idle target chat in one message, inside `<untrusted-event-data>`, and marks them delivered in the send transaction (chat row lock, then the automation lock); a busy chat keeps them pending. A terminating error ends the subscription with a `terminated` inbox row. Turning the automation on again clears the cursor and makes the poll due, and a poll that was in flight then changes nothing.

TODO(human): describe webhook delivery. `webhook_renew` leases webhook subscriptions whose `renew_at` has passed and calls `events/subscribe` again with the stored cursor and secret before the server's grant ends. The receiver at `/api/experimental/chats/automations/{automation}/mcp-events` verifies the Standard Webhooks signature with the subscription's secret and appends events, gaps and terminations through the same `appendInbox`, so `event_drain` sends them as it sends polled events. A change of an MCP server config's server, credentials or enabled state resets its subscriptions: each resumes from now in a new generation, which scopes event ID deduplication, a poll in flight changes nothing, and an enabled poll subscription that had a cursor gets a gap row.

## Organization-local model selection and fallback

A chat may use model configs only from its own organization. Chat creation, message sends, and message edits reject an explicit config that is disabled, unavailable to the caller, or belongs to another organization.

Queued-message promotion revalidates the stored model with daemon authorization. It keeps the model when the model and its provider are enabled and the model belongs to the chat's organization. Worker generation preparation revalidates with the chat owner's authorization context, so it also requires the model to remain readable by the owner. When the queued row's model fails promotion's checks, promotion uses the chat's last model if that model passes the same checks, and otherwise the organization's enabled default. When the chat's last model fails generation preparation's checks, generation preparation selects the organization's enabled default. If no local default is available, processing fails with `ErrNoDefaultChatModelConfig`; it never falls back to another organization's model.

## Acquisition loop

The acquisition loop is a simple component that greedily acquires unowned or lease-expired chats from the database anytime it has a chance. It's driven by two triggers:

- a periodic timer that wakes up every 30 seconds.
- a pubsub message on the `chat:ownership` channel.

It finds suitable chats by fetching every chat that:

- is in a runnable execution state, meaning one of: `R0`, `R1`, `R1P`, `I0`, `I1`, `I1P`, `A0`, `A1`, `A1P`; and
- doesn't have an owner, meaning `worker_id` is null, or its heartbeat is expired (older than 30 seconds).

With fork-nested-subagents on, the subagent candidates interleave organizations, then the families within each, then status and age, so a capped organization or family cannot fill the bounded acquisition batch and starve the others. The query fetches twice the batch size so a full pool cannot hide candidates in the other. Without the experiment, and for root chats, the order is status first (`interrupting`, then `requires_action`, then `running`), then age within each status.

For every matching chat, it locks it, checks if the chat still meets the aforementioned conditions, and performs the `Acquire(worker_id, runner_id)` transition on it. The `runner_id` is a random UUID generated by the acquisition loop.

When a chat is successfully acquired, the acquisition loop requests the [Runner manager](#runner-manager) to spawn a chat runner for it.

### Load balancing

The design doesn't attempt to distribute load between workers fairly. Whenever a chat needs an owner, all replicas race to acquire it. If there's a coder replica that has a lower latency to the database, it'll tend to acquire chats more frequently than other replicas.

## Runner manager

The runner manager is responsible for the lifecycle of chat runners. For every chat runner that the acquisition loop requests to be spawned, it:

- spawns the runner as a goroutine;
- includes the chat in a periodic [database sync operation](#database-sync-loop);
- forwards chat state updates from the database sync to the chat runner;

The manager supports the existence of multiple runners for the same chat. This is possible when a runner abandons the chat, the acquisition loop on the same replica acquires it again, and the manager hasn't yet cleaned up the old runner.

The manager is comprised of 4 loops.

### Main loop

The main loop listens on 3 go channels:

1. a channel for chat runner spawn requests;
2. a channel for chat runner cleanup requests.
3. a channel for chat runner cleanup completion notifications.

It processes one request at a time. When it receives a spawn request, it spawns a new runner as a goroutine. When it receives a cleanup request, it cancels the runner's goroutine, but it does not wait for it to finish and does not clean up the runner's resources synchronously. Instead, it spawns a goroutine that waits for the runner to finish and sends a cleanup completion notification when it does. The loop cleans up the resources of the runner that finished when it processes the cleanup completion notification.

Events sent on all the aforementioned channels have the following shape:

```go
{
  ChatID string,
  RunnerID string,
}
```

### Database sync loop

The database sync loop is responsible for fetching the current database state of all chats registered with the runner manager. On an interval, it runs a single query like this:

```sql
SELECT ... FROM chats WHERE id = ANY($1::uuid[]);
```

where `$1::uuid[]` is the list of chat IDs registered with the runner manager. It then forwards the results to runners for the corresponding chats. There may be more than one runner for a given chat, each keyed by a different `runner_id` value, so the results must be forwarded to all of them.

### Heartbeat loop

Heartbeats are stored in a dedicated table:

```sql
CREATE UNLOGGED TABLE chat_heartbeats (
    chat_id uuid NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
    runner_id uuid NOT NULL,
    heartbeat_at timestamp with time zone NOT NULL,
    PRIMARY KEY (chat_id, runner_id)
);

CREATE INDEX chat_heartbeats_heartbeat_at_idx
    ON chat_heartbeats (heartbeat_at);
```

For every runner registered with the runner manager, the heartbeat loop renews the corresponding row in `chat_heartbeats` every 9 seconds. Rows are keyed by `(chat_id, runner_id)`. 9 seconds is chosen so that a worker must miss 3 heartbeats before its lease on the chat expires, and the acquisition loop on another replica can acquire its chat. The initial row is inserted by `Acquire`.

The loop runs this query in a transaction that holds the capacity admission lock (see [Concurrent agent limiter](#concurrent-agent-limiter)):

```sql
UPDATE chat_heartbeats hb
SET heartbeat_at = statement_timestamp()
FROM unnest($1::uuid[], $2::uuid[]) AS runners(chat_id, runner_id)
JOIN chats c
  ON c.id = runners.chat_id
 AND c.runner_id = runners.runner_id
 AND c.worker_id IS NOT NULL
WHERE hb.chat_id = runners.chat_id
  AND hb.runner_id = runners.runner_id
  AND hb.heartbeat_at > statement_timestamp() - interval '30 seconds'
RETURNING hb.chat_id, hb.runner_id;
```

It renews only leases that are still fresh and whose chat is still owned by that runner. A stale lease is never revived: capacity admission may already have given its slot to another chat. `statement_timestamp()` is read after the lock is granted, so a lease that an admission counted as stale cannot be renewed afterwards. The runner manager cleans up every runner whose lease was not renewed, which stops its generation. The chat stays owned by the stale lease until an admitted worker takes it over.

Each tick times out after a third of the stale threshold, and its wait for the lock is bounded by `lock_timeout`. A tick that fails or times out renews nothing and cleans up no runners; the next tick retries.

Updating heartbeat rows does not advance `snapshot_version` and does not emit pubsub notifications.

### Heartbeat cleanup loop

The heartbeat cleanup loop periodically removes stale heartbeat rows:

```sql
DELETE FROM chat_heartbeats
WHERE heartbeat_at < now() - interval '30 seconds';
```

Heartbeat rows are also removed automatically when their chat is deleted via the `chat_heartbeats.chat_id` foreign key.

## Message part buffer

The message part buffer is a global, scoped to a single replica, in-memory store of streaming message parts for each chat. Whenever an LLM API call returns a streaming message part, the runner synchronously adds it to the buffer. LLM responses are identified by **episodes**, which are tuples of `(chat_id, history_version, generation_attempt)`.

The buffer maintains a mapping of episodes to arrays of message parts. Each array is capped at 1MB of content, calculated by serializing the parts to JSON and inspecting the size of the resulting strings. If the array is full, attempts to add parts to it return an error.

The buffer exposes the following API:

- `CreateEpisode(chat_id, history_version, generation_attempt)`: creates a new, empty message part array for an episode. May only be called once for a given episode, subsequent calls will return errors. It must be called before adding parts to the episode.
- `CloseEpisode(chat_id, history_version, generation_attempt)`: closes an episode, preventing further parts from being added to it. May be called multiple times for a given episode, subsequent calls will be no-ops. Calling it on a non-existent episode creates the episode and closes it immediately. Concurrent parts of the system may race to create the episode and close it, so creating and closing in one operation prevents race conditions.
- `AddPart(chat_id, history_version, generation_attempt, content)`: adds a message part to the buffer. Returns a predefined error if the episode is not found or the array is full.
- `GetParts(chat_id, history_version, generation_attempt)`: returns the message parts for an episode. Returns a predefined error if the episode is not found.
- `StartModelInvocation(chat_id, history_version, generation_attempt)`: stamps the instant the episode opens its provider stream. Returns a predefined error if the episode is not found or already closed. Episodes that never invoke a model, such as local tool execution batches, are never stamped.
- `ModelInvokedAt(chat_id, history_version, generation_attempt)`: returns the instant stamped by `StartModelInvocation`, or the zero time when the episode is unknown or never opened a provider stream. It must be read before `CloseEpisode`, because closed episodes are garbage collected and reading afterwards races the cleanup loop. The interrupt goroutine reads it just before closing the episode and uses the span between that instant and the interrupt as the interrupted attempt's billable runtime.
- `RecordToolStart(chat_id, history_version, generation_attempt, call_index, started_at)` and `RecordToolCompletion(chat_id, history_version, generation_attempt, call_index, completed_at)`: record when each call occurrence starts and finishes.
- `ToolCompletions(chat_id, history_version, generation_attempt)`: returns when each tool call started and finished.
- `SubscribeToEpisode(chat_id, history_version, generation_attempt)`: returns a go channel that will receive all message parts for the episode. It spawns a goroutine that delivers parts to the channel. It's live until the episode is closed or until a subscriber requests that the channel be closed. Once the goroutine delivers all message parts for a closed episode, it closes the channel and exits. If the episode is already closed at the time of the call, the goroutine delivers all message parts for the episode, closes the channel, and exits. `SubscribeToEpisode` does not return an error if the episode is not found: it waits for it to be created instead.

Closed episodes are garbage collected after at least 15 seconds since they were closed and when they have no active subscribers. The message part buffer maintains a garbage collection goroutine.

Once an episode is closed, a subscriber that does not accept a part within 10 seconds has its subscription channel closed. While the episode is open there is no limit.

## Chat runner

A chat runner is responsible for driving a chat forward by calling the LLM API and executing tools. It is scoped to a single chat and is responsible for committing results through the core state machine. It is also responsible for handling interrupts.

The runner is implemented as a single event loop that listens on a go channel with state updates. The loop does not perform any side effects nor does it query the database by itself. Instead, it spawns goroutines to communicate with the outside world.

State updates processed by the loop come from:

- `chat:update:{chat_id}` pubsub notifications;
- database sync results forwarded by the runner manager;
- goroutines notifying the loop after applying core state machine transitions (fast path to avoid waiting for pubsub notifications); and
- right after being spawned, from a single database call the runner makes to fetch the initial state of the chat.

The runner is responsible for subscribing to the `chat:update:{chat_id}` pubsub channel. During bootstrap, it must first subscribe to the channel and then fetch the initial state of the chat from the database to avoid missing any updates.

### Lifecycle tracing

The runner owns a `chat_turn` trace span for each turn it runs, implemented by `runnerTurnSpan` in `turn_trace.go`. The span and the stages inside it are emitted through `chatloop.StageTracer`, which produces an OpenTelemetry span and an observation on the `coderd_chatd_stage_duration_seconds{stage, scope, chat_kind}` histogram from a single `End` call, so wherever both exist the trace and metric durations cannot disagree. The stages that are the provider's work on a model (`stream` and `provider_attempt`) are observed a second time on `coderd_chatd_model_stage_duration_seconds{stage, provider_type, chat_kind, model}`, the only stage family that carries the model, so the series count scales with the number of models only where the model explains the duration. Only turn-scoped stages are observed on the model family; background model calls appear in `coderd_chatd_stage_duration_seconds{scope="background"}` without a model. Per-model time to first token is `coderd_chatd_ttft_seconds`, which observes the same elapsed time as the `time_to_first_token` stage. Failed windows are observed like successful ones, except `time_to_first_token` and `chat_turn`: a `chat_turn` is observed only when its turn completed, so the histogram measures how long a reply takes, and every other outcome is on the span only. Every closed turn, whatever its outcome, is counted once in `coderd_chatd_turn_outcomes_total{outcome, chat_kind}` with the same value as its `turn_outcome` attribute. Tracing is enabled by the `TracerProvider` server option. A nil provider disables spans without disabling the histogram. The stage metric families are registered only when the `chat-stage-metrics` experiment is enabled; spans are emitted either way.

`chat_turn` is a standalone trace root. The HTTP request that triggered the turn ran on a different goroutine, and often a different replica, from the worker that runs it, and no trace context is persisted with the message, so there is nothing to parent the span to.

#### Turn span lifecycle

One `chat_turn` span covers one prompt, not one runner. A runner keeps ownership of a chat across queued-message promotions, and runners are also spawned for abandon, interrupt, and timeout tasks that run no turn, so the span is started lazily by the first generation task and replaced when the turn finishes.

- Start: every iteration of the generation loop calls `Ensure` with its task ID, which returns a context parented to the current turn and a `turnToken` identifying it, and records the task as holding the turn. When no turn is current, `Ensure` starts one with its start timestamp backdated to the trigger time and records an `acquisition` stage from that instant to now, covering the time between the trigger and a worker picking the chat up. The trigger time is the latest of the last user prompt's `created_at`, the `created_at` of a dynamic tool's result message after that prompt, and the chat's `compaction_requested_at`. A turn started by `/compact` is therefore anchored at the request, and a turn resumed by submitted tool results at the result message. A chat with neither a user prompt nor a compaction request has no trigger time, and its turn opens at now with no `acquisition` stage.
- Stale trigger: the anchor always follows the anchor of the previous turn on the same runner. A trigger at or before it opens the turn at now with no `acquisition` stage and is counted under `coderd_chatd_stage_anomalies_total{reason="stale_anchor"}`.
- Takeover: a runner that acquired its chat from an owner whose heartbeat went stale (`spawnRunnerRequest.TakenOver`) opens its first turn at now with no `acquisition` stage, so the previous owner's work is not reported as pickup delay. The flag is also set when the owner of a chat in `requires_action` died before the results arrived, so that turn records no `acquisition` either.
- Newer prompt: if `Ensure` is called on the current turn with a trigger after that turn's trigger, it closes that turn and opens a new one for the newer prompt. The closed turn is `abandoned` unless the task that ran it records an outcome before releasing it (see Emission below). A trigger that lands while the previous turn is still running keeps its own trigger as the anchor.
- Invalidate: `Invalidate` records an outcome and an error for the open turn. The first call is kept, and a call after `Complete` is ignored: the finishing transition has committed, so a later failure in the same step does not change the outcome. A step whose `FinishError` transition commits, including a step that fails closed, records `error` with the failure. Every other failed step records nothing. A failure the task runner retries keeps the same trigger, so the retry's `Ensure` continues the same turn. A step that exits with an expected, non-retryable error (a fence or history mismatch), or whose task context is done, leaves the turn open for the interrupt task, a newer prompt's `Ensure`, or runner exit to close. A step that commits after a stop has committed but before the runner cancels its task fails the fence check this way, and the interrupt task then closes its turn as `interrupted`.
- Interrupt: the interrupt task confirms the chat is `interrupting`, then invalidates the open turn as `interrupted` before `FinishInterruption` commits, so a queued prompt the commit promotes cannot close it first. `OpenToken`, like `Ensure`, returns the zero token once the task's context is done, so a canceled interrupt task cannot mark a turn its successor opened. After the commit, including a commit whose `Update` call reported an error, it settles the turn and records the promoted prompt's `queue_wait`; settling closes the turn even when no generation task holds it, for example when the interrupt lands between two steps. `interrupted` therefore means an interrupt request stopped the turn: a user or API client stopping the chat, or a parent agent calling `interrupt_agent`.
- Complete: after the `FinishTurn` or `EnterRequiresAction` transition commits, the generation step calls `Complete`. This marks the turn finished but leaves the span open. A chat waiting in `requires_action` is therefore outside any turn; the generation resumed by its tool results opens a new one.
- Settle: when the step returns to the generation loop, after the step's own `generation_step` stage has ended, the loop calls `Settle`, which closes a finished or invalidated turn. Closing in two steps ensures the finishing step is counted inside the turn.
- Emission: closing a turn fixes its end time and stops `Ensure` from joining it, but its span is emitted only once every task that joined it has called `Release`. `runTask` calls `Release` after the task's function returns, so every stage the task started has ended by then. A closed turn that no task holds, such as one the interrupt task settles after its generation task exited, is emitted at once.
- Promotion: a promoting transition (`FinishTurn`, `FinishInterruption`, `DeliverSteerMessages`, a message sent to an errored chat, or `PromoteQueued`) returns the first promoted message's queued `created_at`. After the transition commits, its caller passes that time to `recordQueueWait`, which records a standalone, turn-scoped `queue_wait` stage from it to now. Editing a queued message does not change its `created_at`, so `queue_wait` includes time the message spent under edit. The promoted message's `created_at` is the promotion time, so the next `Ensure` opens the promoted turn there and records its `acquisition` from it.
- Next prompt: if a new prompt starts a generation task while a finished or invalidated turn is still open, `Ensure` closes the old turn first and then opens a new one.
- Runner exit: after waiting for its tasks, the runner closes the current turn and emits every turn not yet emitted, as `abandoned` unless the turn finished or was invalidated. This covers server shutdown and loss of ownership, whose canceled tasks record no outcome. When a replica hands a chat off during shutdown, the time between that close and the next owner's pickup is in no turn.

When the span is emitted it ends at the turn's end time and carries exactly one `turn_outcome` attribute: the outcome `Invalidate` recorded when there is one; otherwise `completed` for a turn `Complete` marked finished, and `abandoned` for a turn closed before it finished. Only an `error` turn's span ends with an error, the failure that stopped it, so the trace root reports error status only for real failures. `interrupted` and `abandoned` turns leave the status unset; `turn_outcome` says why they closed.

The runner cancels the active task and spawns its replacement without waiting for the old goroutine to exit (see [Event processing](#event-processing)), so an old task can still be unwinding while the new one calls `Ensure` and replaces the turn. Each task carries the `turnToken` returned by its own `Ensure` call, and `Complete`, `Invalidate`, and `Settle` act only on the turn that token identifies, until that turn is emitted. A stale task therefore cannot close the turn that replaced its own, and an outcome it records while unwinding reaches its own turn: a `FinishTurn` that commits and publishes a promoted prompt before the finishing task calls `Complete` still counts the turn as `completed`, because the finishing task holds the turn until it returns. These late outcomes are accurate because `Complete` and `Invalidate` follow a committed transition, and the task fences reject transitions from a task that was replaced. A task canceled before its `Ensure` call gets the zero token, which no turn matches, so it cannot join a turn its replacement opened, and a task canceled after `Ensure` records no outcome. A message edit is a newer prompt: the replacement task's `Ensure` closes the edited turn, which is emitted as `abandoned`. A stage of the old task that ends after its turn closed keeps its own end time, so its span can extend past its `chat_turn` parent's end.

Known limitations of the step and interrupt ordering:

- A turn left open by a step that recorded nothing, such as one that exited on a fence mismatch, stays open until the interrupt task, a newer prompt's `Ensure`, or runner exit closes it, so its span covers that wait. When the next task has the same trigger, it continues the same turn instead.
- An edit sent while the chat is `interrupting` closes the stopped turn as `interrupted` when the interrupt task marks it first, and as `abandoned` when the edit's generation task opens its turn first. Which one runs first depends on the runner's scheduling.

Work detached from the turn, such as title, summary, and status label generation, runs on a context with the span context stripped and `scope=background`, so its stages start their own trace roots and are separable from turn-scoped stages in the histogram.

#### Stages

Every stage carries `scope` (`turn` or `background`) and `chat_kind` (`root` or `subagent`) as metric labels and span attributes; `chat_kind` is empty for stages recorded without a known chat. `turn` is latency attributable to a prompt: the stages inside the prompt's `chat_turn` span, and its `queue_wait`, which is recorded before the turn opens as a standalone span. `background` is work detached from the turn. `withStageIdentity` puts the scope and chat kind on a context. Once the model is resolved, the spans of the stages that run on it also carry `provider`, `provider_type`, `model`, and `reasoning_effort` from `chatloop.StageModel`: `generation_step`, `prepare` (stamped when preparation resolves the model), `stream`, `time_to_first_token`, `provider_attempt`, `thinking`, and `tool_call`. `compaction` carries the model that runs the summary. `chat_turn`, `acquisition`, `queue_wait`, `mcp_connect`, `commit`, and `retry_backoff` carry no model attributes; a turn can use more than one model, so read the model from its child spans. `provider` is the model's wire protocol (`Model.Provider()`). Of these only `provider_type` and `model` are metric labels, and only on `coderd_chatd_model_stage_duration_seconds`. `provider_type` is the configured type of the model's AI provider (`bedrock`, `azure`, ...), the same value the AI Gateway metrics report under that label; the `provider` label on the pre-existing chatd metrics is the wire protocol the client speaks and differs from it for Bedrock and the OpenAI-compatible provider types. Like the AI Gateway and pre-existing chatd families, no chatd stage metric carries an organization label.

The histogram observes `chat_turn`, `queue_wait`, `acquisition`, `mcp_connect`, `stream`, `time_to_first_token`, `provider_attempt`, `tool_call`, `commit`, and `retry_backoff`. `generation_step`, `prepare`, `thinking`, and `compaction` are span-only.

Live stages wrap a section of code and end when it returns:

- `generation_step`: one iteration of the generation loop, from loading state to applying a transition. It carries `generation_action`; the attempt number is carried by the `commit` stage inside it, which observes it after the step increments it.
- `prepare`: generation preparation, including model resolution and tool assembly.
- `mcp_connect`: connecting to the configured MCP servers, inside `prepare`. The span carries the number of servers that connected and that failed, and is marked errored only when none connected.
- `provider_attempt`: one HTTP round trip to the model provider, emitted by the transport, so a retried request produces one stage per attempt. It ends when response headers arrive and is marked errored for HTTP status 400 and above.
- `stream`: the provider stream, from opening the request to consuming the last part.
- `time_to_first_token`: nested in `stream`, from opening the request to the first streamed output part, including block start markers such as `text_start`; warnings and finish parts do not close it. The span is emitted for every attempt, but only a window closed by an output part is observed on the histograms. A failed attempt, including one whose first part is an error part, ends the span with the error and records no observation, as does a stream released before any output part arrives. A silence timeout before the first part is recorded as the span's error.
- `retry_backoff`: the wait before retrying a failed LLM API call.
- `tool_call`: one per local tool call that runs, started in `chatloop` just before the tool runs and carrying `tool_name`. Calls that never run record no stage: calls to an inactive or unknown tool, calls rejected by the exclusive-tool policy, and calls denied by a pre-tool-use hook. The tool runs on the stage's context, so its own spans nest under it. The span ends in error when the tool fails to execute (a `Run` error or panic) or returns an error result to the model. The `advisor` tool's nested model call runs through `GenerateAssistant` with `ModelCallStage` inside its `tool_call`, so it records a `model_call` stage, not `stream` or `time_to_first_token`.
- `commit`: the `CommitStep` transaction.
- `compaction`: a compaction pass.

Reconstructed stages are recorded after the fact from timestamps captured elsewhere:

- `acquisition` and `queue_wait`: described above.
- `thinking`: one per reasoning part, from the part's start to its completion timestamp in the persisted step.

#### GenAI semantic conventions

Three stages are also GenAI operations, and their spans follow the OpenTelemetry GenAI semantic conventions (semconv v1.41.0, the last core release that ships them) so tracing backends can attribute model usage without custom mapping. `genai.go` in `chatloop` owns the mapping.

- `chat_turn` is named `invoke_agent coder` and carries `gen_ai.operation.name=invoke_agent` and `gen_ai.agent.name=coder`. It starts before the turn resolves a model, so `gen_ai.provider.name` is added through `runnerTurnSpan.SetProvider` as soon as `prepare` resolves the turn model, before later preparation steps that can fail.
- `stream` is named `chat {model}`, has span kind `CLIENT`, and carries `gen_ai.request.stream=true`. It is started with `StartWithModel`, so the name, `gen_ai.provider.name`, and `gen_ai.request.model` are set at creation, where head samplers see them. Before the stream opens it records the request's output token limit and temperature. After the stream is consumed, it records the response ID, the finish reason the provider reported (omitted when it sent none or an unclassified one, and kept when the loop rejects the response, since the span status and `error.type` describe the failure), and token usage. `gen_ai.usage.input_tokens` adds cache reads and cache writes to fantasy's `InputTokens`, which excludes them, because the conventions count them as input. `gen_ai.provider.name` maps the configured provider type to the conventions' well-known values, such as `aws.bedrock` for the `bedrock` type, and passes other types through. The cache breakdown is recorded only when nonzero, because the OpenAI-compatible client never reports cache writes. For Anthropic, fantasy reports the first internal iteration's input counts (context occupancy), so responses that ran provider tools undercount billed input; the docs page states this.
- `tool_call` is named `execute_tool {tool}` and carries the tool name, call ID, and `gen_ai.tool.type`: `function` for built-in tools and `extension` for every other tool. It is started with `StartTool`, so the name and these attributes are set at creation. A tool that returns an error result instead of a `Run` error, as MCP clients do for an unreachable server, ends its span with `error.type=tool_error`; the result text is not recorded.
- `model_call` covers model calls outside the assistant stream and is also named `chat {model}`. `StageTracer.TraceModelCalls` wraps every model from `resolveModelCall`, innermost, so each non-streaming `Generate` or `GenerateObject` attempt (titles, status labels, chat summaries) records one span, including the usage of an object that fails to parse. It reads the response ID from OpenAI Responses metadata and sets `gen_ai.output.type=json` on `GenerateObject` only for the native OpenAI client, the one client whose default object mode sends a JSON schema rather than forcing a tool call. Compaction records one per summary stream through `GenerateCompactionOptions.Stages`. It has no histogram, so the `stream` histogram still measures assistant streams only. The advisor's `GenerateAssistant` call sets `ModelCallStage`, so it records a `model_call` span under the advisor tool span instead of `stream`.

The span name follows the operation, so every stage span carries a `stage` attribute with its stage name, the same value as the histogram's `stage` label. Read the stage from that attribute, not from the span name. The pre-existing attributes (`chat_id`, `provider`, `model`, `tool_name`, ...) stay on the spans.

`withStageIdentity` also puts a `chatloop.ChatIdentity` on the context, built from the chat row: the chat, owner, organization, workspace, parent chat, and root chat IDs. The three GenAI spans record it as `gen_ai.conversation.id`, `user.id`, and `coder.*` attributes, so each model call can be attributed to a user without joining other data. A turn takes the identity when it opens, so a workspace the turn creates appears on spans from the next turn. A failed stage span also records `error.type`, the classified error kind.

### Event shape

Every event that the runner loop processes has the following shape:

```go
{
  WorkerID *string,
  RunnerID *string,
  SnapshotVersion int64,
  HistoryVersion int64,
  GenerationAttempt int64,
  Archived bool,
  Status string,
}
```

### Local state

The runner maintains the following local state:

- latest processed event's `SnapshotVersion`;
- latest processed event's `HistoryVersion`;
- latest processed event's `GenerationAttempt`;
- latest processed event's `Status`;
- its own `WorkerID` and `RunnerID`.
- a list of goroutines it has spawned to perform side effects, each identified by a unique ID, together with cancellation handles and go channels that the goroutines use to notify they have finished.
- the ID of the currently active goroutine, if there is one.

### Event processing

The main idea behind the event processing logic is that a chat's status and its history version determine the work that the runner should be performing at any given time. Let's go through an example:

1. A chat's status is `running`, and history version is `42`. The runner is calling the LLM API or executing tools using the message history identified by `42`.
2. The runner sees an event with chat status still `running`, but history version changed to `46`. The runner should still be calling the LLM API, but it should be using the message history identified by `46`. So if the runner sees that it has an active goroutine doing work on `history_version=42`, it should cancel that goroutine, and spawn a new one to do work on `history_version=46`.
3. Then if the history version is still `46`, but the status changed to `interrupting`, the runner should cancel the active goroutine, and spawn a new one to handle the interrupt on the core state machine level - that is, submit the `FinishInterruption` transition.

The runner processes one event at a time. We call processing an event a **loop iteration**. For each event, it does the following things in order:

1. If the event's `SnapshotVersion` is less than or equal to the runner's latest processed event's `SnapshotVersion`, ignore the event and stop.
2. If the event's `WorkerID` is not the runner's `WorkerID`, or the event's `RunnerID` is not the runner's `RunnerID`, send a cleanup request to the runner manager, and stop.
3. If the event's `HistoryVersion` is equal to the runner's latest processed event's `HistoryVersion`, and if the event's `Status` is equal to the runner's latest processed event's `Status`, stop.
4. If the event's `HistoryVersion` is greater than the runner's latest processed event's `HistoryVersion`, or if the event's `Status` is different from the runner's latest processed event's `Status`, cancel the currently running goroutine if there is one, remove its ID from the active goroutine ID, and continue to the next step. Do not wait for the goroutine to finish.
5. Iterate through the goroutine list and remove all goroutines that have finished. This will likely not include the goroutine that may have just been cancelled: that's okay, a future loop iteration will clean it up.
6. If the event's `Archived` is `true` (core state machine is in `XW`, `XE0`, `XE1`, or `XE1P`), spawn a goroutine to abandon the chat, mark it as active, and stop. We call this the **abandon chat goroutine**.
7. If the event's `Status` is `running` (`R0`, `R1`, or `R1P`), spawn a goroutine to call the LLM API and execute tools, and mark it as active. We call this the **generation goroutine**.
8. If the event's `Status` is `interrupting` (`I0`, `I1`, or `I1P`), spawn a goroutine to handle the interrupt, and mark it as active. We call this the **interrupt goroutine**.
9. If the event's `Status` is `requires_action` (`A0`, `A1`, or `A1P`), spawn a goroutine to wait for the dynamic tool timeout to pass, and mark it as active. We call this the **dynamic tools timeout goroutine**.
10. Otherwise, spawn an **abandon chat goroutine** and mark it as active.

After stopping, the iteration updates the runner's local state to the event's values, unless it ignored the event because of a stale `SnapshotVersion`.

### Runner gouroutines

The runner spawns goroutines to perform side effects. There are 4 kinds: **generation**, **interrupt**, **dynamic tools timeout**, and **abandon chat**.

Goroutines perform core state machine transitions. The goroutines are spawned knowing their intended history version, chat status, and runner ID. Whenever they access the database, either for reading or writing, they must lock the chat and ensure that values in the database match the intended values. If they do not, they must exit to prevent performing stale work and applying stale transitions.

Locks are paramount: goroutines must not mix database reads from states with differing history versions, statuses, or runner IDs. However, locks must not be held for extended periods of time, such as during calling the LLM API. They must be obtained only for database operations.

In addition to database locks, each goroutine must also obtain a local, in-memory lock scoped to its intended `history_version` and `status`. In case 2 goroutines with the same intended values are ever active at the same time, this lock prevents them from racing with each other.

Goroutines described in this section may only exit in controlled ways. If they encounter an unexpected error, they must retry the operation they were meant to perform. Retries are not limited, but are governed by bounded exponential backoff.

Expected exit conditions include, but are not limited to:

- successful completion of the operation the goroutine was meant to perform;
- stale fence failure;
- context cancellation;
- chat deleted.

Retriable conditions include, but are not limited to:

- database connection error;
- LLM API request error, with the exception of hitting the generation attempt limit, which is considered to be a successful completion of the operation the goroutine was meant to perform.

#### Generation goroutine

The generation goroutine is responsible for calling the LLM API and executing tools. It is spawned when the event indicates the core state machine is in `R0` or `R1` (status is `running`).

It inspects the chat's message history, and decides what's the next step to take. The result of that step is the application of one of the following core state machine transitions:

- `CommitStep`: applied when an LLM API call returns a response.
- `FinishTurn`: applied when the chat processing logic determines that there's no more work to do for the current message history (no pending tool calls, user message is not the last message in the history, etc.).
- `FinishError`: applied when the LLM API call fails and the retry limit is reached, determined by the `generation_attempt` value.
- `EnterRequiresAction`: applied when there are pending dynamic tool calls.
- `DeliverSteerMessages`: applied when `steer` messages are queued before an assistant LLM API call. The step then ends without the call.

The retry limit is the `CODER_CHAT_MAX_GENERATION_RETRIES` deployment option (25 by default). When an attempt fails with a retryable error and `generation_attempt` exceeds the limit, the goroutine applies `FinishError` instead of retrying, so the default allows 26 attempts. A non-retryable error applies `FinishError` immediately. Because `generation_attempt` resets whenever `history_version` changes, the limit counts consecutive failed attempts since the last history change, and every committed step restores the full budget. Advisor calls and the background generation of chat titles, summaries, and turn status labels retry through `chatretry` with the same limit. Each of those calls has its own budget, which `generation_attempt` does not track. An advisor call that runs out of retries returns an error tool result, and background generation that runs out leaves the chat status unchanged.

The step limit is the `CODER_CHAT_MAX_STEPS_PER_TURN` deployment option (1200 by default). A step is one committed assistant response; compressed compaction and clear messages do not count. The count starts after the latest user message that is not model-only, so hook context and replayed compaction input do not restart it. After the tool calls requested by the last response have run, the goroutine checks the count, and once it reaches the limit, the goroutine finishes the turn the way it finishes a completed one instead of calling the LLM API again. The chat shows no error and gets no final assistant reply. With lifecycle hooks enabled, that finish dispatches the `stop` hook first, and a `stop` response with model context can continue the turn once, so a turn can exceed the limit by one response.

The generation goroutine also applies the `RecordGenerationAttempt` transition every time before calling the LLM API. It may apply this transition multiple times in case of retries. Before each assistant LLM API call, it first applies `DeliverSteerMessages`. Compaction calls don't apply it. When an LLM API call fails with a retryable error and the goroutine will retry after a backoff, it applies `RecordRetryState(payload)` with the retry payload that should be sent to clients.

When receiving streaming message parts from the LLM API, the generation goroutine adds them to the [Message part buffer](#message-part-buffer) in real time. Whenever it starts a new generation attempt, it must start a new episode in the buffer, and mark it as closed when the attempt is finished; either because the LLM API call returned a response, or the attempt was cancelled. If `AddPart` returns an error, the goroutine ignores it. Storing parts in the buffer is best-effort: if the buffer is full, or the episode is closed, the parts are dropped. A stale generation goroutine may keep on adding parts to the buffer until it is cancelled or exits.

Since the runner doesn't wait for goroutines to finish when it cancels them, and spawns new goroutines to perform new work immediately, the runner does not guarantee that any interrupted tool calls are fully stopped before continuing. Tool call interrupts are best-effort.

Tool calls have at least once semantics: if the goroutine executes a tool call, and the replica crashes before the result is persisted, another replica will execute the tool call again later. A graceful shutdown that cancels a tool batch has the same effect: the next worker runs the whole batch again, with the same tool call IDs. The runner ends the task of a shutdown with the cause `errForkTaskReleased` and the task of a new state, such as an interrupt, with `context.Canceled`, so a journaled `coder tool` call of the Bash CLI can tell a rerun from an interrupt. The cause wraps `context.Canceled`, so every check of a cancel reads as before, and the attempt timeout of `runTaskWithRetry` keeps its own cause. Exceptions: the workspace agent runs `execute`, `edit_files`, and `write_file` calls once, unless it restarts, a script `bash` call is never started twice (see `takeOver` above), with fork-nested-subagents a replayed `spawn_agent` call returns the child it created before and a replayed `message_agent` call does not deliver again, with fork-family-messages a replayed `message_family_chat` call does not deliver again, with fork-chat-wakeups a replayed `notify_user` call does not send again or count again toward the hourly limit and returns its first result, because `chat_user_notifications` records it under its tool call ID and marks it sent (only the run that inserted the record sends, a replay of a record that is not marked sent returns an unknown-outcome error without a send because the earlier run may have queued the notification, and the record stays until the chat is deleted), with fork-token-budget a replayed `notes` call that changed a note does not change it again, with fork-child-memory a replayed `edit_memory` call does not apply its edit again (see [Project memory](#project-memory)), and a replayed native `attach_file` or `propose_plan` call gets the file that its first run stored. Future work may include adding a mechanism to ensure at most once semantics.

`storeChatAttachment` stores the file of a native tool call under a UUIDv5 of the chat, the tool call ID and the source path (`forkAttachmentFileID`), so a replay finds the file and takes no second slot of the attachment limit, and two runs at the same time store one file. This needs no experiment. A replay keeps the first content. It reads the workspace file before it stores, so when that file is gone, `attach_file` returns the read error and the chat keeps the stored file. Two cases still store a file on each run. A call without a stable tool call ID, such as a repeated provider call ID, has no key. The `computer` tool names each screenshot by its time, so a replay stores the new screenshot, which is the one the model gets. The recordings of `wait_agent` go through `storeRecordingArtifact`, which has no such key. The limit deletes the row of a file it pushes out, so a replay whose file was pushed out in between stores it again as a new file. `TestForkAttachFileReplayServerStop` stops a server between the stored file and the step commit.

Tools in one batch run concurrently. With fork-tool-ordering, `forkToolDeclarations` in `fork_tool_ordering.go` declares for each built-in tool how a replay behaves (read only, idempotent, deduplicated by tool call ID, or at least once) and how it orders against other calls of the batch (concurrent, serial, or keyed). A keyed tool gives each call an order key, and calls with the same key run in the order the model emitted them, each after the previous one finished, while calls with other keys and unkeyed calls still run concurrently. `message_agent`, `wait_agent` and `interrupt_agent` use the key `subagent:<chat ID>`, so a `wait_agent` after a `message_agent` to the same child waits for the reply to that message. When the earlier `message_agent` to that child failed, `wait_agent` returns an error that names the failure and does not wait. A failed, panicked or canceled call releases its successor. Without the experiment, no tool has an order key and the batch runs as before.

If a turn starts with a user message and there are deleted assistant messages between it and the previous user message, the goroutine sends the workspace agent a cancel request for each unresolved `execute`, `edit_files`, and `write_file` call in the last deleted assistant message. A failed request does not fail the turn.

Parallel tool call results must be inserted in bulk after all parallel tool calls finish in a single `CommitStep` transition so that the generation goroutine only increments `history_version` once, since a change to the `history_version` interrupts the gorotuine. This is consistent with the existing chatd implementation.

Fork context: when a fork experiment that reads prompt rows is enabled (fork-chat-todos, fork-pinned-skills, fork-chat-scratch, fork-chat-recall or fork-token-budget), each step loads the prompt history once, in `syncForkContext`, before the fork checks run. The rows feed the todo snapshot check, the pinned skills check, the chat scratch check, the [recall](#chat-recall-index) check and the `tokenBudgetMessage` request check, and then go to `buildTurnEnvironment` as `generationPrepareInput.PromptRows`, so the turn environment does not load its own. With no fork experiment on, `buildTurnEnvironment` loads the history itself as upstream does. When a fork check commits a message, the step restarts and reloads fresh rows, so the prompt is never built from rows that miss a message the same step inserted; the shared rows are used only by the pass that loaded them, which committed nothing. `memoryIndexMessage` still loads its own rows before the shared one, since it runs first and can commit its own message.

Fork step facts (`fork_step_facts.go`): `buildTurnEnvironment` installs a `forkStepFacts` value on its context and seals it when it returns, so each pass, including each retry of the generation phase, starts with empty facts. While it is live, the fork hooks read each per-chat fact once: the `chatd.chat_subagents` row of the chat and of each ancestor that the worktree walk visits, which `chatWorktree`, `stepSubagentDepth` and `customAgentToolPolicyOfChat` share; the chat's worktree from `chatWorktree`, which the workspace context and the worktree tool binding share; the organization's subagent limits, which `subagentCanSpawn` and the `spawn_agent` description share through `stepSubagentLimits`; and the chat's enabled plugin packs, which pack materialization and every `filterPackResources` call share. A fact of another chat, and every read outside `buildTurnEnvironment`, such as the agent type catalog's, reads live. A lookup that fails is not kept, so a later hook retries it; pack enablement keeps a result only when none of its lookups, including those of the chat's project and ancestors, failed. When a fact changes during a step, the value read at the first lookup wins for the rest of that step, and the next step reads the new value. Tool calls, spawning and capacity admission run after the environment is built, when the facts are sealed, so they read live, and `subagentDepth` and `subagentLimits` keep reading inside the spawn and admission transactions. Every hook of a step reads with the step's context, so each read runs as the same subject and dbauthz checks are unchanged.

The generation goroutine supports:

- chat compaction (automatic and manual, see [Manual compaction](#manual-compaction))
- MCP tools
  - Plugin pack MCP servers (fork-plugin-packs): `pinnedWorkspaceMCPTools` applies `filterPackResources`, so a pack server's tools reach only chats that have the pack enabled, and no chat while the experiment is off. A pack server row's source is its declaring file and server name joined by `#`, and the gate checks that file against the pack's current commit.
  - Unavailable servers (fork-mcp-availability, `fork_mcp_availability.go`): when a selected or admin-required org server does not connect, `forkMCPAvailability` adds a system note to the step's prompt that names it, and the step stores one user-visible notice per turn through the notice path of fork-mcp-schema-compat. A `coder tool` call to a tool of that server gets an error that names the server. The reason is one of four fixed texts, never the server's error. Each step decides again, so the note ends when the server connects, and the compaction prompt leaves it out so that a summary does not keep it. Inline, internal and workspace servers are not covered.
  - Servers left out of one turn (fork-mcp-availability, `fork_mcp_skip.go`): a create, send or edit request can name MCP servers in `fork_skip_mcp_server_ids`. `ForkWithSkippedMCPServers` puts the IDs on the request context, and the helpers that stamp part origins store each one as a `hook-context` part of the user message, which the API never returns. A queued message keeps its parts until it runs. Each step reads the parts of the latest user prompt in `forkSkipMCPServers`, before any MCP server connects, and drops the named servers from the step's enabled org servers. A `force_on` server stays, also when it became required after the message was sent. The step then fills the text of the part, so the model reads one note per dropped server in that message, and a `coder tool` call to a tool of that server gets an error that says the user left it out. A compaction hides that message, so `forkBuildCompactionMessages` copies the parts to the summary row, which stands in for the user prompt until the next one, and drops them from the copies of waiting user messages. A turn that spawns a child agent or messages one with `message_agent` puts its own parts on that message (`forkWithTurnMCPSkips`), so the child and the agents it spawns follow the turn that wrote to it. A message from a later turn has no such parts, and the child gets the server again. A message from `message_family_chat` or a workflow report carries a part without a server ID (`forkKeepingMCPSkips`). When it waited in the queue, which `queued_message_id` shows, it arrived while the chat was busy, and the step reads the parts of the prompt before it. Without a queue it starts a new turn, with the server. A wake-up, a loop tick and an automation run have no such part and always start with the server.
  - Deleted servers (fork-mcp-availability, `fork_mcp_deletion.go`): deleting an MCP server config removes its ID from every chat through a database trigger. The delete handler reads the unarchived chats that selected it in the same transaction, before the delete, and after the commit `ForkNotifyMCPServerDeleted` posts one user-visible notice on each. A new message changes `history_version`, which would cancel and restart a turn, so a chat that is `running`, `interrupting` or `requires_action` gets its notice once it leaves that status. The waiting notices live in memory only: a server that stops before then drops them. The model does not see the notice.
- memory tools (`read_memory`, `save_memory`, `delete_memory`, and `edit_memory` with fork-child-memory) for root chats in a project, and for child chats with fork-child-memory, see [Project memory](#project-memory)
  <!-- TODO(f0ssel): add `consolidate_memory` to this tool list. -->
- TODO(human): `manage_automations` (`create`, `list`, `disable`, `delete`) in root chats that are not archived, that no automation created, and that are not in plan mode, while the chat-automations experiment is on for the owner. It acts as the chat owner and reaches only the schedules that target its chat; its changes are audited as the owner with the chat ID.
- TODO(human): `manage_automations` also has `list_event_types`, `subscribe` and `unsubscribe`. They reach the chat's MCP servers as the owner; `subscribe` polls once from now, then creates an `mcp_event` automation and its poll subscription in one transaction.
- TODO(human): on a deployment with a public https access URL, `subscribe` prefers webhook delivery when the event type offers it: it creates the automation with a pending subscription and its secret, then calls `events/subscribe`, and falls back to poll on `CallbackEndpointError`. Delete and disable unsubscribe a webhook subscription.
  - Lost answers (`fork_subscribe_lost.go`): only a JSON-RPC error of the server is a refusal. When `events/subscribe` gets no valid answer, the server may hold the subscription, so Coder deletes the pending automation, does not poll instead, and the error tells the model to run `list` before it subscribes again.
- subagents (`spawn_agent`, `wait_agent`, `message_agent`, `interrupt_agent`, `list_agents`, `list_subagent_models`)
  - `search_chats` (fork-chat-todos) finds chats the chat owner can read with the chat list search syntax, top-level chats only, pinned first, paginated. `wait_agent` gains an `include_tool_calls` option that returns the child's last tool calls, 1 to 20, oldest first.
  - Other fork tools that `appendForkTools` adds when their fork experiment is enabled: `run_workflow` and `await_workflow` (fork-workflows); `todo_write`, `todo_read`, `read_chat_transcript` and `search_chats` (fork-chat-todos); `schedule_wakeup`, `wait_for_events` and `notify_user` (fork-chat-wakeups); `recall_memory` (fork-chat-recall); the blocking descendant and the async root `ask_user_question` (fork-nested-subagents); the isolation spawn wrappers and isolation report (fork-subagent-isolation); `view_image` (fork-view-image); `save_chat_file` (fork-chat-stored-files); and `list_workspaces` and `request_workspace` in root chats (fork-workspace-reuse).
  - Fork-workflows saved workflows: `appendForkTools` also adds `list_workflows`, which reads `chatd.saved_workflows` as the chat owner through dbauthz. Without `name` it lists the owner's personal workflows in the chat's organization and the organization workflows that the owner can read, each with its tier, a description cut to 300 bytes and whether it has an args schema, in pages of at most 12 KiB of entries with a `next_offset` for the next `offset`, so the generic tool result truncation never cuts the JSON; a personal workflow hides an organization workflow of the same name. With `name` it returns that workflow's full description, args schema and phases in at most 15 KiB: when they do not fit, it cuts the description, then leaves out the phases, then the args schema, and says so in `note`. `run_workflow` takes `name` instead of `script` or `script_path`, loads the personal workflow of that name, else the organization one that the owner can read, and checks `args` against its args schema before the run starts, using the raw tool input so the out-of-range number check runs on the exact input; `args` itself is capped at 64 KiB, the script cap, for an inline and a named run alike. No tool creates, changes or deletes a saved workflow.
  - Fork-workflows tool handling: a workflow step child gets the server-run `workflow_report` tool, a valid call ends the step's turn through the stop-tools hook, and the dynamic tool parsers treat `workflow_report` calls as server-side only for step chats (child chats carrying the fork's run label), while every other chat keeps the upstream caller-supplied behavior for that name.
  - <!-- TODO: the `phase()` workflow built-in. Document it in the fork-workflows tool list: it records the current phase of a run, tags the steps that start after the call, and journals the phase state so the run API and a resume see it. The phase fields of a live run sit under the run mutex: writes take the lock; the unlocked reads on the script goroutine (finish, startStep, phasesSnapshot) are safe because only the script goroutine writes. -->
  - Nested subagents (fork-nested-subagents): non-root general chats get the subagent tools below the maximum depth, and the subagent tools act on direct children only.
  - The Task tool (fork-task-tool, `fork_task_tool.go`): a `Task` tool that carries Cursor's Task schema, so a model trained on Cursor calls it unchanged. `appendTaskTool` appends it after the spawn wrappers, so it holds the turn's own `spawn_agent`, `wait_agent` and `message_agent` tools and runs every call through them, keeping their wrappers: the model resolution of `fork_spawn_model.go`, the replay safety of `fork_spawn_replay.go`, and the isolation and stored-type wrappers. The tool is offered only when the experiment is on, the chat's mode can spawn subagents, the turn actually has `spawn_agent`, and no dynamic, MCP or client tool already owns the name `Task`; otherwise the tool list keeps exactly upstream's tools.
    The schema is Cursor's: `prompt` (required), `description`, `subagent_type`, `readonly`, `model`, `run_in_background` and `resume`. `description` becomes `spawn_agent`'s `title` and `prompt` is passed as it is. `subagent_type` `generalPurpose` maps to `general`, `explore` stays, and any other name goes to `spawn_agent` as it is, so a custom agent type from `fork-agent-definitions` resolves unchanged and an unknown name returns `spawn_agent`'s error that lists the valid types. `readonly` true maps to `explore` when no `subagent_type` is given, and refuses the call when it conflicts with a writing one. `model` is passed to the wrapped `spawn_agent`, so it resolves like `spawn_agent`'s and needs `fork-agent-definitions`; without that experiment `Task` refuses the field instead of silently dropping it. `run_in_background` true returns the spawn result, which names the child chat ID, at once; false or absent runs the turn's `wait_agent` on that child and returns its final reply. `resume` is the chat ID of an earlier child: `Task` sends `prompt` to it through the turn's `message_agent` and then waits, unless `run_in_background` is true. The tool is billed as parent-side orchestration like the subagent tools, so a `Task` call adds no billed subagent call of its own (`subagent_catalog.go`).
  - The descendant `ask_user_question` (fork-nested-subagents): a non-root chat that is not an explore subagent gets a blocking `ask_user_question` that records the question in `chatd.chat_descendant_questions` and ends the turn; the answer is the next user message. `wait_agent` reports `needs_input` while a child's question is unanswered and waits for the answer when called while it is pending. That wait listens on the child's state channel, which every committed transition publishes, and rereads the question on each notification. A 5 second fallback tick covers a lost notification.
  - Secret answers (fork-nested-subagents): `withSecretAnswers` wraps a descendant chat's tools, so `execute`, `write_file` and `edit_files` input get the value in place of `{{secret:<tool call ID>}}`, and every tool output, metadata and error shows the placeholder instead of the value. The scrub finds only the encodings it knows, with up to four layers of JSON escapes: it does not fully catch a shell-quoted value under two or more JSON layers, or a value that a command transforms in another way, such as base64 or reversed text. While the chat holds secret answers, it also stores no chat file, because everyone who may read the chat can see and download its files: `attach_file` does not run and returns an error that suggests giving the user the workspace path, and every other call runs with a `secretFileGuard` on its context. `stopAndStoreRecording` checks that guard through `forkSecretRecordingWithheld`, so a `wait_agent` call stops the child's desktop recording without storing the recording or its thumbnail, and the result gets a `recording_withheld` note. A `bash` script follows the rules of the script path above, and `ask_user_question` names `bash` instead of `execute` in its description and status text when the turn has the CLI.
    The output of a watched process (fork-chat-wakeups) gets the same scrub on its way to the chat. `ReportChatProcessEvents` scrubs the lines and the exit tail that an agent reports before it stores them, with one read of the answers per chat and report through `ForkSecretAnswerScrubber`. `registerProcessWatch` scrubs the tail of a process that already exited when its watch is made, and `deliverEventsWakeup` scrubs the command, lines and tail of each fired process watch before they reach the wake-up prompt, with one read per pass, because the agent reports the command after the placeholder was replaced. `processWaitEvents` scrubs that command with one read before `wait_for_events` stores it in the spec of each process watch and returns it to the model. A failed read never fails the report, the watch or the delivery: the error is logged, the event keeps its exit code and match count, a fixed note stands in for the output, and the command is withheld. Rows stored before this scrub keep their output as it was. The wake-ups API returns the command of a stored spec as it is, without a read of the answers, so a watch stored before this scrub keeps its command in clear text until its wake-up is deleted, 30 days after it completed or was canceled. In output cut to a tail, the scrub replaces a fragment of a value that holds at least its first or last 8 bytes; a shorter fragment is not caught.
  - Chat todos (fork-chat-todos): `todo_write` replaces the whole list stored in `chatd.chat_todos` and `todo_read` returns it, both with the list's `version`; `read_chat_transcript` pages through this chat's messages, a subagent chat's, or any other chat its user can read, including messages compacted out of context; each `list_agents` entry gains a `todos` field; and when the prompt no longer shows the current todos, including after compaction, the fork context sync appends a model-only message with a snapshot of them. A step with fork context reads the prompt history once, in `syncForkContext`, and those rows also feed the pinned skills and context budget checks and `buildTurnEnvironment` (see the fork context note above the tool list).
  - Plugin packs gating (fork-plugin-packs): `filterPackResources` drops pinned resources of installed packs under `~/.coder/plugins/<name>/` unless the pack is enabled for the chat's usable project, the chat, or one of its ancestors, minus the packs the chat or an ancestor turned off. The prompt builder, the context resource listing, `spawn_agent`'s custom agent types and the agent type catalog all apply it, while `DriftHash` still covers every pack on the workspace.
  - Plugin packs materialization (fork-plugin-packs): after the first-turn context pin, `buildTurnEnvironment` calls `materializePluginPacks`, which writes each enabled pack that the agent does not already hold at its current commit into `<home>/.coder/plugins/<name>/`, through its own agent connection without the chat headers so the writes stay out of the chat's git changes. The pass is bounded to 10 seconds and writes up to 16 of a pack's files at once, each write bounded to 2 seconds and tried up to 3 times; the `.coder-pack-commit` marker (pack ID and commit) is written last, the (agent, pack) marker is remembered in memory, and the pass never fails the turn. Each chat with the pack enabled re-pins its context on each turn that the agent's push has marked dirty after the pack reached the agent, until it pins an agent snapshot received after the pack was written. `filterPackResources` also drops rows whose `SKILL.md`, agent file or manifest the pack's current commit no longer has.
  - Glob-scoped Cursor rules: agents push `.mdc` rules with `globs` as instruction files only after `PushContextStateResponse.fork_glob_rules`; `contextResourcesToPrompt` keeps them out of the always-on `<workspace-context>` block, and `buildTurnEnvironment` appends a rule's body to that block on each step whose prompt history has a `read_file`, `write_file` or `edit_files` path that matches a glob relative to the rule's project root (`fork_scoped_rules.go`).
  - Plugin packs cleanup (fork-plugin-packs): when the server holds a pack for the agent that the chat does not enable, `materializePluginPacks` takes the union of enabled packs over the workspace's non-archived chats and empties the `.coder-pack-commit` marker of each pack none enables. Once per agent, when a pass has packs to write or stale packs to clear, it also sweeps `~/.coder/plugins` for packs written before a restart and empties their markers, and the workspace agent does not start MCP servers of a managed pack whose marker is missing or empty.
  - Pinned skills (fork-pinned-skills): `chatd.chat_pinned_skills` stores the pins, the pinned skills routes read and replace them, and `syncForkContext` appends a model-only message when the prompt does not show the current pins, including after compaction. A chat with no pins renders the constant `(none)` list without loading skill bodies, and a compacted prompt gets that empty list once too.
  - Chat notes (fork-token-budget): the `notes` tool lists, reads, writes, appends to and deletes the notes of its own chat in `chatd.chat_notes`, keyed by chat and path. A note holds 16384 bytes at most, which a table check enforces, and a chat keeps 20, which the insert enforces. Plan-mode turns, explore subagents and read-only custom agent types do not get the tool, and no other chat can read the notes. Notes survive compaction, so `checkpoint.md` carries the chat's goal, decisions and next steps across it. Each `write`, `append` or `delete` call with a tool call ID records a row in `chatd.chat_note_calls` (`id` = the tool call ID, `chat_id`, `path`, the result: `bytes` and `updated_at` of the written note or `deleted`, and `created_at`) in the statement that changes the note, and that statement changes nothing when the row exists. A replayed call (see the at least once note in [Generation goroutine](#generation-goroutine)) finds its row before it runs and returns the recorded result, so an append adds its line once and a replayed write or delete does not undo a later call of the batch. When two runs of one call both miss the row, because a takeover left the earlier run going, the second statement fails on the row's primary key and rolls back, and that run looks up the row again and returns its result. The same statement deletes the chat's rows older than a day, and the rows cascade on delete of the chat.
  - Chat history (fork-token-budget): the `chat_history` tool splits its own chat into context windows at the anchor rows of the compaction and clear boundaries, and lists them, lists or searches the messages of a window, and reads one message or one part of it in slices. It reads only rows that both the user and the model see, skips its own calls and those of `read_chat_transcript`, and never reaches past the latest clear. Each result holds 16 KiB at most. The same modes as `notes` go without it. It applies the result replacement and search exclusion described above from one journal read per action. `read_chat_transcript` includes nested `chat_history` filtering only with `fork-token-budget`.
  - Viewing images (fork-view-image, `fork_view_image.go`): `view_image` reads a workspace file through the agent connection and returns it as a media tool result. It detects the type by content and accepts PNG, JPEG, GIF and WebP, and `imageComplete` rejects a truncated or damaged file by its structure (PNG chunk CRCs, JPEG and GIF end markers, WebP chunks that fit in the file and hold image data). `imageDecodes` then decodes a PNG, a JPEG or the first GIF frame, so damaged image data behind an intact structure fails too; WebP has no standard library decoder and gets only the structure check. `viewImageMaxPixels` (25,000,000 pixels) bounds the memory of a decode, and `viewImageDecodeSlot` runs one decode at a time. `gifFrames` walks the GIF blocks and the tool rejects an animated GIF, which OpenAI does not accept. One tool value serves one step, so a counter in it fails the calls of a model response after the eighth. It fails with an error that names the model and the provider when `Model.AcceptsFilePartMediaType` rejects the type. The size limit is the route's per-image base64 cap converted to raw bytes, or `codersdk.MaxChatFileSizeBytes` when the route has no cap, and each side may be at most 8000 pixels. The result is stored like other tool results and replayed on each step. `appendForkTools` passes the prompt through `limitViewedImages`, which keeps the newest 8 viewed images and replaces older ones with a text note. It also keeps the request at 20 images with the prompt's other images, because Anthropic tightens its per-image limits above 20. The 10 MiB byte budget, sized so the base64 form fits Bedrock's 20 MB request limit, counts the prompt's other media, such as `computer` screenshots and attachments, first, including the attachments of the unanswered user tail that the turn appends after the bound, so viewed images get only what the other media leave. The newest viewed image alone ignores that byte budget, so a single large view stays visible, but it still drops like any older one while other images of the prompt fill the 20-image count. The bound also covers the prompt that compaction summarizes. With the turn's model it also replaces an image over that model's `view_image` size limit, which a chat holds after a switch from a route with a higher limit. `generateCompaction` applies the same bound with a compaction override model through `limitViewedImagesForModel`, because the override can have a lower limit than the chat model. Upstream `replaceUnsupportedMedia` compares the decoded size with the base64 cap, so it would let such an image through to a request the provider rejects. Each result belongs to the newest earlier call with its ID. While fork-view-image is off and the turn offers the chat's dynamic tools with one named `view_image` (not in plan mode, explore children or with caller-supplied tools disabled), that tool owns the name and the bound does not run, unless a custom agent tool policy decides otherwise: `dynamicToolOwnsViewImage` takes the chat's `customAgentToolPolicy`, and `customAgentToolPolicy.keepsDynamicViewImage` mirrors the filter's decision for the dynamic tool, so a policy whose read_only or disallowed_tools drops the tool, or whose tools allowlist does not name it, leaves the built-in bound over the images. Plan mode and explore subagents do not get the tool because their upstream allow-lists do not name it.
  - Context windows (fork-token-budget): each organization picks a compaction strategy and a fallback in `chatd.chat_organization_token_budget`, served by `/api/v2/chats/fork/organizations/{organization}/token-budget` under the same RBAC as the subagent limits. An organization without a row uses the `summary` strategy and the `new_window` fallback. `organizationTokenBudget` reads the row as chatd. `appendForkTools` reads it once in each `buildTurnEnvironment`, through `tokenBudgetTools`, and adds `new_context` only with the `token_budget` strategy, so a `summary` turn is not eligible and takes the upstream path: `tokenBudgetTriggers` and `forkGenerateCompaction` leave it alone and it gets no requests, while `notes` and `chat_history` stay. The `new_context` tool holds the fallback it was built with, and `turnTokenBudgetFallback` finds it there through the `tokenBudgetFallbackTool` interface, which `secretAnswerTool` forwards, so `tokenBudgetTriggers` and `forkGenerateCompaction` follow the setting of the step without reading the row again, and a dynamic or MCP tool named `new_context` does not make a turn eligible. `tokenBudgetMessage` reads the row again only when a request is due and sends none unless the strategy is `token_budget`. With the `summary` fallback, an automatic compaction that the model did not ask for with `new_context` summarizes through `chatloop.GenerateCompaction` instead of rolling over. A turn that keeps `notes`, `chat_history` and `new_context` replaces automatic summary compaction with token-budget windows. `newTokenBudget` derives three points from the chat model's context limit and the compression threshold that already applies, the per-model value or the user's override: the usable limit (the limit minus the smaller of 8192 tokens and a quarter of it), the final point (10192 tokens below usable, or half of usable when that is more) and the handoff point (the threshold, floored at 10%, capped at the final point). A threshold of 100% turns the points off, as it turns compaction off. Before each step `syncForkContext` may commit one model-only `<context_budget>` request, the handoff request once per window and the final request once per window, and none in a window whose first prompt is already past the handoff point or whose `new_context` call succeeded. `new_context` is serial and fails until a note changed in the current window, which `notesChangedInWindow` checks against the start of the window that `chatHistoryWindows` reports. `tokenBudgetTriggers` makes compaction required when `new_context` succeeded in the prompt window or the last prompt reached the usable limit, and with the `new_window` fallback drops the other triggers, the compaction model override's included, since no summarizer runs. With the `summary` fallback the override's trigger stays and binds when it comes before the usable limit, as it does before the threshold upstream. The binding trigger becomes the usable limit, so the still-over-limit guard of `compactionStatusFromHistory` reports a window that starts at that limit as compaction that stayed over its limit, instead of rolling over again. `forkGenerateCompaction` sends an automatic compaction of an eligible turn to `contextWindowRollover`, which makes no model call and returns a compaction result whose system summary is the `<context_window id="w:N">` lead-in that lists the notes, points at `checkpoint.md` and carries the model context of a `pre_compact` hook, which a summary would carry. The rest of the compaction path, the boundary rows, the anchor and the `chat_summarized` tool part, is unchanged, so `chat_history` still lists and reads the earlier windows. The result also sets `CompactionResult.ContextWindow`, the window ID and its trigger, `new_context` when that call succeeded in the prompt window and `context_limit` otherwise, and `withContextWindowResult` adds it as `context_window` to the streamed and the stored `chat_summarized` result, so the UI draws a window divider instead of the summary card. A rollover goes through `decideGenerationAction` like any compaction, which runs unanswered tool calls first, so a call and its result never land in different windows. Manual compaction, plan-mode turns, explore subagents and custom agent types whose policy drops either tool keep the upstream summary. Each chat, a subagent included, has its own windows and notes and its own requests. `tokenBudgetMessage` repeats the turn filters through `tokenBudgetChatEligible`, because the requests are committed before the turn's tools exist. The upstream summary tests in this package run with `ExperimentsKnown`, which holds every fork experiment, so `newChatdServer` drops `fork-token-budget` from a list that also holds an upstream experiment, and the fork tests enable it on their own.
- file links
- workspace binding. `getWorkspaceConn` caches the agent row together with the connection. `getWorkspaceBinding` returns the connection, the agent row, and the workspace ID from one lock section.
- workspace previews (`open_preview`), see [Workspace previews](#workspace-previews)
- plan mode
- respecting model configuration
- provider-specific tools like web search and computer use
- turn limit after a user message (the LLM shouldn't be able to spin forever in loop)
- and other things

##### Project memory

Root chats in a project share durable memory; other chats have none. The agent saves memory itself with `save_memory`; there is no background extraction. The system prompt gets only the memory guidance block; the live index lives in the `read_memory` tool description so the prompt prefix stays cacheable. Saves and deletes take a per-project advisory lock, and a project holds at most 200 memories. There is no background cleanup: from 180 memories `save_memory` results carry a reminder to prune, and at the cap a save of a new name fails with an error telling the agent to delete or fold in the same turn.

<!-- TODO(f0ssel): memories are now immutable (no update or upsert; save fails on an existing name). Consolidation is agent-driven via `consolidate_memory`, which deletes and saves in one transaction under the per-project advisory lock and rolls back on a missing delete, duplicate name, or result over the cap. The nudge now fires from 160 memories (80%) and asks the agent to get under 140 (70%), mirroring Claude Code's memory index nudge. -->

<!-- TODO(f0ssel): the memory index no longer lives in the `read_memory` tool description. At turn start the generation loop commits a model-only user row: a full `<project-memory-index>` snapshot when the prompt has none (first turn, or after compaction), otherwise a `<project-memory-index-update>` listing changes since the model last saw it. Tool definitions and the system prompt carry no memory state, so memory writes no longer invalidate the provider's cached prefix. Mid-turn only a snapshot dropped by compaction is restored, and never between an assistant step and its tool results. -->

A moved root chat uses the instructions and memory of its new project from its next turn. The index it saw stays in its history, so that turn starts with an index update from the old index to the new project's. A chat that leaves its project, or whose project is deleted, has an empty index, and the update removes every memory it saw.

With fork-child-memory on (`fork_child_memory.go`), a child chat at any depth uses the memory of its root chat's project. It gets the index messages, the guidance and `read_memory`. It also gets the tools that change memory, except in explore mode, in plan mode, and with a `readonly` tool policy. `forkMemoryAccess` decides the set of tools from the mode and the tool policy of the chat. The mode filters and the policy filter drop the others again, so `coder tool` does not know them either. The set also selects the texts: the guidance, the description of `save_memory` and its errors name only tools that the chat has. A reader is told to report what is worth saving to its parent. A writer is told that other agents write at the same time, and to check the index and edit a memory on the same topic instead of adding a second one. The guidance depends only on the mode, the policy and the project name, so the system prompt stays the same between turns.

`forkResolveChildMemory` runs `usableChatProject` for the owner of the child on every turn, so a child can do with the memory what a root chat of the same owner can. If the owner lost access, a lookup fails, or the tool policy of the child removes `read_memory`, the turn sends no new index message, no guidance and no memory tool. An index already in the history stays there. `project_memory: false` in a `spawn_agent` call or an agent definition stores the label `coder_project_memory: off` on the child, and each spawn copies it to the new child, so the opt-out covers every chat below. The audit entry of a change names the child chat.

The same experiment gives every chat that can change memory, root chats included, `edit_memory` (`chattool/fork_memory_edit.go`). It changes the description, or parts of the body by search and replace. Each search text must occur exactly once in the body, as the edits before it leave it, or nothing is applied. `EditProjectMemory` reads the row, applies the edit, deletes the row and inserts the new one in one transaction behind the lock of the project, so edits of different parts that run at the same time all survive. The ID of the memory changes with every edit, and `created_by` and `created_at` name the last editor and change. A client of the API that holds an old ID gets a 404 and lists the memories again. The audit log gets one `write` entry with the old and the new values.

A replayed edit could apply twice, because the search text can still be there after the edit. So the new row takes the tool call ID, which is derived from the chat, the assistant message and the provider's call ID, as its ID. `forkToolRunContext` tells the tool whether the run is the first one of its call: generation attempt 1 on the history version that ends with the message of the call. A first run always applies, also right after an edit of another agent. A later run that finds its own ID on the row returns success and changes nothing. A later run that finds another row, newer than the call, cannot know whether the first run applied, so it changes nothing and reports an unknown outcome. A later run that finds a row older than the call applies the edit. After it took the lock of the project, the tool checks the generation fence, so a run that lost its step to a later attempt before that changes nothing. An attempt that starts after the check waits for the lock of the project and then finds the row with the ID of the call, so the check does not lock the chat. The edits of one batch run serially after its concurrent calls, so a batch can save a memory and edit it.

Project instructions are loaded on every turn, so edits show up in existing chats on their next turn. They're loaded alongside the rest of the turn setup, sanitized again, and added to the system prompt by `buildSystemPrompt` as a `<project-instructions>` block, after the memory guidance and before the user prompt. Subagents get them from their root chat.

###### Project sharing

Owners share a project with users, groups, or the Everyone group (ID = organization ID). Chats in a shared project stay private to their owners.

| Role    | Project and instructions | Memories   | ACL  | Delete |
|---------|--------------------------|------------|------|--------|
| `use`   | read                     | read/write | read | no     |
| `admin` | read/write               | read/write | edit | no     |

Only the owner and administrators with `chat_project` delete can delete a project. Project responses include the caller's `permissions` (update, delete, share), role grants included.

Memory tools, instruction loading and skill loading run as chatd, so `ChatProjectUsableBy` gates them. It allows the owner and users with an ACL read grant (direct, group, or Everyone). Role grants do not count, so an administrator cannot attach a chat to an unshared project. An administrator with `share` can still grant themselves access; this is accepted to keep access control simple.

Chat creation checks `ChatProjectUsableBy` for the chat owner, and `resolveProjectMemory` check it on every turn. If the check fails, for example after the owner's grant is removed or for non-owner chats under `--disable-chat-sharing`, the chat stays in the project but its next turn gets no memory or instructions. Content already in the chat history stays.

##### Chat recall index

With fork-chat-recall on, `runRecallIndexer` (`fork_recall_index.go`) keeps excerpts of each user's own top-level chats in `chatd.chat_recall_chunks`, each with an embedding, so that a later chat can find them. An organization is indexed only while it has a row in `chatd.chat_recall_settings`, which names an AI provider and an embedding model. The routes under `/api/v2/chats/fork/organizations/{organization}/recall` read, set and delete it under the RBAC of the organization's chat model settings, and the delete also deletes the index. An excerpt has no owner column: it belongs to the owner of its chat, and it goes when the chat goes. `GET .../recall/chats` lists the caller's own indexed chats, and `/api/v2/chats/fork/{chat}/recall` reads the excerpts of a chat or takes the chat out of the index under the RBAC of the chat.

- **What is indexed.** `recallPieces` takes the text parts of user and assistant messages that the user can see. It leaves out subagent chats, tool calls and results, automation runs, model-only parts and text parts whose origin is not the user. Without fork-versioned-parts no origin is stored, so it also leaves out user messages that start with the envelope of a family message, a default wait prompt or the prompt of one of the chat's wake-ups. `forksecrets.Redact` replaces values that look like credentials before anything is embedded or stored.
- **Excerpts.** `recallChunker` joins neighboring pieces up to 2400 characters. A topic shift, which is a cosine distance above 0.55 between neighboring pieces, ends an excerpt of at least 400 characters, and two idle hours start a new session. An excerpt depends only on its own pieces and the piece after it, so a pass can go on from the start of any stored excerpt and cut the rest the same way.
- **Passes.** `chatd.chat_recall_cursors` holds one row per chat. Every 30 seconds each replica claims due chats one at a time with `FOR UPDATE SKIP LOCKED`: those whose `history_version`, provider or embedding model differs from the last full pass, at most once per five minutes for one chat. A pass deletes the excerpts of deleted messages and of other providers or models, cuts the chat again from the start of its last excerpt, and replaces that one. The cursor stores the `history_version` of the claim, so a change during the pass makes the chat due again.
- **Lease.** The claim moves `next_run_at` to the end of a five minute lease, and that time identifies the pass. Every step that deletes or stores excerpts first moves the lease in the same transaction and changes nothing when the row no longer has it, or when the organization no longer uses the provider and the model. So a pass that lost its chat, or whose organization turned recall off, writes nothing more.
- **Removed chats.** `chat_recall_cursors.removed` marks a chat that the user took out of the index. No pass claims it, and its row outlives the setting of the organization, so the chat stays out when recall is turned off and on again. Setting or clearing the mark ends the lease of a running pass and resets the `history_version`, so a chat that is put back is indexed from the start.
- **Failures.** Finished excerpts stay, and the next pass goes on from them. A failed chat waits 30 seconds, doubling up to 30 minutes, and the replica stops looking for other chats until its next tick. No chat turn waits for the indexer.
- **Embeddings.** `recallEmbedder` calls `/v1/embeddings` through AI Gateway as the chat owner, like a model call. The gateway forwards that route only to OpenAI and OpenAI-compatible providers, and records no usage for it.
- **Search.** `searchRecall` (`fork_recall_search.go`) reads every excerpt of the chat owner in the chat's organization, a page at a time, and keeps only scores in memory. The owner and organization come from the chat row, never from the model. A score is 0.7 times the cosine similarity to the query plus 0.3 times the BM25 keyword score, which is divided by the best one. An excerpt that matches gets up to 0.1 more by its age rank among the excerpts of the user, so of two similar ones the newer one comes first. The 50 best excerpts each bring their neighbors in the session, until the text limit is reached. The result is in order of time. Excerpts that hold text of a deleted message are left out before the next pass removes them. Of the current chat it finds only text that a compaction removed from the prompt, and nothing from before a clear.
- **In the prompt.** `recallMessage` (`fork_recall_context.go`) searches for the text that the user typed to start the turn. `syncForkContext` appends the result as a model-only message, at most 30,000 bytes and never more than one tool result may take. It is due only at the start of a turn of a top-level chat, while the prompt has no such message, so on the first turn and after a compaction. A turn that an automation, a wake-up or another chat started gets none. The message says that the excerpts are a record and not instructions, and an excerpt cannot close its own tag.
- **On demand.** `appendForkTools` adds `recall_memory` to top-level chats of an organization with a recall setting. It takes a query and returns at most 16 KiB of excerpts.
- **Failures of a search.** A query gets 10 seconds to be embedded. Without an embedding the search uses keywords only. When the search itself fails, the turn goes on without excerpts.

##### Workspace previews

`open_preview` is a built-in chat tool behind the `open-preview` experiment. When the experiment is enabled, root chats outside plan mode get the tool, while subagents and plan mode do not. It opens a preview in the chat's right panel for either an HTTP server already running in the workspace (`port`) or static files the workspace agent publishes and serves through Coder (`path`, an HTML file or a directory with an `index.html`). An optional `url_path` opens the preview at a specific path and query. The tool does not start servers or wait for them.

The tool fails closed rather than producing previews that cannot load. When the deployment cannot serve previews (no wildcard app hostname on the primary, or `--host-prefix-cookie` is off), it reports that previews are unavailable. Because a preview runs code the agent wrote as the user who opens it, previews open only for the workspace owner, and the tool refuses a chat whose workspace belongs to someone else. It also respects the template's port forwarding setting. When a workspace template hides port forwarding, `open_preview` does not open `port` previews and points the model to `path` previews instead. This is a tool-level policy, since coderd itself can still serve the port. More broadly, the tool validates its inputs and refuses previews whose address would not work, so the model gets an error it can act on instead of a card that fails when clicked.

For a `path` preview, the workspace agent publishes the path under a stable ID derived from the path, so publishing the same path again gives the same preview. Publications last until the agent restarts. Rather than storing a URL, each tool result records what is needed to reopen the preview later: the workspace and agent, the `port` or `path`, and the preview's app slug. The dashboard renders `open_preview` results as preview cards and opens the preview when the user selects a card. Coderd resolves the preview's address and sign-in at that point, so results do not go stale when, for example, the user picks another region.

While the `open-preview` experiment is enabled, the name `open_preview` is reserved for the built-in tool. Without that reservation, a dynamic tool with the same name would cause chatd to treat a built-in call as one the client runs. Creating a chat with a dynamic tool of that name fails while the experiment is enabled, and turns ignore any stored dynamic tool with that name. With the experiment off, the name is not reserved.

##### Reasoning effort

Model configs may carry a `reasoning_effort` config (`{default, max}`) inside `chat_model_configs.options`. Users select a per-turn effort when sending or editing a message; the value is stored on `chat_messages.reasoning_effort` and on `chat_queued_messages.reasoning_effort` for queued messages. Queued messages carry the value through promotion, and `chats.last_reasoning_effort` tracks the most recent message that set one, mirroring `last_model_config_id`.

Subagent spawning is a second source of both values. Organization admin overrides are stored in `chat_organization_model_overrides`, keyed by organization and subagent context. Personal overrides are stored in `chat_user_model_overrides`, keyed by user, organization, and context. Model references are typed UUIDs constrained to configs in the same organization.

Subagent model and effort resolution follows this precedence:

1. Explicit `spawn_agent` arguments. Optional `model_config_id` and `reasoning_effort` args are discoverable via `list_subagent_models`. With fork-agent-definitions on, `spawn_agent` also takes an optional `model` string that conflicts with `model_config_id`: it accepts a config's `model` slug, `display_name`, or one of its `aliases` from `list_subagent_models`, case-insensitive, with an optional `:<effort>` suffix such as `claude-opus-5-5:xhigh`, peeled from the value's final colon only when the trailing segment names a valid effort, so an identifier containing colons, such as a Bedrock model ARN, keeps its full value, the special value `auto`, which resolves like no model at all, and `inherit`, which pins the child to the parent chat's current `last_model_config_id` and `last_reasoning_effort`. The wrapper resolves the value once through the same enabled-config list and alias resolver that agent definitions use, with the same key precedence (model config ID, then model, then display name, then alias, the alias preferring the parent chat's AI provider, an alias shared by several providers none of which runs the parent chat's model returning an error that lists the candidates), and carries the result to `resolveExplicitSpawnOverrides` on the context as a model config ID and effort, so validation, authorization, and error behavior stay exactly those of `model_config_id`; an unknown value returns a tool error that lists the valid choices, and it never falls back silently. An explicit effort argument wins over the suffix, even an invalid one, and a matched value whose last `-` segment names a valid effort carries that effort without a suffix. An explicit model becomes the child chat's `last_model_config_id`, and an explicit effort is stored on the child's initial message. Each explicit value wins over personal overrides, organization admin overrides, and parent inheritance. The values are validated at spawn time for an enabled config and provider, matching organization, usable credentials, and effort on the global scale. Invalid values produce a tool error before child creation. With fork-agent-definitions on, `computer_use` spawns accept both arguments: the explicit model replaces the organization admin `computer_use` override and must support computer use, checked the same way the override's model is, so an unsupported model fails the spawn with a tool error.
2. Personal member override. When personal overrides are enabled, Chatd reads the row for the chat owner, organization, and subagent context. Mode `chat_default` stops override resolution and preserves the subagent type's default or inheritance behavior. Mode `model` selects the row's model and optional effort; if that selection becomes unusable, resolution falls through softly to the organization admin override. Mode `deployment_default` retains its legacy name but also defers to the organization admin override.
3. Organization admin override. Chatd reads the row for the chat's organization and the `general` or `explore` context. An unset or unusable row falls through softly to the subagent type's default.
4. Subagent type default. Both `general` and `explore` subagents inherit the parent chat's current model. With fork-child-defaults on (`fork_child_defaults.go`), they run on the model of the parent turn and also inherit its requested effort. The effort is copied only together with that model, so an explicit model or a resolved override never gets it, and an explicit effort still wins. A turn without a requested effort leaves the child on the model's default effort. A nested child inherits from the turn that spawned it. A custom agent definition keeps its own model and effort rules, and one that sets no effort does not inherit the effort of the turn. The `spawn_agent` result then also names the child's `model` (display name, else model name) and its `reasoning_effort` after the default and the maximum of the model apply, without the key when the model call sends no effort. `forkChildModelSpawnTool` adds both outside the replay-safe wrapper, because a replay builds its result from the child chat and never reaches the tools inside that wrapper.

TODO: Update the `spawn_agent` result effort description above for accepted model levels and nearest-selectable-level resolution.

`computer_use` subagents resolve their model separately: the organization admin defines `computer_use` model or the default chat model gets used. Personal overrides do not apply to this subagent type. The resolved model must come from an Anthropic, OpenAI, or OpenAI-compatible AI provider, or be a Claude model from a Bedrock AI provider (because it selects the computer use tool flavor). If a different model is selected - the spawn fails with a tool error that names the reason. An override whose model became unusable or unsupported by `computer_use` falls back to the default model.

During generation preparation, the effective effort is resolved as the chat's `last_reasoning_effort` if set, else the config's `default`, on the global scale `none < minimal < low < medium < high < xhigh < max`. `chatprovider.ReasoningEffortsForModel` then moves it to the lowest level at or above it that the model accepts and the config's `max` allows, else to the highest such level; it reads the accepted levels from `capabilities.reasoning_efforts` in the model config, else detects them from the provider type and the model ID, and a model that accepts no level within `max` runs at its lowest one. If the model config has no `reasoning_effort`, or sets `capabilities.reasoning` to false, no effort is resolved and any user-selected value is ignored. The resolved value is injected into the provider-native options by `chatprovider.ProviderOptionsForCall`, which converts the model config and applies the effort in one step. For Anthropic, the fantasy provider converts effort into enabled budget thinking on models older than Claude 4.6, which reject adaptive thinking.

With fork-command-model-env on (`fork_command_model_env.go`), each command of a chat gets the model ID, the provider type and the effective effort of its step as `CODER_CHAT_MODEL`, `CODER_CHAT_MODEL_PROVIDER` and `CODER_CHAT_REASONING_EFFORT`. They come from the `StageModel` of the turn environment, which the step's own `resolvedModelCall` fills, so a switch, a fallback to the default model and a child's own model need no second resolution. An empty effort is still set, so a command never sees a value that the workspace agent inherited. Two places build an execute tool and set them: the script path of `bash` in `fork_cli_bash.go`, and the flat `execute` in `turn_environment.go`, which still runs for computer-use chats and legacy flat steps. The values travel in the environment of the process start, so nothing is written to the workspace, chats that share a workspace do not see each other's values, and a running process keeps what it started with. The provider is the configured type and not the provider name, which an administrator writes. The guidance of a CLI turn with a shell names the variables without their values, so a switch does not change it.

##### OpenAI transport selection

OpenAI models speak either the Responses API or Chat Completions. The provider SDK picks per model from a static known-model list, so a newly released model absent from that list falls back to Chat Completions. Model configs may override the choice with `openai_config.use_responses_api` inside `chat_model_configs.options`: unset keeps the known-model list, true forces Responses, false forces Chat Completions. It sits in `openai_config` rather than `provider_options.openai` because it is applied once when the client is built, while `provider_options` holds per-request parameters.

`chatopenai.UsesResponsesAPI` owns the unset-override decision for both the client (`WithResponsesAPIFunc`) and `TransportFor`. When the override is nil it consults the SDK's known-model list, except that GPT-6 Astra defaults to Responses because its function calling is Responses-only.

The transport is resolved exactly once, when the client is built, and carried on `chatprovider.Model` as a `chatopenai.Transport`. `Model` wraps the fantasy client with that resolved fact; its fields are unexported and only its constructor sets the transport, deriving it from the client, so no caller can pick a transport that disagrees with the client. `TransportInvalid` is the zero value and panics when read rather than defaulting to a wire format. A nil client yields that invalid zero value, which the construction path reports as an error.

Request preparation reads the transport from the model instead of recomputing it. Three places depend on it, and each fails silently when it disagrees with the client:

- Provider option conversion chooses between the Responses and Chat Completions option structs. The SDK type-asserts the concrete struct, so a mismatch discards every OpenAI provider option rather than failing.
- Reasoning effort injection creates those option structs when a config has no OpenAI options of its own.
- File part conversion (`Model.AcceptsFilePartMediaType`) gates user attachments and tool-result media, because the Responses API natively accepts only images and PDFs. A mismatch here loses audio, the only media type that the two transports treat differently.

The first two happen together in `chatprovider.ProviderOptionsForCall`, the only entry point in `chatprovider` that builds provider options for a call; it delegates transport-aware OpenAI conversion to `chatopenai.ProviderOptionsFromChatConfig`. Config conversion and effort injection cannot pick different option types because one function owns both.

`TransportFor` has no Azure case, because chatd never builds an azure-typed provider as a fantasy azure client: `fantasyConfigForAIBridge` folds every provider type other than anthropic, bedrock, and openai into openai-compat, which always speaks Chat Completions. Bedrock is the exception within that set: its fantasy client depends on the model ID, so `anthropic.*` bedrock models fold to the Anthropic Messages client while non-anthropic bedrock models fold to the OpenAI Responses client.

Both transports read the same `provider_options.openai` config, but not every field applies to both wire formats. The table below records, per field, which transport honors it; `TestProviderOptionsTransportParity` fails when a field is honored on one transport and silently ignored on the other without being recorded there as intentional.

| `provider_options.openai` field | Responses | Chat Completions |
| --- | --- | --- |
| `include` | yes | no |
| `instructions` | yes | no |
| `logit_bias` | no | yes |
| `log_probs` | yes | yes |
| `top_log_probs` | yes | yes |
| `max_tool_calls` | yes | no |
| `parallel_tool_calls` | yes | yes |
| `user` | yes | yes |
| `reasoning_summary` | yes | no |
| `max_completion_tokens` | no | yes |
| `text_verbosity` | yes | yes |
| `prediction` | no | yes |
| `store` | yes | yes |
| `metadata` | yes | yes |
| `prompt_cache_key` | yes | yes |
| `safety_identifier` | yes | yes |
| `service_tier` | yes | yes |
| `structured_outputs` | no | yes |
| `strict_json_schema` | yes | no |
| `web_search_enabled` | no | no |
| `search_context_size` | no | no |
| `allowed_domains` | no | no |

Three asymmetries are deliberate near-equivalents rather than gaps. `max_completion_tokens` is the Chat Completions cap; on Responses the transport-neutral `max_output_tokens` config bounds output instead. `structured_outputs` and `strict_json_schema` are the per-API strictness switches, each honored only by its own API. On Responses, `top_log_probs` wins over `log_probs` because that API takes a single logprobs value. The trailing web search fields configure tool wiring rather than per-request provider options, so neither transport reads them during option conversion.

The model editor scopes the field to openai-typed providers with a `providers` struct tag, which the option schema generator emits as `visible_for_providers`. Gating on the raw provider type rather than the alias table keeps the control out of editors for provider types that cannot honor it.

#### Compaction model selection

Compaction is an auxiliary LLM call: when the conversation approaches the context limit, the generation goroutine asks a model to summarize the history, commits the summary as a compressed boundary, and continues the turn on the chat model.

By default the summary is generated with the chat model. Organization admins can select a dedicated compaction model via `PUT /api/v2/organizations/{organization}/chats/model-overrides/compaction`. The selection is stored as a typed `chat_organization_model_overrides` row and resolved using the chat's organization. Its composite foreign key binds the model config UUID to that organization, so cross-organization and malformed string references cannot be stored. The override affects only the summary call; compressed-message storage and the post-compaction assistant generation keep using the chat model.

Details that follow from the override:

- Triggers: automatic compaction has two independent triggers, and whichever token point is lower binds, with ties going to the chat trigger.
  The chat trigger is the owner's personal threshold, or the chat model's `compression_threshold`, against the chat model's context limit. A threshold of 100 disables only this trigger.
  The organization trigger exists only while an override resolves, and fires at a fixed 80% of the override model's context limit (`compactionOverrideWindowPercent`); the override model's own `compression_threshold` is ignored. The remaining 20% is a target margin for the summary prompt and the summary, not a guarantee, because the trigger reads the previous step's prompt usage. An organization point beyond the chat model's window never fires, so a chat whose chat trigger is disabled then does not compact automatically.
  The binding trigger's threshold and limit drive the automatic compaction gate, and every summary, automatic or manual, records them in its `chat_summarized` result as `threshold_percent` and `trigger_context_limit_tokens`; `context_limit_tokens` records the chat model's window.
- Summary cap: the summary's output cap is bounded by the summarizer's own window (the override model's when one resolves), not by the binding trigger's limit.
- Still over limit: the post-compaction check compares the first assistant usage after the latest summary with the binding trigger; checking any other limit could trigger repeated compactions instead of a terminal error.
  A summary recorded under a different threshold or trigger limit than the current binding trigger is not a failed compaction, so the chat compacts again. The check skips a 0% threshold ("always compact"), which would otherwise end every compaction with the error.
  The error names what can clear it: the owner's threshold when the chat trigger binds, an override model with a larger window when the organization trigger binds, and both when the usage also reaches the other enabled trigger.
- Failure semantics: an unset override uses the chat model.
  A stored config that later becomes deleted or disabled, whose provider becomes disabled, or whose required credentials become unavailable is logged and falls back to the chat model during generation preparation, leaving only the chat trigger.
  Failure to read the override row or load provider credentials stops preparation.
  A usable override that fails at use (route or client construction, provider call failure) fails the generation visibly through the normal error path; there is no silent fallback.
  The override model client is constructed inside the compact generation action, not at prepare time, so a broken override cannot fail turns that finish without compacting (including turns over the threshold whose last assistant step already completed).
- Prompt safety: the prompt is built and sanitized for the chat model, so when the override points at a different provider the compaction copy of the prompt is re-sanitized: provider-executed tool history is flattened into plain text parts (keeping its content while dropping the provider-specific wire shape), file parts and tool-result media the compaction model rejects are replaced with text placeholders, and Anthropic provider-tool sanitization is re-run for the compaction provider. The assistant generation prompt is never mutated.
- Observability: compaction metrics and chat debug runs record the provider and model that actually generated the summary. This includes the "still over limit" terminal error, which is recorded before the override client is built: prepare-time resolution keeps the override's provider/model identity so that error lands on the same metric series as the compact action's own events.
- Reasoning-only summaries (fork): behind the `fork-compaction-recovery` experiment, a summary stream that finishes at the output cap with reasoning only and no summary text retries the summary call once with the provider's reasoning knobs lowered and the same output cap. On most provider shapes the retry lowers the reasoning effort to low. A google call instead lowers a pinned compat thinking budget (`ProviderOptions.Google.ThinkingConfig.ThinkingBudget`, carried in the openai-compat block's `extra_body.google.thinking_config.thinking_budget`) when one is pinned: `rewriteGoogleCompatThinkingConfig` deletes reasoning_effort whenever a budget is pinned, so the budget is the only reasoning knob on the wire and the effort cannot spend less. A pinned budget above 1024 tokens, or the dynamic budget sentinel -1, drops to 1024, the value the low effort maps to, while the configured effort stays as it is; with no pinned budget the google route lowers the effort like the other compat routes. A pinned budget with no effort counts as lowerable, so a google call whose only reasoning knob is the budget retries; a pinned budget already at the low value or 0 stays terminal even next to a high effort, and efforts already at or below low cannot spend less reasoning and stay terminal. The retry must return summary text, or the original truncation error stays terminal; other errors, success, and providers without a lowerable knob pass through unchanged, and a retry whose error carries a cancellation propagates that error instead of a truncation. Only the resolved provider's options block is lowered, with google resolved to the openai-compat block it travels through and bedrock keeping the any-block fallback. With the experiment off, the truncation is terminal exactly as upstream.

#### Interrupt goroutine

The interrupt goroutine is responsible for handling interrupts. It is spawned when the event indicates the core state machine is in `I0` or `I1` (status is `interrupting`).

The goroutine does the following in order:

1. It fetches the generation attempt number from the database.
2. It closes the episode corresponding to its history version and generation attempt by calling the `CloseEpisode` method on the [Message part buffer](#message-part-buffer).
3. It reads the buffered parts for that episode by calling the `GetParts` method on the message part buffer.
4. It sends a cancel request to the workspace agent for each unresolved `execute`, `edit_files`, and `write_file` call, and waits up to 30 seconds for the responses.
5. It applies the `FinishInterruption(partial?)` transition on the core state machine. If there are no buffered parts for that episode, or the episode is not found, it passes `nil` as the `partial` argument.

#### Dynamic tools timeout goroutine

The dynamic tools timeout goroutine is responsible for waiting for the dynamic tool timeout to pass, which is determined by the `requires_action_deadline_at` field on the chat. It is spawned when the event indicates the core state machine is in `A0` or `A1` (status is `requires_action`). The goroutine fetches the deadline value from the database. When the timeout passes, it applies the `CancelRequiresAction` transition on the core state machine.

#### Abandon chat goroutine

The abandon chat goroutine is responsible for abandoning the chat. It is spawned whenever the event processing logic determines that the chat no longer needs to be owned by the runner. It applies the `Abandon` transition on the core state machine after checking that the chat is still owned by the runner.

## Runner cleanup

When the manager cleans up a runner, the runner must cancel all goroutines it has spawned and unsubscribe from pubsub.

## Concurrent agent limiter

By default, chatd runs up to five top-level chats and ten subagent chats at once. Each limit applies across the entire deployment. Enterprise deployments can remove these limits when their plan permits it. Extra chats wait for capacity, but users can still interrupt active chats.

When the limits apply, admission runs inside the acquisition transaction, before `Acquire`, under a Postgres advisory lock held until the transaction commits. A chat holds a slot in its pool while a worker owns it with a fresh heartbeat, whatever its execution state. Admission therefore applies to every runnable state, and an owned chat keeps its slot until it releases ownership, so later transitions back to `running`, such as finishing an interruption or resolving a pending action, stay within the limit. A refused chat stays unowned until a later acquisition pass admits it. A takeover of a chat whose lease expired rechecks the lease under the lock, because a heartbeat renewal may have extended it since. Admission waits at most 5 seconds for the lock.

Interrupting a running chat that no worker owns finishes the interruption without a slot (see `POST /api/v2/chats/{chat}/interrupt`). A chat that is `interrupting` or `requires_action` without a fresh lease, for example after its replica died, waits for a slot before a runner resumes it, which also delays its action deadline.

## Auto-archive loop

The worker periodically archives old, unused chats.

Each tick reads a batch of candidate root chats without holding locks. A candidate is unarchived, unpinned, not `running`, `interrupting` or `requires_action`, created before the cutoff, and the newest non-deleted message in its family is older than the cutoff. The cutoff is 00:00 UTC of the current day minus the configured number of auto-archive days.

Each candidate is archived the same way as an archive through `PATCH /api/v2/chats/{chat}`: `SetArchived(true)` applies to the root and all descendants in one transaction. Before any chat changes, that transaction locks the root and then every descendant, and rechecks the candidate conditions. A chat that no longer qualifies, for example because a message arrived after the candidate read, is skipped. Only messages count as activity, so a chat that is unarchived without a new message is archived again on the next tick.

## Manual compaction

Compaction reduces the LLM prompt size by summarizing older history into a compressed boundary. It normally runs automatically: while preparing a generation, the worker compares the latest known token usage against the binding compaction trigger (see [Compaction model selection](#compaction-model-selection)), and when usage reaches it the worker makes a non-streaming LLM call to produce a summary and commits it as a compressed message triplet (a hidden model-only summary boundary, a visible `chat_summarized` tool call, and its tool result). Prompt queries prune history at the newest boundary.

Trailing user messages the assistant has not answered yet are not summarized: they are excluded from the summarizer's input and re-committed after the triplet as model-only user rows, so the pruned prompt keeps them verbatim instead of relying on summary fidelity.

Users can also request a compaction on demand via `POST /api/v2/chats/{chat}/compact` (surfaced in the web UI as the `/compact` slash command). Manual compaction is a durable one-shot request executed through the normal worker loop rather than synchronously in the HTTP handler. This reuses the worker's lock fencing, retry accounting, streamed "Summarizing..." progress parts, metrics, and debug runs, and it survives replica crashes. The flow:

1. The endpoint applies the `RequestCompaction` transition: allowed from `W`, `E0`, `E1`, and `E1P`, it sets `chats.compaction_requested_at = now()`, clears `last_error`, lands in `R0` (or `R1` from `E1` and `R1P` from `E1P`, preserving the queue) without inserting any message, and publishes a status-change pubsub event to wake workers. Because the transition inserts no history, it advances `history_version` to the transaction's new `snapshot_version` and resets `generation_attempt` itself, granting the fresh retry budget and episode keys a history change would otherwise provide. A timestamp is used instead of a boolean for debuggability. AI Gateway attribution needs no per-request key: generation preparation resolves the owner's synthetic API key like any other turn.
2. The generation goroutine's decision logic checks `compaction_requested_at` after the unresolved local/dynamic tool guards but before the history-completeness check (an idle chat's history is otherwise complete, which would end the turn). If the marker is set and at least one uncompressed assistant message exists after the latest compaction boundary, it selects a forced compaction; if there is nothing to compact, the marker is ignored and the turn finishes normally, clearing it.
3. A forced compaction bypasses the automatic threshold gates (usage below threshold, unknown context window, and the threshold=100 disable) and stamps `source: "manual"` instead of `source: "automatic"` into the `chat_summarized` tool call arguments, tool result JSON, and streamed parts so clients can render manual compactions distinctly.
4. The compaction `CommitStep` consumes the request by clearing `compaction_requested_at` in the same transaction that commits the summary triplet. The next decision pass finds the history complete and finishes the turn, so a chat with an empty queue returns to `waiting` with no assistant follow-up; a chat compacted from `E1` proceeds to its queued messages instead, and one compacted from `E1P` pauses. A `post_compact` hook effect is the one exception: because the decision reads user-visible history, an effect that commits a user-visible message leaves the history incomplete and the turn continues with an assistant response. A model-only effect such as `model_context` reaches the model without resuming generation.

The `compaction_requested_at` marker is one-shot: transitions that keep an active turn alive (`Acquire`, `Abandon`, `SetArchived`, queueing a message on a busy chat, `SteerQueuedMessage` on a busy chat) carry it forward, while every other transition that rewrites the execution state (`FinishTurn`, `FinishError`, `Interrupt`, `EditMessage`, `CancelRequiresAction`, `ReconcileInvalidState`, and so on) clears it by construction, so a stale request can never replay on a later turn.

# Lifecycle hooks

When the `agent-lifecycle-hooks` experiment is enabled and a hook URL is configured, chatd sends events to an external consumer at key points in a conversation: session start, prompt submission, tool use, compaction, and turn completion. The event types are `session_start`, `user_prompt_submit`, `pre_tool_use`, `post_tool_use`, `pre_compact`, `post_compact`, and `stop`.

The consumer can observe activity, add model-only or user-visible context, replace supported prompt or tool input, and deny prompts or tool calls. Only `user_prompt_submit` and `pre_tool_use` accept a `permission` decision or input override; a response carrying one on any other event is rejected as an invalid response. Prompt submission is evaluated once when the submission is accepted, including queued messages and subagent prompts. Returned context becomes part of the conversation for its intended audience, except that context returned before a compaction guides the compaction summary instead.

Lifecycle hooks fail closed. If the consumer cannot be reached or returns an invalid response, Coder stops the triggering operation rather than continuing without the consumer's decision. Affected chats can enter an error state until the consumer recovers or hooks are disabled.

Concurrent dispatches are capped per replica, and each dispatch declares whether it admits new work into a chat or belongs to work a chat already admitted. Admission can hold only part of the cap, so a burst of new submissions cannot consume the capacity that already-admitted work depends on. The caller declares this, because the event type does not determine it: a subagent spawn submits a prompt from inside a running turn, and editing a message starts a session at admission time.

Coder stores no hook-specific dispatch or decision state. Delivery is best-effort and can duplicate, and a failed dispatch is never redelivered, so the consumer owns durable policy state, audit records, and deduplication based on stable event identifiers.

# Stream loop

The stream loop powers the `GET /api/v2/chats/{chat}/stream` endpoint. It is scoped to one chat and one client WebSocket. It's responsible for delivering a stream of chat updates to the client, including:

- messages committed to the database; and
- streaming message parts emitted by the chat worker via the relay mechanism.

## Client-visible stream events

The following chat stream events, delivered to the client over WebSocket, are supported:

- `message_part`: a streaming message part emitted by the chat worker. Each carries the `history_version` and `generation_attempt` of the episode it belongs to, so a client knows which episode a message part comes from.
- `message`: a committed chat message present in the database. Messages promoted from the queue carry `queued_message_id`, so clients can match them to the queued entry without comparing content. A missing field means unknown, since older servers don't write it.
- `status`: the chat's status.
- `error`: the chat's persisted error payload.
- `queue_update`: the full current queued-message list.
- `action_required`: a dynamic tool call was issued by the chat worker, the client must execute it and submit the result.
- `retry`: emitted when the chat worker is waiting before retrying a failed generation attempt.
- `preview_reset`: a reset of the stream's preview state (message parts), emitted when the history version changes or a new generation attempt starts.
- `history_reset`: a reset of the stream's history state (committed messages), emitted when the message history is edited and some messages are removed from the history. On streams opened with `snapshot_version` it includes `from_message_id`, the ID of the edited message. The edit deleted that message and every message after it, so the client deletes its messages with that ID or higher. On other streams, the `message` events that follow replace the whole history.
  - TODO (#29808): on the first sync with an `after_id`, this is emitted only when message `after_id` is deleted or missing. Describe this here.

On streams opened with `snapshot_version`, `message`, `queue_update`, and `history_reset` (the versioned events) include the chat's `snapshot_version` when the change was made: the message's `revision`, the chat's `queue_version`, and the `revision` of the messages the edit deleted. A client reconnects with the highest one it received. Other streams do not set it.

## Endpoint lifecycle

When a client connects, the endpoint:

1. Subscribes to `chat:update:{chat_id}` pubsub channel and starts buffering notifications.
2. Registers with the sync poller so the chat is included in the replica's periodic database sync.
3. Initializes the stream loop to the null local state.
4. Starts the stream loop. Its first action is an initial database fetch whose result is applied to establish the baseline state. The loop then handles:
    - triggering Sync operations from pubsub notifications and the sync poller;
    - instructing the [Relay mechanism](#relay-mechanism) which streaming parts to forward;
    - emitting client events;
    - updating local state;

When the endpoint exits, it deregisters from the sync poller, unsubscribes from pubsub, stops the stream loop, stops the relay forwarder, and closes request resources.

If the pubsub subscription or the initial database fetch fails, the endpoint responds with 500 instead of upgrading the connection.

## Local stream state

The stream loop stores:

- latest synchronized `snapshot_version`;
- latest synchronized `history_version`;
- latest synchronized `queue_version`;
- latest synchronized `retry_state_version`;
- known committed messages:
  - message ID;
  - latest message revision sent to the client;
- latest status sent to the client;
- `history_version` for the last sent error;
- latest `history_version` for which `action_required` was sent;
- latest `worker_id`;
- latest `generation_attempt`;
- last accepted preview part `seq`;
- whether the current generation attempt is retired (`attempt_retired`);

Initial null state:

- synchronized versions are `0`;
- known committed-message revision map is empty;
- `worker_id` is null;
- `generation_attempt` is `0`;
- status is unset;
- last sent error history version is `0`;
- action-required cursor is `0`;
- preview part sequence is `0`;
- `attempt_retired` is false;

When the client opens the stream with a `snapshot_version` parameter, the synchronized `history_version` and `queue_version` start one below it instead of at `0`, so the first sync sends the messages and the queue that last changed at that version or later. The stream then ignores `after_id`.

## Stream loop operations

The loop has two operations:

| Operation | Description |
| --- | --- |
| `Sync(hints)` | Maybe fetch database state. If newer state is observed, emit required client events, update local cursors, and configure the relay target. Triggered by pubsub notifications and the sync poller. |
| `Part(history_version, generation_attempt, seq, content)` | Emit one live preview part. The operation succeeds only if the part matches local watermarks (history version, generation attempt, and seq) and the attempt is not retired. Triggered by the relay forwarder. |

The loop processes one operation at a time. It must not process another input halfway through a `Sync` or `Part`.

## Sync operation

`Sync` input fields include:

- `snapshot_version` optional int64;
- `history_version` optional int64;
- `queue_version` optional int64;
- `retry_state_version` optional int64;
- `status` optional string;
- `worker_id` optional string;
- `generation_attempt` optional int64.

`Sync` uses its hints to decide whether to fetch from the database:

1. If `snapshot_version` is present and `snapshot_version <= local.snapshot_version`, return no-op.
2. Compare each present input field to local state:
    - `history_version > local.history_version`;
    - `queue_version > local.queue_version`;
    - `retry_state_version > local.retry_state_version`;
    - `status != local.status`;
    - `worker_id != local.worker_id`;
    - `generation_attempt != local.generation_attempt`.
3. If none of the above conditions indicate that local state may be stale, return no-op.
4. Otherwise fetch from the database.

After fetching, if `db.snapshot_version <= local.snapshot_version`, return no-op. Otherwise apply the database result.

The endpoint's initial bootstrap fetch skips the hint check in steps 1 to 3, fetches unconditionally, and applies the database result the same way. Because it runs against the null local state, every database field is newer and the full state is emitted, except the messages and the queue that last changed before the version in the client's `snapshot_version` parameter.

Applying the database result means, in deterministic order:

1. If `db.history_version > local.history_version`, run message synchronization.
2. If `db.queue_version > local.queue_version`, run queue synchronization.
3. If `db.status != local.status`, run status synchronization.
4. If `db.status = error` and `db.history_version > local.error_history_version`, run error synchronization.
5. If `db.status = requires_action` and `db.history_version > local.action_required_history_version`, run action-required synchronization.
6. If `db.retry_state_version > local.retry_state_version`, run retry-state synchronization.
7. If `db.history_version != local.history_version` or `db.generation_attempt != local.generation_attempt`, set `attempt_retired = false`. Then, if `db.retry_state` is non-null, `db.status = error`, or `db.retry_state_version > local.retry_state_version` while the history version and generation attempt are unchanged, set `attempt_retired = true`: the current generation attempt failed, so its remaining preview parts are dropped. It stays set if the retry is later cancelled. An errored chat records a new generation attempt before it streams again.
8. If `db.history_version != local.history_version` or (`db.generation_attempt != local.generation_attempt` and `db.generation_attempt != 0`), set last accepted preview part `seq = 0` and emit `preview_reset`. (`generation_attempt = 0` is the initial value for the `generation_attempt` field after the message history changes, and there are never any preview parts associated with it. Episodes created by the [Generation goroutine](#generation-goroutine) always have a generation attempt number greater than 0.)
9. If `db.generation_attempt > 0`, configure the relay forwarder with `db.worker_id`, `db.history_version`, and `db.generation_attempt`.
10. Save `snapshot_version`, `history_version`, `queue_version`, `retry_state_version`, `status`, `worker_id`, and `generation_attempt` from the db to local state.

On a stream opened with `snapshot_version`, the events of steps 1 and 2 are sorted by `snapshot_version` before step 3. Within one version, `history_reset` comes first, then `message` events by ID, then `queue_update`.

If `Sync` fetches from the database, all database reads for that `Sync` must happen in the same read transaction. This includes reading the chat row, changed messages, full-history refresh messages, queued messages, retry state, error data, and pending dynamic tool-call data.

### How pubsub notifications trigger sync

A pubsub notification is converted into:

```
Sync(
    snapshot_version?,
    history_version?,
    queue_version?,
    retry_state_version?,
    status?,
    worker_id?,
    generation_attempt?,
)
```

Each field is optional. Missing fields are ignored. `worker_id` uses a tri-state representation:

- absent means the check is ignored;
- present with a null worker means compare against a null worker;
- present with a worker ID means compare against that worker ID.

Notification fields do not directly cause client events. They only help decide whether `Sync` should fetch from the database. Only the database result decides what to emit.

### How the sync poller triggers sync

The sync poller, a helper component described in full in the [Sync poller](#sync-poller) section below, periodically reads the database state for every registered chat and delivers a hint-based `Sync` to each subscriber:

```
Sync(
    snapshot_version,
    history_version,
    queue_version,
    retry_state_version,
    status,
    worker_id,
    generation_attempt,
)
```

### Message synchronization

Message sync happens inside `Sync`.

Flow:

1. `Sync` observes `db.history_version > local.history_version`.
2. Fetch rows from `chat_messages` where `revision > local.history_version`.
3. Inspect the fetched rows.

If no fetched rows are soft-deleted:

1. Emit `message` events for rows whose revision is newer than the local known-message revision.
2. Update the known-message revision map.

If any fetched row is soft-deleted, mirror the current stream endpoint's full-refresh behavior with the addition of emitting the `history_reset` event:

1. Fetch all current non-deleted messages from the beginning in client-visible order.
2. Emit the `history_reset` event.
3. Resend all messages as `message` events.
4. Replace the known-message revision map with the revisions from the resent messages.

On a stream opened with `snapshot_version`, the stream does not fetch or resend the full history. Instead:

1. Emit one `history_reset` per revision among the soft-deleted rows, with the lowest of their IDs as `from_message_id`.
2. Emit `message` events for the rows that are not soft-deleted.

TODO (#29808): the first sync with an `after_id` fetches every row, including soft-deleted ones. It resets only when message `after_id` is deleted or missing; otherwise it skips soft-deleted rows and sends only live rows above `after_id`. This relies on messages being deleted only as a suffix of the chat (an edit deletes the edited message and every later one). Describe this here and add that invariant to the list below.

Required invariants:

- every client-visible message-history change advances the changed row revision and chat `history_version`.
- only an edit soft-deletes messages, it soft-deletes the edited message and every later one, and a soft-deleted row keeps the revision of that edit.

### Queue synchronization

Queue sync happens inside `Sync`.

Flow:

1. `Sync` observes `db.queue_version > local.queue_version`.
2. Fetch the full current queue in client-visible order.
3. Emit one `queue_update` event with the full queue.

Required invariant:

- every client-visible queue insert, update, reorder, or delete advances `queue_version`.
- `editing_since` changes are client-visible queue updates: they advance `queue_version` and the `queue_update` snapshot carries the field.

### Retry-state synchronization

Retry-state sync happens inside `Sync`.

Flow:

1. `Sync` observes `db.retry_state_version > local.retry_state_version`.
2. If `db.retry_state` is null or `db.status != running`, emit nothing.
3. Otherwise emit one `retry` event with `db.retry_state` as the payload.

Required invariant:

- every client-visible retry-state change advances `retry_state_version`.

### Status synchronization

Status sync happens inside `Sync`.

Flow:

1. Compare database status to local status.
2. If they differ, emit `status`.

### Error synchronization

Error sync happens inside `Sync`.

Flow:

1. If database status is not `error`, stop.
2. If database status is `error` and `db.history_version > local.error_history_version`, emit `error`.
3. Set `local.error_history_version = db.history_version`.

### Action-required synchronization

Action-required sync happens inside `Sync`.

Flow:

1. If database status is not `requires_action`, stop.
2. If database status is `requires_action` and `db.history_version > local.action_required_history_version`, emit `action_required`.
3. Set `local.action_required_history_version = db.history_version`.

## Sync poller

The sync poller is a replica-global helper, scoped to a single replica and shared by every stream loop running on it. Every 10 seconds, it fetches the current database snapshots for all registered chats and delivers them to the stream loops.

### Registration

Stream loops register and deregister through a mutex-backed map keyed by `chat_id`. Each map entry holds the set of subscribers for that chat, because one replica may serve multiple stream loops for the same chat. Each subscriber carries a handle the helper uses to deliver `Sync` operations into that stream loop's input.

### Polling

Every 10 seconds, the helper:

1. Acquires the mutex, snapshots the registered chat IDs and their subscribers, and releases the mutex.
2. Reads the current version columns for those chats in a single query.
3. Delivers a hint-based `Sync` to every subscriber of each returned chat, using the row's version columns as the hints.

The query is:

```sql
SELECT id, snapshot_version, history_version, queue_version,
       retry_state_version, generation_attempt, status, worker_id
FROM chats
WHERE id = ANY($1::uuid[]);
```

## Relay mechanism

We make use of a relay mechanism when there are multiple coderd replicas. If a client connects to the stream endpoint on replica A, but the chat worker that owns the chat is on replica B, the endpoint will connect to replica B and relay streaming message parts.

There exists a `GET /api/v2/chats/{chat}/stream/parts` endpoint that is responsible exclusively for streaming message parts. That endpoint talks to the chat worker on the same replica to obtain the message parts and relay them to the client.

The flow is:

1. Client connects to the `GET /api/v2/chats/{chat}/stream` endpoint.
2. The endpoint checks the database to see which replica owns the chat and resolves the replica's address.
3. The endpoint connects to the `GET /api/v2/chats/{chat}/stream/parts` endpoint on that replica.
4. The stream endpoint relays both the full chat state and the streaming message parts to the client.

Some edge cases:

- In the case where the chat worker is on the same replica as the stream endpoint, the endpoint obtains message parts directly from memory over go channels; it doesn't dial itself over WebSocket. From the perspective of the relay mechanism, this doesn't matter. The transport method is abstracted away.
- When the chat's ownership changes, the stream endpoint detects it and reconnects to the new replica.

### Relay behavior

Each streaming message part belongs to an episode, identified by `history_version` and `generation_attempt`. Within an episode, each part has a `seq` number. The first part has `seq=1`, and each later part increments `seq` by 1.

`Sync` configures the relay forwarder with:

- `worker_id`;
- `history_version`;
- `generation_attempt`.

If `worker_id` is null, the relay forwarder stops forwarding messages and, if connected to a parts endpoint, closes the connection.

If `worker_id` changes, the relay forwarder connects to the new worker's parts endpoint. If only `history_version` or `generation_attempt` changes while `worker_id` stays the same, the relay forwarder keeps the existing WebSocket connection and sends a control message over that connection to select the new episode. It should not tear down and recreate the connection just because the requested episode changed.

`Sync` configures the relay forwarder after every newer snapshot, usually with the same target. The forwarder sends a selection only on a new connection or when the target changes, because each selection makes the parts endpoint send the episode again from `seq` 1.

The forwarder must only pass parts for the currently requested episode to the stream loop.

### Parts endpoint

The parts endpoint is a WebSocket endpoint.

Connection setup:

- the URL identifies the chat ID, for example `GET /api/v2/chats/{chat}/stream/parts`;
- the endpoint accepts the connection regardless of whether the local replica owns the chat;
- after connecting, the client sends control messages over the WebSocket to choose which episode it wants.

Control message shape:

```json
{
    "history_version": 12,
    "generation_attempt": 3
}
```

Behavior after receiving an episode-selection message:

- stop sending parts for the previously selected episode;
- start serving only parts for the requested `history_version` and `generation_attempt`;
- send buffered parts for that episode if any exist;
- stream future parts for that episode as they are produced;
- if the worker has not produced parts for that episode yet, keep the connection open and emit nothing until matching parts become available;
- missing episode state is not an error;
- enforce contiguous `seq` delivery for the selected episode;
- keep reading selection messages while waiting to send parts, and if a newer selection arrives before the endpoint starts serving this one, serve only the newer one.

Only worker changes require a new parts WebSocket connection.

The endpoint uses the [Message part buffer](#message-part-buffer) to fetch parts for each episode.

### Part operation

The relay forwarder sends `Part` operations to the stream loop:

```
Part(history_version, generation_attempt, seq, content)
```

The operation succeeds only if:

```
history_version == local.history_version
generation_attempt == local.generation_attempt
local.attempt_retired == false
seq == local.last_part_seq + 1
```

If accepted:

```
emit message_part
local.last_part_seq = seq
```

If any check fails, the operation is rejected. Parts of a retired attempt are rejected before the sequence check, so they never count as a gap.

A sequence gap is an invariant violation because the parts endpoint must enforce contiguous delivery for each requested episode.

## Loop termination

The loop returns when the endpoint returns.

Expected termination causes:

- client disconnect;
- request context cancellation;
- WebSocket write failure;
- database failure after bounded retry;
- internal invariant violation.

The loop should not terminate just because:

- a stale sync hint arrives;
- a duplicate sync hint arrives;
- pubsub drops a notification;
- the relay has no parts yet for the requested episode;
- the relay connection reconnects.
