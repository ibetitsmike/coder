-- requires: 01a1b58c-24fa-7d7d-91d6-202388cf7cc8_adopt_chatd_schema
-- requires: 01a2822f-746e-78c4-9bda-52c66eef4501_chat_staged_files

-- A staged file that a queued owner message holds is queued. It is not
-- deliverable until the queued message enters the chat history, where it
-- becomes pending.
ALTER TABLE chat_staged_files
    DROP CONSTRAINT chat_staged_files_state_check,
    ADD CONSTRAINT chat_staged_files_state_check CHECK (state IN ('uploading', 'staged', 'queued', 'pending', 'delivering', 'delivered', 'failed')),
    ADD COLUMN queued_message_id bigint REFERENCES chat_queued_messages(id) ON DELETE SET NULL,
    ADD CONSTRAINT chat_staged_files_queued_message_check CHECK (state <> 'queued' OR queued_message_id IS NOT NULL),
    ADD CONSTRAINT chat_staged_files_submitted_message_check CHECK (state IN ('uploading', 'staged', 'queued') OR message_id IS NOT NULL);

COMMENT ON COLUMN chat_staged_files.queued_message_id IS 'The queued owner message that holds the file while it is queued.';
COMMENT ON COLUMN chat_staged_files.target_workspace_id IS 'The workspace that the file may be delivered to. It is the binding of the chat when the owner sent the file, or the first binding after that. A file is never delivered to another workspace.';

CREATE INDEX chat_staged_files_queued_message_idx ON chat_staged_files (queued_message_id) WHERE queued_message_id IS NOT NULL;

-- A queued message that leaves the queue without entering the history,
-- such as a discarded entry or a cleared queue, gives its files back to the
-- chat. A promotion moves its files to the history first, so this finds
-- none of them.
CREATE FUNCTION release_chat_staged_files_of_queued_message() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    UPDATE chat_staged_files
    SET state = 'staged', queued_message_id = NULL, target_workspace_id = NULL, updated_at = now()
    WHERE queued_message_id = OLD.id AND state = 'queued';
    RETURN OLD;
END;
$$;

CREATE TRIGGER trigger_release_chat_staged_files_of_queued_message BEFORE DELETE ON chat_queued_messages
    FOR EACH ROW EXECUTE FUNCTION release_chat_staged_files_of_queued_message();

-- A file that the owner sent while the chat had no workspace goes to the
-- first workspace that the chat binds. The binding update locks the chat
-- row, which every send also locks, so no send misses it.
CREATE FUNCTION pin_chat_staged_files_to_first_binding() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    UPDATE chat_staged_files
    SET target_workspace_id = NEW.workspace_id, updated_at = now()
    WHERE chat_id = NEW.id AND target_workspace_id IS NULL AND state IN ('queued', 'pending', 'failed');
    RETURN NULL;
END;
$$;

CREATE TRIGGER trigger_pin_chat_staged_files_to_first_binding AFTER UPDATE OF workspace_id ON chats
    FOR EACH ROW WHEN (NEW.workspace_id IS NOT NULL AND NEW.workspace_id IS DISTINCT FROM OLD.workspace_id)
    EXECUTE FUNCTION pin_chat_staged_files_to_first_binding();
