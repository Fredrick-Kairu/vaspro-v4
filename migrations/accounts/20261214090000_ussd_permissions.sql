-- +goose Up

-- Task 11.4 (data model §14): the USSD permissions for the built-in
-- roles. Every role reads USSD apps and menus; Developer also creates and
-- changes them, and edits, publishes and rolls back menus; Admin's '*'
-- already covers both. These rows are VASPRO's own seeded reference data
-- (20261103090000), not client data; custom roles are untouched.
UPDATE accounts.roles SET permissions = permissions || '{ussd:read,ussd:manage}'
  WHERE id = '019a0000-0000-7000-8000-000000000002' AND tenant_id IS NULL;   -- Developer
UPDATE accounts.roles SET permissions = permissions || '{ussd:read}'
  WHERE id IN ('019a0000-0000-7000-8000-000000000003',                      -- Finance
               '019a0000-0000-7000-8000-000000000004') AND tenant_id IS NULL; -- Viewer

-- +goose Down
UPDATE accounts.roles
  SET permissions = array_remove(array_remove(permissions, 'ussd:read'), 'ussd:manage')
  WHERE id IN ('019a0000-0000-7000-8000-000000000002', '019a0000-0000-7000-8000-000000000003',
               '019a0000-0000-7000-8000-000000000004') AND tenant_id IS NULL;
