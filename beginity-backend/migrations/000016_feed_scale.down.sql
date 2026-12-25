BEGIN;

CREATE INDEX posts_feed_idx ON posts (created_at DESC, id DESC) WHERE status = 'published';
CREATE INDEX posts_author_idx ON posts (author_id, created_at DESC, id DESC) WHERE status = 'published';
CREATE INDEX posts_group_idx ON posts (group_id, created_at DESC) WHERE status = 'published';
CREATE INDEX posts_pending_idx ON posts (author_id, created_at DESC) WHERE status = 'pending';
DROP INDEX posts_live_feed_idx;
DROP INDEX posts_live_author_idx;
DROP INDEX posts_live_group_idx;
DROP INDEX posts_topic_tags_gin;
DROP INDEX profiles_discover_idx;

COMMIT;
