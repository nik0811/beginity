-- Passwordless email sign-in (the mobile app's product decision) and
-- rotating refresh sessions with reuse detection.
BEGIN;

ALTER TABLE auth_challenges
  ADD COLUMN display_name text CHECK (display_name IS NULL OR length(btrim(display_name)) BETWEEN 2 AND 60),
  ADD COLUMN requester_ip_hash bytea;

CREATE INDEX auth_challenges_destination_idx
  ON auth_challenges (destination_hash, purpose, created_at DESC)
  WHERE consumed_at IS NULL;

ALTER TABLE sessions
  ADD COLUMN family_id uuid NOT NULL DEFAULT gen_random_uuid(),
  ADD COLUMN device_label text NOT NULL DEFAULT '' CHECK (length(device_label) <= 80),
  ADD COLUMN revoked_reason text CHECK (revoked_reason IS NULL OR revoked_reason IN
    ('rotated', 'signed_out', 'signed_out_everywhere', 'revoked_by_user', 'refresh_reuse', 'expired', 'account_deleted'));

CREATE INDEX sessions_family_idx ON sessions (family_id);

COMMIT;
