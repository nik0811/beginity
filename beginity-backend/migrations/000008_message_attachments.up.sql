ALTER TABLE messages
  ADD COLUMN media_id uuid REFERENCES media_items(id) ON DELETE SET NULL;

ALTER TABLE messages DROP CONSTRAINT messages_body_check;
ALTER TABLE messages ADD CONSTRAINT messages_body_check CHECK (
  (length(btrim(body)) BETWEEN 1 AND 4000)
  OR (media_id IS NOT NULL AND length(body) <= 4000)
);
