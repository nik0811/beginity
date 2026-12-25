BEGIN;
DROP INDEX IF EXISTS sessions_family_idx;
ALTER TABLE sessions DROP COLUMN IF EXISTS revoked_reason, DROP COLUMN IF EXISTS device_label, DROP COLUMN IF EXISTS family_id;
DROP INDEX IF EXISTS auth_challenges_destination_idx;
ALTER TABLE auth_challenges DROP COLUMN IF EXISTS requester_ip_hash, DROP COLUMN IF EXISTS display_name;
COMMIT;
