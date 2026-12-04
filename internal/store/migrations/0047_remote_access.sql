-- +goose Up
-- Remote access: a cloud account maps to one local user, so roles,
-- preferences and audit entries are the same at home and away.
--   cloud_account_id  the Raikada cloud account this user is; NULL for a
--                     user that only exists on this recorder
--   cloud_linked_at   when the link was made
--   cloud_role_cap    '' or a role name: the most this user may be when
--                     they come in through the cloud, whatever the cloud
--                     says
ALTER TABLE local_users ADD COLUMN cloud_account_id TEXT;
ALTER TABLE local_users ADD COLUMN cloud_linked_at TEXT;
ALTER TABLE local_users ADD COLUMN cloud_role_cap TEXT NOT NULL DEFAULT '';
CREATE UNIQUE INDEX local_users_cloud_account ON local_users(cloud_account_id)
  WHERE cloud_account_id IS NOT NULL;

-- +goose Down
DROP INDEX local_users_cloud_account;
ALTER TABLE local_users DROP COLUMN cloud_role_cap;
ALTER TABLE local_users DROP COLUMN cloud_linked_at;
ALTER TABLE local_users DROP COLUMN cloud_account_id;
