BEGIN;

-- What the member submitted, in the shape the API received it, for posts and comments.
-- When staff approve the case the server publishes it from this, so the member does not
-- have to post it again. Null for kinds of content that are not replayed.
ALTER TABLE moderation_cases ADD COLUMN payload jsonb;

COMMIT;
