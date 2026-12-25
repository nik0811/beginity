BEGIN;

ALTER TABLE media_items DROP COLUMN updated_at;
ALTER TABLE groups DROP COLUMN updated_at;

COMMIT;
