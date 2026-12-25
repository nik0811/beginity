-- A device key the phone unlocks with Face ID or a fingerprint, then uses
-- to sign a one-time challenge. The private key never reaches the server.
BEGIN;

CREATE TABLE biometric_devices (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  public_key bytea NOT NULL CHECK (octet_length(public_key) = 32),
  device_label text NOT NULL DEFAULT '' CHECK (length(device_label) <= 80),
  created_at timestamptz NOT NULL DEFAULT now(),
  last_used_at timestamptz,
  revoked_at timestamptz
);

CREATE UNIQUE INDEX biometric_devices_active_key_uq
  ON biometric_devices (public_key) WHERE revoked_at IS NULL;

CREATE INDEX biometric_devices_user_idx
  ON biometric_devices (user_id) WHERE revoked_at IS NULL;

CREATE TABLE biometric_challenges (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  device_id uuid NOT NULL REFERENCES biometric_devices(id) ON DELETE CASCADE,
  challenge_hash bytea NOT NULL CHECK (octet_length(challenge_hash) = 32),
  expires_at timestamptz NOT NULL,
  consumed_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX biometric_challenges_device_idx
  ON biometric_challenges (device_id, created_at DESC);

GRANT SELECT, INSERT, UPDATE, DELETE ON biometric_devices, biometric_challenges TO beginity_runtime;

COMMIT;
