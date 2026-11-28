-- requires: 01a1b58c-24fa-7d7d-91d6-202388cf7cc8_adopt_chatd_schema
-- requires: 01a21f0f-c938-7cef-8dc8-cf9802b5fa40_sandbox_operations

-- The lease of the worker that drives the runtime for a claimed operation.
-- The worker renews it while it runs and clears it when it stops. A newer
-- build of the workspace waits while an older operation holds a live lease.
-- An operation that an older binary claimed has none, so nothing waits on it.
ALTER TABLE sandbox_operations ADD COLUMN lease_expires_at timestamptz;
