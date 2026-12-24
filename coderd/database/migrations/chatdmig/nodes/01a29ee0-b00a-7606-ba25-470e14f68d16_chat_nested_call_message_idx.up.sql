-- requires: 01a1b58c-24fa-7d7d-91d6-202388cf7cc8_adopt_chatd_schema
-- requires: 01a28fa0-8f0e-73b7-80a3-69cbaaa0c422_chat_nested_calls

-- A client loads the nested calls of the messages it shows, not the whole
-- journal of the chat (fork issue #727). ListChatNestedCalls pages in this
-- order, so a bound on the assistant message starts the scan at the first
-- call of that message. The older index orders by start time only, so the
-- same read would scan every older call of the chat.
CREATE INDEX chat_nested_calls_message_idx
    ON chat_nested_calls (chat_id, assistant_message_id, created_at, request_id);
