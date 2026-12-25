BEGIN;

-- Retired session rows are now deleted on a schedule (identity.Reap). A newer session may
-- still point at the one it replaced, so that link is cleared instead of blocking the delete.
ALTER TABLE sessions DROP CONSTRAINT sessions_rotated_from_id_fkey;
ALTER TABLE sessions
  ADD CONSTRAINT sessions_rotated_from_id_fkey
  FOREIGN KEY (rotated_from_id) REFERENCES sessions(id) ON DELETE SET NULL;

-- Finds "the session that replaced this one" (refresh grace window, and the SET NULL above).
CREATE INDEX sessions_rotated_from_idx ON sessions (rotated_from_id)
  WHERE rotated_from_id IS NOT NULL;
-- What the cleanup looks for.
CREATE INDEX sessions_revoked_at_idx ON sessions (revoked_at)
  WHERE revoked_at IS NOT NULL;
CREATE INDEX sessions_refresh_expiry_idx ON sessions (refresh_expires_at);
CREATE INDEX biometric_challenges_expiry_idx ON biometric_challenges (expires_at);

-- Post search is "body matches OR topic matches". The body has a trigram index but the topic
-- did not, and one unindexed side of an OR makes PostgreSQL read every post.
CREATE INDEX posts_topic_trgm ON posts USING gin (lower(COALESCE(topic, '')) gin_trgm_ops);

COMMIT;
