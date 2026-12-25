BEGIN;

DROP INDEX IF EXISTS posts_topic_trgm;
DROP INDEX IF EXISTS biometric_challenges_expiry_idx;
DROP INDEX IF EXISTS sessions_refresh_expiry_idx;
DROP INDEX IF EXISTS sessions_revoked_at_idx;
DROP INDEX IF EXISTS sessions_rotated_from_idx;

ALTER TABLE sessions DROP CONSTRAINT sessions_rotated_from_id_fkey;
ALTER TABLE sessions
  ADD CONSTRAINT sessions_rotated_from_id_fkey
  FOREIGN KEY (rotated_from_id) REFERENCES sessions(id);

COMMIT;
