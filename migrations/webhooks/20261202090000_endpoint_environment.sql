-- +goose Up

-- Task 8.2d (data model §12, OQ-35): an endpoint is live or sandbox, set
-- when it's created and never changed (webhooks_service may update only
-- the columns 5.1 granted). Events go only to endpoints of their
-- environment. Existing endpoints are live.
ALTER TABLE webhooks.endpoints
  ADD COLUMN environment text NOT NULL DEFAULT 'live' CHECK (environment IN ('live', 'sandbox'));
DROP INDEX webhooks.endpoints_tenant;
CREATE INDEX endpoints_tenant ON webhooks.endpoints (tenant_id, environment) WHERE deleted_at IS NULL;

-- +goose Down
DROP INDEX webhooks.endpoints_tenant;
CREATE INDEX endpoints_tenant ON webhooks.endpoints (tenant_id) WHERE deleted_at IS NULL;
ALTER TABLE webhooks.endpoints DROP COLUMN environment;
