DROP INDEX IF EXISTS profiles_verified_phone_uq;
ALTER TABLE profiles DROP CONSTRAINT IF EXISTS profiles_phone_country_pair;
ALTER TABLE profiles DROP CONSTRAINT IF EXISTS profiles_phone_country_format;
ALTER TABLE profiles DROP COLUMN IF EXISTS phone_country;
-- Restoring the original constraint fails if two profiles share a number; that
-- is the correct outcome, since the old schema could not represent it.
ALTER TABLE profiles ADD CONSTRAINT profiles_phone_lookup_hash_key UNIQUE (phone_lookup_hash);
