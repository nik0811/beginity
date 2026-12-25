BEGIN;

DROP INDEX IF EXISTS moderation_cases_pending_idx;
DROP INDEX IF EXISTS posts_pending_idx;
-- What was waiting or refused was never public: it goes back to not existing.
UPDATE posts SET status = 'removed' WHERE status IN ('pending', 'refused');
UPDATE comments SET status = 'removed' WHERE status IN ('pending', 'refused');
ALTER TABLE posts DROP CONSTRAINT posts_status_check;
ALTER TABLE posts ADD CONSTRAINT posts_status_check CHECK (status IN ('published', 'removed'));
ALTER TABLE comments DROP CONSTRAINT comments_status_check;
ALTER TABLE comments ADD CONSTRAINT comments_status_check CHECK (status IN ('published', 'removed'));

COMMIT;
