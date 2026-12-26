# Stored files

This page documents the stored files of this fork's `main`.
It is for a Coder Agents user who wants to attach a file that the model can't read, and for the administrator who sets the maximum size.
Like the other pages in `docs/fork`, it isn't in `docs/manifest.json`.

Stored files exist only with the `fork-chat-stored-files` experiment.
Start the server with `--experiments=fork-chat-stored-files` or set `CODER_EXPERIMENTS` to include `fork-chat-stored-files`.
A fork experiment is not safe for production use and can change or be removed at any time.

## Attach a file

Attach the file in the chat input as you attach an image.
The model can't read a file over 10 MiB, or a file that isn't an image, a PDF, or text.
Coder makes a large image smaller first.
Where such a file goes depends on the workspace of the chat:

- **With a running workspace**, the file is uploaded into the workspace.
  The maximum size on this page doesn't apply.
- **Without one**, the file stays in the chat as a stored file.
  So does a file of up to 10 MiB whose type your browser doesn't know, also with a running workspace.

The attachment shows the progress of the upload, and removing it cancels the upload.
When the server is busy, the chat input waits and tries again.
If the upload still fails, or the connection is lost, select the retry icon at the bottom left of the attachment.
After the upload, a stored file stays in your draft when you reload the page.
You can download it from the message at any time.

## What the agent does

The agent gets the name, the type, the size, and the ID of a stored file, but not its content.
When it needs the file, it saves a copy with the `save_chat_file` tool into `~/.coder/chats/<chat ID>/files` in the workspace.
The chat needs a workspace for that, and the owner of the chat must be allowed to write to it.
A second copy gets a new name, such as `report_2.zip`, so nothing is overwritten.
A subagent can save a file of its parent chat when the parent gives it the ID.

## Limits

- **Size**: 50 MiB by default.
  To change it, go to **AI Settings** > **Coder Agents** > **Deployment settings** > **Attached files** and enter a size of up to 100 MiB.
  This requires permission to change the deployment settings.
  A file of up to 10 MiB that the model can read is always accepted.
- **Memory**: the server holds a whole upload in memory, so each server takes two uploads over 10 MiB at the same time.
- **Files per chat**: 50 by default, set with `CODER_CHAT_MAX_ATTACHMENTS_PER_CHAT`.
  Stored files count like other attachments.
  A new file over this limit deletes the oldest files of the chat.
  The message then shows the attachment as expired, and the agent asks you to attach it again when it needs it.
  A copy in the workspace stays.

## Turn it off

Without the experiment, you can still download stored files from old messages, but the agent can't save them.
A message with a stored file in your draft is refused, and the draft stays.
Remove the file to send the message.
