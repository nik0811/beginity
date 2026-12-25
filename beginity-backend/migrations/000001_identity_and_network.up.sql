BEGIN;

CREATE TABLE users (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  email text NOT NULL,
  email_verified_at timestamptz,
  account_status text NOT NULL DEFAULT 'pending'
    CHECK (account_status IN ('pending', 'active', 'suspended', 'deleted')),
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  deleted_at timestamptz,
  CONSTRAINT users_email_normalized CHECK (
    email = lower(btrim(email)) AND length(email) BETWEEN 3 AND 254 AND email !~ '[[:space:]]'
  )
);

CREATE UNIQUE INDEX users_email_lower_uq ON users (lower(email))
  WHERE deleted_at IS NULL;

CREATE TABLE profiles (
  user_id uuid PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
  username text NOT NULL,
  display_name text NOT NULL CHECK (length(btrim(display_name)) BETWEEN 2 AND 60),
  headline text NOT NULL DEFAULT '' CHECK (length(headline) <= 100),
  biography text NOT NULL DEFAULT '' CHECK (length(biography) <= 2000),
  location_label text NOT NULL DEFAULT '' CHECK (length(location_label) <= 120),
  phone_e164_ciphertext bytea,
  phone_lookup_hash bytea UNIQUE,
  phone_verified_at timestamptz,
  avatar_object_key text,
  banner_object_key text,
  profile_visibility text NOT NULL DEFAULT 'public'
    CHECK (profile_visibility IN ('public', 'connections', 'private')),
  followers_visible boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT profiles_username_format CHECK (username ~ '^[a-z0-9_]{3,20}$'),
  CONSTRAINT profiles_phone_fields_pair CHECK (
    (phone_e164_ciphertext IS NULL AND phone_lookup_hash IS NULL AND phone_verified_at IS NULL)
    OR (phone_e164_ciphertext IS NOT NULL AND phone_lookup_hash IS NOT NULL)
  )
);

CREATE UNIQUE INDEX profiles_username_lower_uq ON profiles (lower(username));

CREATE TABLE auth_challenges (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  user_id uuid REFERENCES users(id) ON DELETE CASCADE,
  destination_hash bytea NOT NULL CHECK (octet_length(destination_hash) = 32),
  purpose text NOT NULL CHECK (purpose IN ('sign_in', 'sign_up', 'verify_email', 'verify_phone', 'reset')),
  secret_hash bytea NOT NULL UNIQUE CHECK (octet_length(secret_hash) = 32),
  expires_at timestamptz NOT NULL,
  consumed_at timestamptz,
  failed_attempts smallint NOT NULL DEFAULT 0 CHECK (failed_attempts BETWEEN 0 AND 10),
  created_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX auth_challenges_expiry_idx ON auth_challenges (expires_at);

CREATE TABLE sessions (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  access_secret_hash bytea NOT NULL UNIQUE CHECK (octet_length(access_secret_hash) = 32),
  refresh_secret_hash bytea NOT NULL UNIQUE CHECK (octet_length(refresh_secret_hash) = 32),
  created_at timestamptz NOT NULL DEFAULT now(),
  last_seen_at timestamptz NOT NULL DEFAULT now(),
  access_expires_at timestamptz NOT NULL,
  refresh_expires_at timestamptz NOT NULL,
  revoked_at timestamptz,
  rotated_from_id uuid REFERENCES sessions(id),
  CONSTRAINT sessions_expiry_order CHECK (refresh_expires_at > access_expires_at)
);

CREATE INDEX sessions_user_active_idx ON sessions (user_id, last_seen_at DESC)
  WHERE revoked_at IS NULL;

CREATE TABLE follows (
  follower_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  followee_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  created_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (follower_id, followee_id),
  CONSTRAINT follows_no_self CHECK (follower_id <> followee_id)
);

CREATE INDEX follows_followee_idx ON follows (followee_id, created_at DESC);

CREATE TABLE connection_requests (
  sender_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  recipient_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  status text NOT NULL DEFAULT 'pending'
    CHECK (status IN ('pending', 'accepted', 'declined', 'cancelled')),
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (sender_id, recipient_id),
  CONSTRAINT connection_requests_no_self CHECK (sender_id <> recipient_id)
);

CREATE INDEX connection_requests_recipient_status_idx
  ON connection_requests (recipient_id, status, created_at DESC);

CREATE TABLE audit_events (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  actor_user_id uuid REFERENCES users(id) ON DELETE SET NULL,
  request_id text NOT NULL,
  action text NOT NULL,
  target_type text NOT NULL,
  target_id text NOT NULL,
  outcome text NOT NULL CHECK (outcome IN ('allowed', 'denied', 'completed', 'failed')),
  details jsonb NOT NULL DEFAULT '{}'::jsonb,
  created_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX audit_events_actor_time_idx ON audit_events (actor_user_id, created_at DESC);
CREATE INDEX audit_events_target_time_idx ON audit_events (target_type, target_id, created_at DESC);

GRANT SELECT, INSERT, UPDATE, DELETE ON
  users, profiles, auth_challenges, sessions, follows, connection_requests, audit_events
  TO beginity_runtime;
GRANT USAGE, SELECT ON SEQUENCE audit_events_id_seq TO beginity_runtime;

COMMIT;
