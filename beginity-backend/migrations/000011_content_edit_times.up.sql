BEGIN;

-- When a group or an upload's details were last edited. Staff approval of held text uses
-- this to avoid overwriting an edit the member made after the held one.
ALTER TABLE groups ADD COLUMN updated_at timestamptz;
ALTER TABLE media_items ADD COLUMN updated_at timestamptz;

COMMIT;
