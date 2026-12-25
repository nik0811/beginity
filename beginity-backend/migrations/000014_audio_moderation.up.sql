BEGIN;

-- Podcast episodes can now be held or refused too: the audio check listens to them
-- (see internal/media/audio.go). Until now a case could only point at a picture or a video.
ALTER TABLE moderation_cases DROP CONSTRAINT moderation_cases_media_kind_check;
ALTER TABLE moderation_cases ADD CONSTRAINT moderation_cases_media_kind_check
  CHECK (media_kind IN ('image', 'avatar', 'banner', 'short', 'video', 'podcast'));

COMMIT;
