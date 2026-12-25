BEGIN;

-- Pictures and video that the vision model held or refused (see internal/media/vision.go).
-- media_id is the upload in the media service. It is not published, so the case is the only
-- place staff can see it. media_purged_at is set once that upload has been queued for
-- deletion (staff rejected it, or a refusal nobody overturned has aged out).
ALTER TABLE moderation_cases
  ADD COLUMN media_id uuid,
  ADD COLUMN media_kind text CHECK (media_kind IN ('image', 'avatar', 'banner', 'short', 'video')),
  ADD COLUMN media_purged_at timestamptz,
  -- When the reasoning model took its second look at held text (once per case).
  ADD COLUMN second_look_at timestamptz;

ALTER TABLE moderation_cases DROP CONSTRAINT moderation_cases_surface_check;
ALTER TABLE moderation_cases ADD CONSTRAINT moderation_cases_surface_check
  CHECK (surface IN ('post', 'comment', 'story', 'opportunity', 'startup', 'startup_update', 'group', 'profile', 'media', 'profile_image'));

CREATE INDEX moderation_cases_media_idx ON moderation_cases (media_id) WHERE media_id IS NOT NULL;

COMMIT;
