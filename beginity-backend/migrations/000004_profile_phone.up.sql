-- Phone numbers are optional contact details. They are stored encrypted
-- (phone_e164_ciphertext) and are not verified yet: there is no SMS provider.
-- A unique lookup hash on unverified numbers would let anyone discover whether
-- a number is registered, or block its real owner by claiming it first, so
-- uniqueness now applies only to verified numbers.
ALTER TABLE profiles ADD COLUMN phone_country text;
ALTER TABLE profiles ADD CONSTRAINT profiles_phone_country_format
  CHECK (phone_country IS NULL OR phone_country ~ '^[A-Z]{2}$');
ALTER TABLE profiles ADD CONSTRAINT profiles_phone_country_pair
  CHECK (phone_country IS NULL OR phone_e164_ciphertext IS NOT NULL);
ALTER TABLE profiles DROP CONSTRAINT profiles_phone_lookup_hash_key;
CREATE UNIQUE INDEX profiles_verified_phone_uq ON profiles (phone_lookup_hash)
  WHERE phone_verified_at IS NOT NULL;
