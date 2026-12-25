BEGIN;

-- Feeds, profile posts and group posts all ask for "the newest posts I may see". Since
-- 000015 that means published posts plus the viewer's own pending ones. The indexes those
-- reads were built on cover status = 'published' only, and PostgreSQL uses a partial index
-- only when the query is provably inside its WHERE. "Published, or pending and mine" is not
-- inside "published", so every feed request read and sorted the whole posts table: 12
-- seconds at 3 million posts. These cover both live statuses. The old three, and the
-- pending-only one, are then redundant: a query for published rows alone is inside the new
-- WHERE too.
CREATE INDEX posts_live_feed_idx ON posts (created_at DESC, id DESC)
  WHERE status IN ('published', 'pending');
CREATE INDEX posts_live_author_idx ON posts (author_id, created_at DESC, id DESC)
  WHERE status IN ('published', 'pending');
CREATE INDEX posts_live_group_idx ON posts (group_id, created_at DESC, id DESC)
  WHERE status IN ('published', 'pending') AND group_id IS NOT NULL;
DROP INDEX posts_feed_idx;
DROP INDEX posts_author_idx;
DROP INDEX posts_group_idx;
DROP INDEX posts_pending_idx;

-- A topic page finds a rarely used tag's posts here instead of reading every post. The
-- expression must stay identical to topicTags in posts.go, separator pattern included,
-- or the index is not used.
CREATE INDEX posts_topic_tags_gin ON posts
  USING gin (regexp_split_to_array(lower(btrim(topic)), '\s*[#,]+\s*'));

-- "People you may know" takes its newest-members candidates from here (App.SuggestedPeople).
CREATE INDEX profiles_discover_idx ON profiles (created_at DESC, user_id)
  WHERE onboarding_completed_at IS NOT NULL AND profile_visibility = 'public';

-- The planner needs fresh numbers for the new indexes (the tag index has none until this
-- runs), and a bulk load leaves the old ones stale until autovacuum gets to them.
ANALYZE posts;
ANALYZE profiles;
ANALYZE follows;
ANALYZE connection_requests;

COMMIT;
