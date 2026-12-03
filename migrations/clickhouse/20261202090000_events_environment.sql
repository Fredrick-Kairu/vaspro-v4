-- +goose Up

-- Task 8.2d (data model §12): each event's environment, read from its
-- data; live where it says none (internal events, and events from before
-- client events carried it). Business reports count live events only.
ALTER TABLE events ADD COLUMN environment LowCardinality(String)
  MATERIALIZED if(JSONExtractString(data, 'environment') = 'sandbox', 'sandbox', 'live');

-- +goose Down
ALTER TABLE events DROP COLUMN environment;
