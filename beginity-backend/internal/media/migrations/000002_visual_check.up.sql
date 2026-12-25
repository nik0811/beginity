BEGIN;

-- What the vision model made of a picture or of frames sampled from a video (media-worker).
-- NULL: not looked at (the check is off, or the upload is audio). allow: nothing found.
-- review: unsure. block: clearly against the rules. The media service only records this
-- and passes it to the core API in the upload receipt; the core API decides what happens.
ALTER TABLE media.assets
  ADD COLUMN visual_check text CHECK (visual_check IN ('allow', 'review', 'block')),
  ADD COLUMN visual_category text CHECK (char_length(visual_category) <= 40),
  ADD COLUMN visual_reason text CHECK (char_length(visual_reason) <= 300),
  ADD COLUMN visual_model text CHECK (char_length(visual_model) <= 100);

COMMIT;
