#!/bin/sh
set -eu

: "${BEGINITY_RUNTIME_PASSWORD:?BEGINITY_RUNTIME_PASSWORD is required}"

psql \
  --set=ON_ERROR_STOP=1 \
  --set=runtime_password="$BEGINITY_RUNTIME_PASSWORD" \
  --set=database_name="$POSTGRES_DB" \
  --username "$POSTGRES_USER" \
  --dbname "$POSTGRES_DB" <<'SQL'
SELECT format(
  'CREATE ROLE beginity_runtime LOGIN PASSWORD %L NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT',
  :'runtime_password'
) \gexec
SELECT format('GRANT CONNECT ON DATABASE %I TO beginity_runtime', :'database_name') \gexec
GRANT USAGE ON SCHEMA public TO beginity_runtime;
SQL

# Media service runtime role: only ever granted the "media" schema (see
# internal/media/migrations). It cannot read core tables.
: "${BEGINITY_MEDIA_DB_PASSWORD:?BEGINITY_MEDIA_DB_PASSWORD is required}"
psql \
  --set=ON_ERROR_STOP=1 \
  --set=media_password="$BEGINITY_MEDIA_DB_PASSWORD" \
  --set=database_name="$POSTGRES_DB" \
  --username "$POSTGRES_USER" \
  --dbname "$POSTGRES_DB" <<'SQL'
SELECT format(
  'CREATE ROLE beginity_media LOGIN PASSWORD %L NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT',
  :'media_password'
) \gexec
SELECT format('GRANT CONNECT ON DATABASE %I TO beginity_media', :'database_name') \gexec
SQL
