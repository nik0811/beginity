BEGIN;

-- A post or comment set aside by the automatic check is now saved straight away, where only
-- its author can see it ('pending'), and becomes 'published' when the check or staff pass
-- it. 'refused' is one that did not pass: nobody sees it, and staff can still overturn the
-- refusal, which publishes it. 'removed' stays what it was: deleted by a person.
ALTER TABLE posts DROP CONSTRAINT posts_status_check;
ALTER TABLE posts ADD CONSTRAINT posts_status_check CHECK (status IN ('published', 'removed', 'pending', 'refused'));
ALTER TABLE comments DROP CONSTRAINT comments_status_check;
ALTER TABLE comments ADD CONSTRAINT comments_status_check CHECK (status IN ('published', 'removed', 'pending', 'refused'));

-- An author's own pending posts appear in their feed and on their profile.
CREATE INDEX posts_pending_idx ON posts (author_id, created_at DESC) WHERE status = 'pending';
-- Finding the case a pending post or comment is waiting on.
CREATE INDEX moderation_cases_pending_idx ON moderation_cases ((payload->>'pending')) WHERE (payload->>'pending') IS NOT NULL;

COMMIT;
