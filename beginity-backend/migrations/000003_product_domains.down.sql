BEGIN;
DROP TABLE IF EXISTS data_exports, match_decisions, notifications, messages, conversation_members, conversations,
  applications, opportunities, startup_updates, startup_follows, startup_members, startups, stories, saved_items,
  post_reactions, comments, posts, media_outbox, media_views, media_audience_people, media_audience_groups, media_items,
  group_members, groups, reports, blocks, user_settings CASCADE;
DROP INDEX IF EXISTS profiles_search_trgm, profiles_skills_gin, profiles_interests_gin;
ALTER TABLE profiles DROP COLUMN IF EXISTS search_text, DROP COLUMN IF EXISTS onboarding_completed_at,
  DROP COLUMN IF EXISTS onboarding_step, DROP COLUMN IF EXISTS verified, DROP COLUMN IF EXISTS banner_media_id,
  DROP COLUMN IF EXISTS avatar_media_id, DROP COLUMN IF EXISTS experience, DROP COLUMN IF EXISTS interests,
  DROP COLUMN IF EXISTS skills, DROP COLUMN IF EXISTS goals, DROP COLUMN IF EXISTS member_type;
ALTER TABLE users DROP COLUMN IF EXISTS role;
COMMIT;
