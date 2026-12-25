BEGIN;

-- What the automatic content check refused or set aside, so staff can review it.
-- Nothing here is public content: a case holds the text a member tried to publish.
CREATE TABLE moderation_cases (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  author_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  -- Where the member tried to publish it.
  surface text NOT NULL CHECK (surface IN ('post', 'comment', 'story', 'opportunity', 'startup', 'startup_update', 'group', 'profile', 'media')),
  content text NOT NULL CHECK (char_length(content) <= 20000),
  -- sha256 of author, surface and the text. An approved fingerprint lets the same
  -- text through when the member submits it again.
  fingerprint bytea NOT NULL,
  -- hold: unsure, a person decides. block: clearly against the rules.
  decision text NOT NULL CHECK (decision IN ('hold', 'block')),
  category text NOT NULL CHECK (char_length(category) <= 40),
  reason text NOT NULL CHECK (char_length(reason) <= 400),
  model text NOT NULL DEFAULT '',
  status text NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'blocked', 'approved', 'rejected')),
  decided_by uuid REFERENCES users(id) ON DELETE SET NULL,
  decided_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX moderation_cases_queue_idx ON moderation_cases (status, created_at DESC, id DESC);
CREATE INDEX moderation_cases_fingerprint_idx ON moderation_cases (fingerprint, status);
CREATE INDEX moderation_cases_author_idx ON moderation_cases (author_id);

GRANT SELECT, INSERT, UPDATE, DELETE ON moderation_cases TO beginity_runtime;

COMMIT;
