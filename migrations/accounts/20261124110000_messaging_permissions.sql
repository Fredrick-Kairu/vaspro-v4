-- +goose Up

-- Task 7.2 (data model §11): the messaging permissions for the built-in
-- roles. Every role reads messages; Developer also sends and manages
-- campaigns and limits; Admin's '*' already covers all three. These rows
-- are VASPRO's own seeded reference data (20261103090000), not client
-- data; custom roles are untouched. Approved with the spec, 24 Nov.
UPDATE accounts.roles SET permissions = permissions || '{messaging:read,messaging:send,messaging:manage}'
  WHERE id = '019a0000-0000-7000-8000-000000000002' AND tenant_id IS NULL;   -- Developer
UPDATE accounts.roles SET permissions = permissions || '{messaging:read}'
  WHERE id IN ('019a0000-0000-7000-8000-000000000003',                      -- Finance
               '019a0000-0000-7000-8000-000000000004') AND tenant_id IS NULL; -- Viewer

-- +goose Down
UPDATE accounts.roles
  SET permissions = array_remove(array_remove(array_remove(permissions, 'messaging:read'), 'messaging:send'), 'messaging:manage')
  WHERE id IN ('019a0000-0000-7000-8000-000000000002', '019a0000-0000-7000-8000-000000000003',
               '019a0000-0000-7000-8000-000000000004') AND tenant_id IS NULL;
