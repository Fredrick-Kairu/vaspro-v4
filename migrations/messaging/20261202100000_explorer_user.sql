-- +goose Up
-- The dashboard user who sent a message from the API explorer (task
-- 8.3, OQ-40): it ran as the account's sandbox client, so this is what
-- says who. Set at insert (the service may insert every column), never
-- updated (no role has UPDATE on it), and only on sandbox messages: the
-- explorer never has a live token.
ALTER TABLE messaging.messages
  ADD COLUMN explorer_user_id uuid,
  ADD CONSTRAINT messages_explorer_sandbox_only CHECK (explorer_user_id IS NULL OR environment = 'sandbox');

-- +goose Down
ALTER TABLE messaging.messages
  DROP CONSTRAINT messages_explorer_sandbox_only,
  DROP COLUMN explorer_user_id;
