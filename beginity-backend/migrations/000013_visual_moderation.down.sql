BEGIN;

DROP INDEX IF EXISTS moderation_cases_media_idx;
DELETE FROM moderation_cases WHERE surface = 'profile_image';
ALTER TABLE moderation_cases DROP CONSTRAINT moderation_cases_surface_check;
ALTER TABLE moderation_cases ADD CONSTRAINT moderation_cases_surface_check
  CHECK (surface IN ('post', 'comment', 'story', 'opportunity', 'startup', 'startup_update', 'group', 'profile', 'media'));
ALTER TABLE moderation_cases
  DROP COLUMN second_look_at,
  DROP COLUMN media_purged_at,
  DROP COLUMN media_kind,
  DROP COLUMN media_id;

COMMIT;
