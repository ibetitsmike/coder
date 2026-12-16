-- requires: 01a1b58c-24fa-7d7d-91d6-202388cf7cc8_adopt_chatd_schema

-- An attach_file or propose_plan call records the file it stored under its
-- tool-call ID, in the transaction that stores the file. A replay of the call
-- finds the record and returns that file instead of storing a second copy and
-- taking a second attachment slot. The tool-call ID is derived from the chat,
-- the assistant message of the step and the provider call ID, and the key
-- adds the chat, so a record never answers a call of another chat or step.
--
-- The row holds metadata only: no arguments and no file content. plan_path is
-- set only for a propose_plan call that gave no path, and is the plan path
-- chatd resolved for the chat, so a replay returns it without asking the
-- workspace again. A path the model gave is never stored: the replay reads it
-- from the call input, which is the same on every run of the call.
-- file_id has no foreign key on purpose. The attachment cap deletes the
-- oldest chat_files row, and the record must outlive that row: a cascade
-- would drop the record and let a replay store the file again, and a
-- restrict would block the eviction. A replay that finds the record without
-- its file reports that the file was removed and stores nothing. A call can
-- replay for as long as its chat exists, so the chat delete removes the rows.
CREATE TABLE chat_tool_call_files (
    chat_id uuid NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
    tool_call_id uuid NOT NULL,
    file_id uuid NOT NULL,
    plan_path text,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (chat_id, tool_call_id)
);

COMMENT ON TABLE chat_tool_call_files IS 'Files that attach_file and propose_plan calls stored, so that a replayed call returns its file without storing it again.';
