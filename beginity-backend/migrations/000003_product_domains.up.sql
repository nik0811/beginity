-- Every product domain represented by the mobile app (the canonical reference):
-- profiles/onboarding, settings, media registry and audiences, posts,
-- comments, reactions, saves, stories (articles), groups, messaging,
-- notifications, startups, opportunities, applications, matches, moderation.
-- Authorization is enforced in the service layer on every read and write;
-- constraints here guarantee integrity even if a service has a bug.
BEGIN;

CREATE EXTENSION IF NOT EXISTS pg_trgm;

ALTER TABLE users
  ADD COLUMN role text NOT NULL DEFAULT 'member' CHECK (role IN ('member', 'moderator', 'admin'));

-- ---------- profiles & onboarding ----------
ALTER TABLE profiles
  ADD COLUMN member_type text NOT NULL DEFAULT 'Founder'
    CHECK (member_type IN ('Founder', 'Aspiring Founder', 'Investor', 'Builder', 'Creator', 'Executive', 'Other')),
  ADD COLUMN goals text[] NOT NULL DEFAULT '{}' CHECK (cardinality(goals) <= 10),
  ADD COLUMN skills text[] NOT NULL DEFAULT '{}' CHECK (cardinality(skills) <= 20),
  ADD COLUMN interests text[] NOT NULL DEFAULT '{}' CHECK (cardinality(interests) <= 20),
  ADD COLUMN experience text NOT NULL DEFAULT '' CHECK (length(experience) <= 2000),
  ADD COLUMN avatar_media_id uuid,
  ADD COLUMN banner_media_id uuid,
  ADD COLUMN verified boolean NOT NULL DEFAULT false,
  ADD COLUMN onboarding_step smallint NOT NULL DEFAULT 0 CHECK (onboarding_step BETWEEN 0 AND 20),
  ADD COLUMN onboarding_completed_at timestamptz,
  ADD COLUMN search_text text GENERATED ALWAYS AS (
    lower(username || ' ' || display_name || ' ' || headline || ' ' || location_label)
  ) STORED;

CREATE INDEX profiles_search_trgm ON profiles USING gin (search_text gin_trgm_ops);
CREATE INDEX profiles_skills_gin ON profiles USING gin (skills);
CREATE INDEX profiles_interests_gin ON profiles USING gin (interests);

CREATE TABLE user_settings (
  user_id uuid PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
  messages_from text NOT NULL DEFAULT 'everyone' CHECK (messages_from IN ('everyone', 'connections')),
  notify_connections boolean NOT NULL DEFAULT true,
  notify_opportunities boolean NOT NULL DEFAULT true,
  notify_messages boolean NOT NULL DEFAULT true,
  notify_engagement boolean NOT NULL DEFAULT true,
  weekly_digest boolean NOT NULL DEFAULT false,
  open_to_cofounder boolean NOT NULL DEFAULT true,
  open_to_investing boolean NOT NULL DEFAULT false,
  location_radius text NOT NULL DEFAULT 'Global' CHECK (location_radius IN ('Local', 'Country', 'Global')),
  theme text NOT NULL DEFAULT 'system' CHECK (theme IN ('system', 'light', 'dark')),
  updated_at timestamptz NOT NULL DEFAULT now()
);

-- ---------- safety ----------
CREATE TABLE blocks (
  blocker_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  blocked_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  created_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (blocker_id, blocked_id),
  CHECK (blocker_id <> blocked_id)
);
CREATE INDEX blocks_blocked_idx ON blocks (blocked_id);

CREATE TABLE reports (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  reporter_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  target_type text NOT NULL CHECK (target_type IN ('user', 'post', 'comment', 'story', 'media', 'startup', 'opportunity', 'group', 'message')),
  target_id uuid NOT NULL,
  reason text NOT NULL CHECK (reason IN ('spam', 'harassment', 'hate', 'violence', 'sexual', 'misinformation', 'scam', 'impersonation', 'intellectual_property', 'other')),
  details text NOT NULL DEFAULT '' CHECK (length(details) <= 2000),
  status text NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'actioned', 'dismissed')),
  resolved_by uuid REFERENCES users(id) ON DELETE SET NULL,
  resolved_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (reporter_id, target_type, target_id)
);
CREATE INDEX reports_open_idx ON reports (created_at) WHERE status = 'open';

-- ---------- groups ----------
CREATE TABLE groups (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  name text NOT NULL CHECK (length(btrim(name)) BETWEEN 3 AND 60),
  description text NOT NULL DEFAULT '' CHECK (length(description) <= 500),
  access text NOT NULL CHECK (access IN ('open', 'invite_only')),
  created_by uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  status text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'removed')),
  member_count int NOT NULL DEFAULT 0,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX groups_name_trgm ON groups USING gin (lower(name) gin_trgm_ops);

CREATE TABLE group_members (
  group_id uuid NOT NULL REFERENCES groups(id) ON DELETE CASCADE,
  user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  role text NOT NULL DEFAULT 'member' CHECK (role IN ('owner', 'admin', 'member')),
  status text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'invited')),
  invited_by uuid REFERENCES users(id) ON DELETE SET NULL,
  joined_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (group_id, user_id)
);
CREATE INDEX group_members_user_idx ON group_members (user_id) WHERE status = 'active';

-- ---------- media registry (bytes live in the media service) ----------
CREATE TABLE media_items (
  id uuid PRIMARY KEY,                      -- media-service asset id
  owner_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  kind text NOT NULL CHECK (kind IN ('image', 'avatar', 'banner', 'short', 'video', 'podcast')),
  title text NOT NULL DEFAULT '' CHECK (length(title) <= 120),
  description text NOT NULL DEFAULT '' CHECK (length(description) <= 2000),
  category text NOT NULL DEFAULT '' CHECK (length(category) <= 40),
  show_name text NOT NULL DEFAULT '' CHECK (length(show_name) <= 80),
  episode_number int CHECK (episode_number IS NULL OR episode_number BETWEEN 1 AND 100000),
  visibility text NOT NULL DEFAULT 'public' CHECK (visibility IN ('public', 'connections', 'groups', 'people', 'private')),
  status text NOT NULL DEFAULT 'published' CHECK (status IN ('published', 'removed')),
  duration_ms bigint,
  view_count bigint NOT NULL DEFAULT 0,
  created_at timestamptz NOT NULL DEFAULT now(),
  CONSTRAINT media_items_titled CHECK (kind IN ('image', 'avatar', 'banner') OR length(btrim(title)) >= 3)
);
CREATE INDEX media_items_feed_idx ON media_items (kind, created_at DESC, id DESC) WHERE status = 'published';
CREATE INDEX media_items_owner_idx ON media_items (owner_id, kind, created_at DESC);

CREATE TABLE media_audience_groups (
  media_id uuid NOT NULL REFERENCES media_items(id) ON DELETE CASCADE,
  group_id uuid NOT NULL REFERENCES groups(id) ON DELETE CASCADE,
  PRIMARY KEY (media_id, group_id)
);
CREATE TABLE media_audience_people (
  media_id uuid NOT NULL REFERENCES media_items(id) ON DELETE CASCADE,
  user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  PRIMARY KEY (media_id, user_id)
);

CREATE TABLE media_views (
  media_id uuid NOT NULL REFERENCES media_items(id) ON DELETE CASCADE,
  user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  first_viewed_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (media_id, user_id)
);

-- Outbox for asynchronous calls into the media service (asset deletion).
CREATE TABLE media_outbox (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  asset_id uuid NOT NULL,
  owner_id uuid NOT NULL,
  action text NOT NULL CHECK (action IN ('delete')),
  attempts int NOT NULL DEFAULT 0,
  run_after timestamptz NOT NULL DEFAULT now(),
  done_at timestamptz,
  last_error text,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX media_outbox_pending_idx ON media_outbox (run_after) WHERE done_at IS NULL;

-- ---------- posts ----------
CREATE TABLE posts (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  author_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  body text NOT NULL CHECK (length(btrim(body)) BETWEEN 1 AND 3000),
  topic text CHECK (topic IS NULL OR length(topic) BETWEEN 2 AND 40),
  media_id uuid REFERENCES media_items(id) ON DELETE SET NULL,
  audience text NOT NULL DEFAULT 'public' CHECK (audience IN ('public', 'connections', 'group')),
  group_id uuid REFERENCES groups(id) ON DELETE CASCADE,
  status text NOT NULL DEFAULT 'published' CHECK (status IN ('published', 'removed')),
  like_count int NOT NULL DEFAULT 0 CHECK (like_count >= 0),
  comment_count int NOT NULL DEFAULT 0 CHECK (comment_count >= 0),
  created_at timestamptz NOT NULL DEFAULT now(),
  edited_at timestamptz,
  CHECK ((audience = 'group') = (group_id IS NOT NULL))
);
CREATE INDEX posts_feed_idx ON posts (created_at DESC, id DESC) WHERE status = 'published';
CREATE INDEX posts_author_idx ON posts (author_id, created_at DESC, id DESC) WHERE status = 'published';
CREATE INDEX posts_group_idx ON posts (group_id, created_at DESC) WHERE status = 'published';
CREATE INDEX posts_topic_idx ON posts (lower(topic), created_at DESC) WHERE status = 'published';
CREATE INDEX posts_body_trgm ON posts USING gin (lower(body) gin_trgm_ops);

CREATE TABLE comments (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  post_id uuid NOT NULL REFERENCES posts(id) ON DELETE CASCADE,
  author_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  parent_id uuid REFERENCES comments(id) ON DELETE CASCADE,
  body text NOT NULL CHECK (length(btrim(body)) BETWEEN 1 AND 1000),
  status text NOT NULL DEFAULT 'published' CHECK (status IN ('published', 'removed')),
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX comments_post_idx ON comments (post_id, created_at, id);

CREATE TABLE post_reactions (
  post_id uuid NOT NULL REFERENCES posts(id) ON DELETE CASCADE,
  user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  created_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (post_id, user_id)
);
CREATE INDEX post_reactions_user_idx ON post_reactions (user_id, created_at DESC);

CREATE TABLE saved_items (
  user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  target_type text NOT NULL CHECK (target_type IN ('post', 'story', 'media', 'opportunity')),
  target_id uuid NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (user_id, target_type, target_id)
);
CREATE INDEX saved_items_user_idx ON saved_items (user_id, created_at DESC);

-- ---------- stories (long-form articles) ----------
CREATE TABLE stories (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  author_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  title text NOT NULL CHECK (length(btrim(title)) BETWEEN 5 AND 140),
  excerpt text NOT NULL CHECK (length(btrim(excerpt)) BETWEEN 10 AND 300),
  body text[] NOT NULL CHECK (cardinality(body) BETWEEN 1 AND 200),
  category text NOT NULL CHECK (length(category) BETWEEN 2 AND 40),
  cover_media_id uuid REFERENCES media_items(id) ON DELETE SET NULL,
  status text NOT NULL DEFAULT 'draft' CHECK (status IN ('draft', 'published', 'removed')),
  featured boolean NOT NULL DEFAULT false,
  word_count int NOT NULL DEFAULT 0,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  published_at timestamptz,
  CHECK ((status = 'published') = (published_at IS NOT NULL) OR status = 'removed')
);
CREATE INDEX stories_published_idx ON stories (published_at DESC, id DESC) WHERE status = 'published';
CREATE INDEX stories_author_idx ON stories (author_id, updated_at DESC);
CREATE INDEX stories_title_trgm ON stories USING gin (lower(title) gin_trgm_ops);

-- ---------- startups, opportunities, applications ----------
CREATE TABLE startups (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  slug text NOT NULL CHECK (slug ~ '^[a-z0-9](?:[a-z0-9-]{1,38}[a-z0-9])$'),
  name text NOT NULL CHECK (length(btrim(name)) BETWEEN 2 AND 60),
  tagline text NOT NULL CHECK (length(btrim(tagline)) BETWEEN 5 AND 120),
  description text NOT NULL DEFAULT '' CHECK (length(description) <= 4000),
  stage text NOT NULL CHECK (stage IN ('Idea', 'Pre-seed', 'Seed', 'Series A', 'Series B+', 'Bootstrapped')),
  location text NOT NULL DEFAULT '' CHECK (length(location) <= 120),
  team_size int NOT NULL DEFAULT 1 CHECK (team_size BETWEEN 1 AND 100000),
  industries text[] NOT NULL DEFAULT '{}' CHECK (cardinality(industries) <= 8),
  website text NOT NULL DEFAULT '' CHECK (website = '' OR website ~ '^https://[^\s/$.?#].[^\s]*$'),
  logo_media_id uuid REFERENCES media_items(id) ON DELETE SET NULL,
  cover_media_id uuid REFERENCES media_items(id) ON DELETE SET NULL,
  status text NOT NULL DEFAULT 'draft' CHECK (status IN ('draft', 'published', 'removed')),
  verified boolean NOT NULL DEFAULT false,
  created_by uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  follower_count int NOT NULL DEFAULT 0,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX startups_slug_uq ON startups (slug);
CREATE INDEX startups_search_trgm ON startups USING gin (lower(name || ' ' || tagline) gin_trgm_ops);

CREATE TABLE startup_members (
  startup_id uuid NOT NULL REFERENCES startups(id) ON DELETE CASCADE,
  user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  role text NOT NULL CHECK (role IN ('founder', 'admin', 'member')),
  title text NOT NULL DEFAULT '' CHECK (length(title) <= 60),
  added_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (startup_id, user_id)
);
CREATE INDEX startup_members_user_idx ON startup_members (user_id);

CREATE TABLE startup_follows (
  startup_id uuid NOT NULL REFERENCES startups(id) ON DELETE CASCADE,
  user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  created_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (startup_id, user_id)
);

CREATE TABLE startup_updates (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  startup_id uuid NOT NULL REFERENCES startups(id) ON DELETE CASCADE,
  author_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  title text NOT NULL CHECK (length(btrim(title)) BETWEEN 3 AND 120),
  body text NOT NULL CHECK (length(btrim(body)) BETWEEN 1 AND 4000),
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX startup_updates_idx ON startup_updates (startup_id, created_at DESC);

CREATE TABLE opportunities (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  startup_id uuid NOT NULL REFERENCES startups(id) ON DELETE CASCADE,
  created_by uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  title text NOT NULL CHECK (length(btrim(title)) BETWEEN 5 AND 120),
  kind text NOT NULL CHECK (kind IN ('Co-founder', 'Hiring', 'Investment', 'Collaboration')),
  location text NOT NULL DEFAULT '' CHECK (length(location) <= 120),
  compensation text NOT NULL DEFAULT '' CHECK (length(compensation) <= 120),
  summary text NOT NULL CHECK (length(btrim(summary)) BETWEEN 20 AND 4000),
  requirements text[] NOT NULL DEFAULT '{}' CHECK (cardinality(requirements) <= 20),
  status text NOT NULL DEFAULT 'draft' CHECK (status IN ('draft', 'open', 'closed', 'removed')),
  application_count int NOT NULL DEFAULT 0,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  opened_at timestamptz
);
CREATE INDEX opportunities_open_idx ON opportunities (opened_at DESC, id DESC) WHERE status = 'open';
CREATE INDEX opportunities_startup_idx ON opportunities (startup_id, created_at DESC);

CREATE TABLE applications (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  opportunity_id uuid NOT NULL REFERENCES opportunities(id) ON DELETE CASCADE,
  applicant_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  pitch text NOT NULL CHECK (length(btrim(pitch)) BETWEEN 20 AND 2000),
  status text NOT NULL DEFAULT 'submitted' CHECK (status IN ('submitted', 'in_review', 'interview', 'declined', 'accepted', 'withdrawn')),
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (opportunity_id, applicant_id)
);
CREATE INDEX applications_applicant_idx ON applications (applicant_id, created_at DESC);

-- ---------- messaging ----------
CREATE TABLE conversations (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  kind text NOT NULL CHECK (kind IN ('direct', 'team')),
  title text NOT NULL DEFAULT '' CHECK (length(title) <= 80),
  direct_key text UNIQUE,                       -- sorted "userA:userB" for direct chats
  startup_id uuid REFERENCES startups(id) ON DELETE CASCADE,
  created_at timestamptz NOT NULL DEFAULT now(),
  last_message_at timestamptz,
  CHECK ((kind = 'direct') = (direct_key IS NOT NULL))
);

CREATE TABLE conversation_members (
  conversation_id uuid NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
  user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  last_read_at timestamptz NOT NULL DEFAULT 'epoch',
  joined_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (conversation_id, user_id)
);
CREATE INDEX conversation_members_user_idx ON conversation_members (user_id);

CREATE TABLE messages (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  conversation_id uuid NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
  sender_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  body text NOT NULL CHECK (length(btrim(body)) BETWEEN 1 AND 4000),
  client_id text CHECK (client_id IS NULL OR length(client_id) BETWEEN 8 AND 64),
  created_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (sender_id, client_id)                 -- idempotent send
);
CREATE INDEX messages_conversation_idx ON messages (conversation_id, created_at DESC, id DESC);

-- ---------- notifications ----------
CREATE TABLE notifications (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  kind text NOT NULL CHECK (kind IN ('connection', 'opportunity', 'engagement', 'mention', 'message', 'group', 'system')),
  actor_id uuid REFERENCES users(id) ON DELETE CASCADE,
  text text NOT NULL CHECK (length(text) <= 300),
  href text NOT NULL CHECK (href ~ '^/[a-z0-9/_-]*$'),
  dedupe_key text,
  read_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (user_id, dedupe_key)
);
CREATE INDEX notifications_user_idx ON notifications (user_id, created_at DESC, id DESC);
CREATE INDEX notifications_unread_idx ON notifications (user_id) WHERE read_at IS NULL;

-- ---------- matches ----------
CREATE TABLE match_decisions (
  user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  candidate_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  decision text NOT NULL CHECK (decision IN ('connect', 'pass')),
  created_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (user_id, candidate_id)
);

-- ---------- data export / deletion ----------
CREATE TABLE data_exports (
  id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  created_at timestamptz NOT NULL DEFAULT now()
);

GRANT SELECT, INSERT, UPDATE, DELETE ON
  user_settings, blocks, reports, groups, group_members, media_items, media_audience_groups,
  media_audience_people, media_views, media_outbox, posts, comments, post_reactions, saved_items,
  stories, startups, startup_members, startup_follows, startup_updates, opportunities,
  applications, conversations, conversation_members, messages, notifications, match_decisions, data_exports
  TO beginity_runtime;
GRANT USAGE, SELECT ON SEQUENCE media_outbox_id_seq TO beginity_runtime;

COMMIT;
