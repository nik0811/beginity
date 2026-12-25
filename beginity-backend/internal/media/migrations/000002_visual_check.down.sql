BEGIN;

ALTER TABLE media.assets
  DROP COLUMN visual_model,
  DROP COLUMN visual_reason,
  DROP COLUMN visual_category,
  DROP COLUMN visual_check;

COMMIT;
