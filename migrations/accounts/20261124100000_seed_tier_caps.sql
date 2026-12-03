-- +goose Up

-- Task 7.4: OD-04's Tier 1 caps for Kenya, the conservative placeholders
-- agreed with the Phase 7 plan (23 Nov): a starter account sends at most
-- 500 SMS a day and 5,000 a month; business and above have no tier cap
-- (only their own limits). Staff change them later (the console, Phase
-- 10). tier_caps is global, with no RLS. An addition to data model §4's
-- seed data.
INSERT INTO accounts.tier_caps (country_code, tier, metric, period, value) VALUES
  ('KE', 'starter', 'sms_messages', 'day', 500),
  ('KE', 'starter', 'sms_messages', 'month', 5000);

-- +goose Down
DELETE FROM accounts.tier_caps
WHERE country_code = 'KE' AND tier = 'starter' AND metric = 'sms_messages' AND period IN ('day', 'month');
