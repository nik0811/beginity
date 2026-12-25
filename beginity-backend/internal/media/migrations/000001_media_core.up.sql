-- Media service schema. Owned and migrated independently of the core API.
-- No foreign keys into core tables: the media service trusts only signed grants.
BEGIN;

CREATE SCHEMA IF NOT EXISTS media;

CREATE TABLE media.uploads (
  id uuid PRIMARY KEY,
  owner_id uuid NOT NULL,
  kind text NOT NULL CHECK (kind IN ('image', 'avatar', 'banner', 'short', 'video', 'podcast')),
  status text NOT NULL DEFAULT 'uploading'
    CHECK (status IN ('uploading', 'completed', 'aborted', 'expired')),
  object_key text NOT NULL UNIQUE,
  s3_upload_id text NOT NULL,
  session_hash bytea NOT NULL UNIQUE CHECK (octet_length(session_hash) = 32),
  grant_id text NOT NULL UNIQUE,
  declared_size bigint NOT NULL CHECK (declared_size > 0),
  declared_type text NOT NULL CHECK (length(declared_type) <= 100),
  file_name_hint text NOT NULL DEFAULT '' CHECK (length(file_name_hint) <= 200),
  asset_id uuid,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  expires_at timestamptz NOT NULL,
  completed_at timestamptz
);

CREATE INDEX uploads_owner_active_idx ON media.uploads (owner_id) WHERE status = 'uploading';
CREATE INDEX uploads_expiry_idx ON media.uploads (expires_at) WHERE status = 'uploading';

-- Byte ranges are fixed the first time a part is signed. The worker re-hashes
-- every range after completion, so integrity is verified end to end even if the
-- storage backend does not enforce x-amz-checksum-sha256.
CREATE TABLE media.upload_parts (
  upload_id uuid NOT NULL REFERENCES media.uploads(id) ON DELETE CASCADE,
  part_number int NOT NULL CHECK (part_number BETWEEN 1 AND 10000),
  byte_offset bigint NOT NULL CHECK (byte_offset >= 0),
  size bigint NOT NULL CHECK (size > 0),
  sha256 bytea NOT NULL CHECK (octet_length(sha256) = 32),
  signed_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (upload_id, part_number)
);

CREATE TABLE media.assets (
  id uuid PRIMARY KEY,
  owner_id uuid NOT NULL,
  kind text NOT NULL,
  status text NOT NULL DEFAULT 'processing'
    CHECK (status IN ('processing', 'pending_review', 'ready', 'rejected', 'failed', 'deleted')),
  source_key text NOT NULL,
  source_size bigint NOT NULL,
  duration_ms bigint,
  width int,
  height int,
  has_audio boolean,
  output_prefix text,
  master_playlist text,
  poster_key text,
  image_variants jsonb NOT NULL DEFAULT '[]'::jsonb,
  failure_code text,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  ready_at timestamptz
);

CREATE INDEX assets_owner_idx ON media.assets (owner_id, created_at DESC);

CREATE TABLE media.renditions (
  asset_id uuid NOT NULL REFERENCES media.assets(id) ON DELETE CASCADE,
  name text NOT NULL CHECK (name ~ '^[a-z0-9_]{1,16}$'),
  width int,
  height int,
  bandwidth int NOT NULL,
  codecs text NOT NULL,
  playlist text NOT NULL,
  PRIMARY KEY (asset_id, name)
);

-- Durable job queue (SELECT ... FOR UPDATE SKIP LOCKED). PostgreSQL is already
-- the system of record, so jobs commit atomically with upload completion.
CREATE TABLE media.jobs (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  kind text NOT NULL CHECK (kind IN ('process')),
  asset_id uuid NOT NULL REFERENCES media.assets(id) ON DELETE CASCADE,
  status text NOT NULL DEFAULT 'queued' CHECK (status IN ('queued', 'running', 'succeeded', 'dead')),
  attempts int NOT NULL DEFAULT 0,
  max_attempts int NOT NULL DEFAULT 5,
  run_after timestamptz NOT NULL DEFAULT now(),
  lease_until timestamptz,
  worker_id text,
  last_error text,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (kind, asset_id)
);

CREATE INDEX jobs_ready_idx ON media.jobs (run_after) WHERE status = 'queued';
CREATE INDEX jobs_lease_idx ON media.jobs (lease_until) WHERE status = 'running';

CREATE TABLE media.daily_usage (
  owner_id uuid NOT NULL,
  day date NOT NULL,
  bytes bigint NOT NULL DEFAULT 0,
  uploads int NOT NULL DEFAULT 0,
  PRIMARY KEY (owner_id, day)
);

CREATE TABLE media.playback_progress (
  owner_id uuid NOT NULL,
  asset_id uuid NOT NULL REFERENCES media.assets(id) ON DELETE CASCADE,
  position_ms bigint NOT NULL CHECK (position_ms >= 0),
  updated_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (owner_id, asset_id)
);

CREATE TABLE media.audit_events (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  actor_id uuid,
  action text NOT NULL,
  target_id uuid,
  outcome text NOT NULL CHECK (outcome IN ('allowed', 'denied', 'completed', 'failed')),
  detail text NOT NULL DEFAULT '',
  created_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX media_audit_target_idx ON media.audit_events (target_id, created_at DESC);

-- beginity_media is the media service's least-privilege runtime role (created by
-- deploy/postgres-init). It has no access to the core public schema.
GRANT USAGE ON SCHEMA media TO beginity_media;
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA media TO beginity_media;
GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA media TO beginity_media;

COMMIT;
