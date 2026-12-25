BEGIN;

-- NOT VALID: cases about podcast episodes opened meanwhile are kept as they are.
ALTER TABLE moderation_cases DROP CONSTRAINT moderation_cases_media_kind_check;
ALTER TABLE moderation_cases ADD CONSTRAINT moderation_cases_media_kind_check
  CHECK (media_kind IN ('image', 'avatar', 'banner', 'short', 'video')) NOT VALID;

COMMIT;
