DELETE FROM messages WHERE length(btrim(body)) < 1;
ALTER TABLE messages DROP CONSTRAINT messages_body_check;
ALTER TABLE messages DROP COLUMN media_id;
ALTER TABLE messages ADD CONSTRAINT messages_body_check CHECK (length(btrim(body)) BETWEEN 1 AND 4000);
