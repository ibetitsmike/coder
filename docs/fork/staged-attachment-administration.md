# Staged attachment administration

This page is for an organization administrator who sets the limits and the file types of staged attachments in Coder Agents.
It covers the defaults, the policy API, the errors that users get, and how Coder cleans up stored files.
For what users see in a chat, refer to [Staged attachments](./staged-attachments.md).
Like the other pages in `docs/fork`, it isn't in `docs/manifest.json`.

Staged attachments exist only with the `fork-staged-attachments` experiment.
Start the server with `--experiments=fork-staged-attachments` or set `CODER_EXPERIMENTS` to include `fork-staged-attachments`.
A fork experiment is not safe for production use and can change or be removed at any time.

## How staging works

Coder stages a file that can't go inline with a message when the chat has no running workspace.
The server stores the file in its database, apart from the chat's scratch directory and from the workspace.
When the chat's workspace runs and its agent connects, Coder copies the file to `~/.coder/chats/<chat ID>/files` in the workspace.
Coder then deletes its stored copy.

A chat with a running workspace keeps the direct upload to the workspace, and small files the model can read keep going inline with the message.

With the experiment on, the policy's media type rules and `max_file_bytes` also apply to a direct upload.
A direct upload that the policy refuses returns status 415 for its media type or status 413 for its size.
A direct upload doesn't count against `max_chat_bytes`, `max_chat_files`, or `max_organization_bytes`.
Inline attachments don't use the policy.

## Defaults

Each organization starts with these limits:

| Limit                    | Default               | Allowed range                               |
|--------------------------|-----------------------|---------------------------------------------|
| `max_file_bytes`         | 25&nbsp;MiB           | 1&nbsp;byte to 100&nbsp;MiB                 |
| `max_chat_bytes`         | 100&nbsp;MiB          | 1&nbsp;byte to 1&nbsp;GiB                   |
| `max_chat_files`         | 20 files              | 1 to 1000 files                             |
| `max_organization_bytes` | 500&nbsp;MiB          | 1&nbsp;byte to 100&nbsp;GiB                 |
| `retention_seconds`      | 86400 (24&nbsp;hours) | 3600 to 604800 (1&nbsp;hour to 7&nbsp;days) |

By default, Coder allows every media type.

The chat and organization limits count every staged file that Coder hasn't delivered yet, including files that are still uploading or that failed.
A delivered file stops counting, and Coder deletes its stored bytes.
Coder reserves the space before the upload starts, so two uploads at once can't go over a limit together.

## Read the policy

There is no page for the policy in the web UI.
You read and change it with the API.

To read the policy of an organization, send this request:

```shell
curl -H "Coder-Session-Token: $CODER_SESSION_TOKEN" \
  "$CODER_URL/api/v2/chats/fork/organizations/<organization>/staged-file-policy"
```

The response has three parts:

- `organization` holds the values that you stored, with `null` for each limit that you didn't set.
- `default` holds the built-in defaults.
- `effective` holds the values that Coder enforces.

Reading the policy requires read access to chat model configurations in the organization.
Without it, the request returns status 404.

## Change the policy

To change the policy, send the whole policy with `PUT`:

```shell
curl -X PUT -H "Coder-Session-Token: $CODER_SESSION_TOKEN" \
  -H "Content-Type: application/json" \
  "$CODER_URL/api/v2/chats/fork/organizations/<organization>/staged-file-policy" \
  -d '{
    "max_file_bytes": 52428800,
    "max_chat_files": 10,
    "retention_seconds": 172800,
    "allowed_media_types": ["application/*", "text/*"],
    "blocked_media_types": ["application/x-msdownload"]
  }'
```

A `PUT` replaces the stored policy.
A limit that you leave out goes back to its default, and a media type list that you leave out becomes empty.

Changing the policy requires update access to chat model configurations in the organization.
A user who can read the policy but can't change it gets status 403.
A value out of range returns status 400 with **Invalid staged file policy.** and a message for each field, such as **Must be between 3600 and 604800.**

Go clients can use `ForkOrganizationStagedFilePolicy` and `UpdateForkOrganizationStagedFilePolicy` in `codersdk`.

## Media types

`allowed_media_types` and `blocked_media_types` each hold up to 64 patterns.
A pattern is either `type/subtype`, such as `application/zip`, or `type/*`, such as `image/*`.
Coder trims, lowercases, and deduplicates the patterns.

Coder checks the media type of each upload this way:

1. It drops parameters, such as `charset`, and lowercases the type.
1. It uses `application/octet-stream` when the browser sends a type it can't parse.
1. It refuses the file when a blocked pattern matches.
1. It accepts the file when the allowed list is empty or a pattern on it matches.

A blocked pattern wins over an allowed one.
The browser picks the media type, so treat the lists as a guard against mistakes, not as a malware filter.

## Errors that users get

The server enforces every limit, whatever the browser sends:

| Status | Cause                                                                      |
|--------|----------------------------------------------------------------------------|
| 400    | The file name isn't valid, or the body doesn't match its declared length.  |
| 409    | The chat already holds the most files it can, or the upload was canceled.  |
| 411    | The request has no `Content-Length`.                                       |
| 413    | The file, the chat's total, or the organization's total is over its limit. |
| 415    | The policy doesn't allow the file's media type.                            |

When the organization's total is full, the error asks the user to try again after some files are delivered or expire.

## Delivery checks

Each Coder replica polls for files to deliver every 10&nbsp;seconds.
It copies the files of a chat one at a time, oldest first.

Before each copy, Coder checks again, as the chat owner, that:

- The owner's account is active.
- The owner can read the chat's workspace and has SSH access to it.
- The chat still uses the workspace that the file belongs to.

When a check fails, the file fails and Coder doesn't copy it.
When the workspace is stopped or its agent isn't connected, the file waits and doesn't use up an attempt.

Coder tries each file up to five times, and one attempt times out after 15&nbsp;minutes.
On a later attempt, Coder reuses a copy from an earlier attempt when its size and SHA-256 match, and otherwise writes under a new name.
Coder never replaces an existing file in the workspace.

When the experiment is off, Coder doesn't deliver files, and staged files wait until the experiment is back on or they expire.

## Retention and cleanup

Coder sets the expiry of a file when the upload starts, from the retention period in effect at that moment.
A policy change applies only to files uploaded after it.

Coder deletes these rows in its regular database purge, even with the experiment off:

- Every staged file past its expiry, in any state.
  A file that a replica is delivering at that moment stays until the delivery ends.
- An upload that received no data for 15&nbsp;minutes.
- Upload IDs older than 8&nbsp;days, which the browser uses to retry an upload safely.

When Coder deletes a file that a sent message holds, that message's chip shows **No longer staged**.

## Limitations

- The policy has no web UI.
- Coder stores staged files in its database until delivery or expiry, so the organization limit also bounds the database space they use.
- A user who isn't the chat owner sees the retry button on a failed file, but the retry returns status 403.
- Nothing wakes the deliverer when a workspace becomes ready, so a delivery starts at a later poll.
