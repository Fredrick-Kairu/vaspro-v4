-- +goose Up

-- Task 10.2 (data model §13, OQ-53): the applications permissions for
-- the built-in roles. Every role reads applications; Developer also
-- drafts, submits, chooses and withdraws; Admin's '*' already covers
-- both. These rows are VASPRO's own seeded reference data
-- (20261103090000), not client data; custom roles are untouched.
UPDATE accounts.roles SET permissions = permissions || '{applications:read,applications:manage}'
  WHERE id = '019a0000-0000-7000-8000-000000000002' AND tenant_id IS NULL;   -- Developer
UPDATE accounts.roles SET permissions = permissions || '{applications:read}'
  WHERE id IN ('019a0000-0000-7000-8000-000000000003',                      -- Finance
               '019a0000-0000-7000-8000-000000000004') AND tenant_id IS NULL; -- Viewer

-- +goose Down
UPDATE accounts.roles
  SET permissions = array_remove(array_remove(permissions, 'applications:read'), 'applications:manage')
  WHERE id IN ('019a0000-0000-7000-8000-000000000002', '019a0000-0000-7000-8000-000000000003',
               '019a0000-0000-7000-8000-000000000004') AND tenant_id IS NULL;
