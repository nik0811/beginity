-- Device tokens for Firebase Cloud Messaging. One row per installation.
BEGIN;

CREATE TABLE push_devices (
  user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  token text NOT NULL CHECK (length(token) BETWEEN 20 AND 4096),
  platform text NOT NULL CHECK (platform IN ('ios', 'android')),
  updated_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (token)
);

CREATE INDEX push_devices_user_idx ON push_devices (user_id);

ALTER TABLE notifications ADD COLUMN pushed_at timestamptz;
CREATE INDEX notifications_unpushed_idx ON notifications (created_at)
  WHERE pushed_at IS NULL;

GRANT SELECT, INSERT, UPDATE, DELETE ON push_devices TO beginity_runtime;

COMMIT;
