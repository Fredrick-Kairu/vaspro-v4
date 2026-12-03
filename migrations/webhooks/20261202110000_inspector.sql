-- +goose Up
-- The webhook inspector (task 8.4, OQ-41).
--
-- A change feed: every insert and update of a delivery stamps the
-- writing transaction's ID, so the log can answer "what changed since"
-- from a snapshot's xmin. A transaction still open when a client reads
-- has an ID at or above that xmin, so its rows come in a later poll;
-- none is missed, and a delivery may come twice.
ALTER TABLE webhooks.deliveries ADD COLUMN change_xid bigint NOT NULL DEFAULT 0;

-- +goose StatementBegin
CREATE FUNCTION webhooks.stamp_delivery_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  NEW.change_xid := pg_current_xact_id()::text::bigint;
  RETURN NEW;
END $$;
-- +goose StatementEnd

CREATE TRIGGER deliveries_stamp_change BEFORE INSERT OR UPDATE ON webhooks.deliveries
  FOR EACH ROW EXECUTE FUNCTION webhooks.stamp_delivery_change();
CREATE INDEX deliveries_changes ON webhooks.deliveries (tenant_id, change_xid, id);

-- Retention: an attempt's answer (its body and headers) is cleared 30
-- days on, keeping its status, outcome and timing; a finished delivery
-- and its attempts are deleted 90 days after it finished. The sweep is
-- webhooks_system's; the service still deletes nothing here.
ALTER TABLE webhooks.delivery_attempts ADD COLUMN trimmed_at timestamptz;
ALTER TABLE webhooks.delivery_attempts ADD CONSTRAINT delivery_attempts_trimmed
  CHECK (trimmed_at IS NULL OR (response_body IS NULL AND response_headers IS NULL AND NOT response_truncated));
CREATE INDEX delivery_attempts_untrimmed ON webhooks.delivery_attempts (started_at) WHERE trimmed_at IS NULL;
CREATE INDEX deliveries_finished ON webhooks.deliveries (completed_at) WHERE completed_at IS NOT NULL;

GRANT UPDATE (response_headers, response_body, response_truncated, trimmed_at)
  ON webhooks.delivery_attempts TO webhooks_system;
GRANT DELETE ON webhooks.deliveries, webhooks.delivery_attempts TO webhooks_system;
CREATE POLICY system_update ON webhooks.delivery_attempts FOR UPDATE TO webhooks_system USING (true) WITH CHECK (true);
CREATE POLICY system_delete ON webhooks.delivery_attempts FOR DELETE TO webhooks_system USING (true);
CREATE POLICY system_delete ON webhooks.deliveries FOR DELETE TO webhooks_system USING (true);

-- +goose Down
DROP POLICY system_delete ON webhooks.deliveries;
DROP POLICY system_delete ON webhooks.delivery_attempts;
DROP POLICY system_update ON webhooks.delivery_attempts;
REVOKE DELETE ON webhooks.deliveries, webhooks.delivery_attempts FROM webhooks_system;
REVOKE UPDATE (response_headers, response_body, response_truncated, trimmed_at)
  ON webhooks.delivery_attempts FROM webhooks_system;
DROP INDEX webhooks.deliveries_finished;
DROP INDEX webhooks.delivery_attempts_untrimmed;
ALTER TABLE webhooks.delivery_attempts DROP CONSTRAINT delivery_attempts_trimmed;
ALTER TABLE webhooks.delivery_attempts DROP COLUMN trimmed_at;
DROP INDEX webhooks.deliveries_changes;
DROP TRIGGER deliveries_stamp_change ON webhooks.deliveries;
DROP FUNCTION webhooks.stamp_delivery_change();
ALTER TABLE webhooks.deliveries DROP COLUMN change_xid;
