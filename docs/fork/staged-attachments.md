# Staged attachments

This page is for a user who attaches files to a Coder Agents chat that has no running workspace yet.
It explains when Coder holds a file, how the file reaches the workspace, and what you see while it waits.
For limits and the organization policy, refer to [Staged attachment administration](./staged-attachment-administration.md).
Like the other pages in `docs/fork`, it isn't in `docs/manifest.json`.

Staged attachments exist only with the `fork-staged-attachments` experiment.
Start the server with `--experiments=fork-staged-attachments` or set `CODER_EXPERIMENTS` to include `fork-staged-attachments`.
A fork experiment is not safe for production use and can change or be removed at any time.

## Which files Coder stages

Coder Agents sends a file the model can read, such as a small image or a text file, with the message as before.
It resizes a large photo to fit, as before.

Two kinds of files can't go with the message:

- A file whose type the model can't read inline, such as an archive or a binary.
- A file larger than 10&nbsp;MiB that Coder can't resize, such as a large PDF or a GIF.

When the chat has a running workspace with a connected agent, the composer uploads such a file straight to the workspace, as before.
Your organization's limits on file type and file size also apply to that direct upload.
When it doesn't, Coder stages the file.
It stores the file on the server and copies it to the workspace once the chat has one.

You can stage files in a new chat and in an existing chat that has no running workspace.
A read-only chat doesn't stage files.

## What you see in the composer

A staged file appears as a chip under the message box.
The chip shows one of these statuses:

| Status                                            | Meaning                                         |
|---------------------------------------------------|-------------------------------------------------|
| **Staging** with a percentage                     | The browser is still uploading the file.        |
| **Copied to the workspace once the chat has one** | Coder holds the file and waits for a workspace. |
| An error message                                  | The upload failed or the server refused it.     |

When the upload fails, the chip offers a retry button and a remove button.
In an existing chat, the retry sends the file again under the same upload ID, so the server never stores it twice.
In a new chat, the retry clears the error, and the next send uploads the file again with a new chat and a new upload ID.
Select the remove button to drop the file and free its space.

An existing chat keeps its staged files on the server, so they're still there after you reload the page.

When you send while Coder is still loading the list of staged files, the composer asks you to wait.
The message says **Wait for staged files to load before sending.**

## What you see in a sent message

A sent or queued message shows a chip for each staged file:

| Status                                        | Meaning                                                       |
|-----------------------------------------------|---------------------------------------------------------------|
| **Waiting for a workspace**                   | Coder holds the file until the chat's workspace is ready.     |
| **Copying to the workspace**                  | Coder is copying the file now.                                |
| A workspace file chip with the path           | The file is in the workspace at that path.                    |
| An error with a retry button                  | The copy failed. Select the retry button to try again.        |
| **Checking status** or **Status unavailable** | The composer can't load the file's status at the moment.      |
| **No longer staged**                          | Coder no longer holds the file, for example after it expired. |

## How the file reaches the workspace

When you send or queue a message with a staged file, Coder ties the file to the chat's workspace.
A chat with no workspace yet ties the file to the first workspace that the chat gets.
Coder never copies the file to another workspace.

Coder waits until that workspace runs and its agent connects.
A stopped workspace doesn't use up an attempt, so the file waits until the workspace starts or the file expires.
Coder polls for files to copy every 10&nbsp;seconds, so a copy starts at a later poll, not right when the workspace is ready.

Before each copy, Coder checks again that the chat owner is active, can still read the workspace, and has SSH access to it.
When one of these checks fails, the file fails with **The chat owner can no longer use the workspace of the chat.**

Coder copies the file to this directory in the workspace:

```text
~/.coder/chats/<chat ID>/files
```

The file name starts with the staged file's ID, followed by the original name.
When that name is already taken, Coder adds a suffix, so the copy never replaces a file in the workspace.

After the copy, Coder adds a message to the chat with the workspace path of the file.
The message says that it comes from Coder, not from you, and it doesn't start a new turn.
While the chat is in a turn, Coder waits until the turn ends before it adds the message.
Coder then deletes its stored copy of the file.

## What the model sees

Before the copy, the model sees only a note that you attached a file for the workspace.
It doesn't see the file's bytes or a path.
After the copy, the model sees the message with the real workspace path.
The model never sees a path before the file is there.

## Edit, queue, and remove

A queued message keeps its staged files.
When you delete a queued message, its files go back to the composer's staged list.
When you edit a queued message and remove a file, Coder deletes that file.

When you edit a sent message and remove a file, Coder deletes the file and cancels its upload ID.
A copy that is already in the workspace stays there.
When Coder is copying that file at that moment, the file stays until the copy ends, and then fails with **The message with the file was edited or removed.**
An edit that keeps the file keeps its state, so a waiting file still waits and a delivered file stays delivered.

## Retry a failed copy

Coder tries a copy up to five times.
After that, the file fails with **Coder could not copy the file to the workspace after 5 attempts.**
Select the retry button on the chip to try again.
Only the chat owner can retry, and a retry after the fifth attempt gets one more attempt.

A retry can't help in these cases, so you need to upload the file again:

- The chat now uses another workspace.
- The file expired.
- The stored copy of the file is damaged.

## Limitations

- A new chat holds its staged files only in the open browser tab until you send the first message.
  When you reload or leave the page before that, the files are gone and you need to attach them again.
- A failed upload in the composer is gone after a reload.
- When you switch the organization of a new chat, the composer removes the files that wait for a workspace.
- Coder deletes a staged file at the end of the retention period, even when it is still waiting.
  The default retention period is 24&nbsp;hours.
- The message that gives the workspace path appears as a user message in the chat.
- Coder asks the agent for the home directory of the workspace user.
  When the agent's upload check uses another home directory, the copy fails and writes nothing elsewhere.
