-- requires: 01a1b58c-24fa-7d7d-91d6-202388cf7cc8_adopt_chatd_schema
-- requires: 01a28273-8d4e-7e50-889f-7aca3abce454_chat_staged_file_queue

-- A client names each logical upload with an upload ID that it keeps across
-- retries. The row serializes the requests of one upload and remembers a
-- cancel, so a retry after a lost response returns the file that the first
-- request stored, and a request that arrives after a cancel stores nothing.
CREATE TABLE chat_staged_file_uploads (
    chat_id uuid NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
    upload_id uuid NOT NULL,
    canceled boolean NOT NULL DEFAULT false,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (chat_id, upload_id)
);

COMMENT ON TABLE chat_staged_file_uploads IS 'Client upload IDs of staged chat files. A canceled upload ID never stores a file.';

CREATE INDEX chat_staged_file_uploads_created_at_idx ON chat_staged_file_uploads (created_at);

ALTER TABLE chat_staged_files ADD COLUMN upload_id uuid;

COMMENT ON COLUMN chat_staged_files.upload_id IS 'The client upload ID that stored the file, if any.';

CREATE UNIQUE INDEX chat_staged_files_upload_id_idx ON chat_staged_files (chat_id, upload_id) WHERE upload_id IS NOT NULL;
