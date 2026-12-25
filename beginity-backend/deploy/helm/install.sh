#!/usr/bin/env bash
# Install / upgrade beginity-backend on the k3s cluster using the local .env.
# Secrets are never echoed. Values are read from beginity/.env by default.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
CHART="$(cd "$(dirname "$0")/beginity-backend" && pwd)"
CTX="${KUBE_CONTEXT:-k3s}"
NS="${NAMESPACE:-beginity}"
RELEASE="${RELEASE_NAME:-beginity-backend}"
ENV_FILE="${ENV_FILE:-$ROOT/../.env}"
# Prefer explicit VPN/LAN host for clients; do not let local compose PUBLIC_HOST=localhost win.
VPN_PUBLIC_HOST="${VPN_PUBLIC_HOST:-${PUBLIC_HOST_OVERRIDE:-192.168.110.101}}"

if [[ ! -f "$ENV_FILE" ]]; then
  echo "missing env file: $ENV_FILE" >&2
  exit 1
fi

# shellcheck disable=SC1090
set -a
# Parse KEY=VALUE lines only (no export of unrelated shell state).
while IFS= read -r line || [[ -n "$line" ]]; do
  [[ -z "$line" || "$line" =~ ^[[:space:]]*# ]] && continue
  [[ "$line" =~ ^[A-Za-z_][A-Za-z0-9_]*= ]] || continue
  key="${line%%=*}"
  val="${line#*=}"
  printf -v "$key" '%s' "$val"
  export "$key"
done < "$ENV_FILE"
set +a

PUBLIC_HOST="$VPN_PUBLIC_HOST"

: "${POSTGRES_DB:?}"
: "${POSTGRES_USER:?}"
: "${POSTGRES_PASSWORD:?}"
: "${BEGINITY_RUNTIME_PASSWORD:?}"
: "${BEGINITY_MEDIA_DB_PASSWORD:?}"
: "${REDIS_PASSWORD:?}"
: "${AUTH_PEPPER:?}"
: "${PII_ENCRYPTION_KEY:?}"
: "${MEDIA_GRANT_KEY_ID:?}"
: "${MEDIA_GRANT_SIGNING_KEY:?}"
: "${MEDIA_GRANT_PUBLIC_KEY:?}"
: "${MEDIA_RECEIPT_KEY_ID:?}"
: "${MEDIA_RECEIPT_SIGNING_KEY:?}"
: "${MEDIA_RECEIPT_PUBLIC_KEY:?}"
: "${MEDIA_SESSION_KEY:?}"
: "${MEDIA_PLAYBACK_KEY:?}"
: "${S3_BUCKET:?}"
: "${S3_ACCESS_KEY_ID:?}"
: "${S3_SECRET_ACCESS_KEY:?}"
: "${MEDIA_S3_ACCESS_KEY_ID:?}"
: "${MEDIA_S3_SECRET_ACCESS_KEY:?}"

PG_HOST="${RELEASE}-postgres"
REDIS_HOST="${RELEASE}-redis"
WEB_PORT="${WEB_PORT:-3000}"
MEDIA_PORT="${MEDIA_PORT:-8090}"
S3_PORT="${S3_PORT:-8333}"
MAILER="${MAILER:-dev-file}"

DATABASE_URL="postgres://beginity_runtime:${BEGINITY_RUNTIME_PASSWORD}@${PG_HOST}:5432/${POSTGRES_DB}?sslmode=disable"
MIGRATION_DATABASE_URL="postgres://${POSTGRES_USER}:${POSTGRES_PASSWORD}@${PG_HOST}:5432/${POSTGRES_DB}?sslmode=disable"
REDIS_URL="redis://default:${REDIS_PASSWORD}@${REDIS_HOST}:6379/0"
MEDIA_DATABASE_URL="postgres://beginity_media:${BEGINITY_MEDIA_DB_PASSWORD}@${PG_HOST}:5432/${POSTGRES_DB}?sslmode=disable"
MEDIA_MIGRATION_DATABASE_URL="postgres://${POSTGRES_USER}:${POSTGRES_PASSWORD}@${PG_HOST}:5432/${POSTGRES_DB}?sslmode=disable"
MEDIA_REDIS_URL="$REDIS_URL"
MEDIA_RECEIPT_PUBLIC_KEYS="${MEDIA_RECEIPT_KEY_ID}:${MEDIA_RECEIPT_PUBLIC_KEY}"
MEDIA_GRANT_PUBLIC_KEYS="${MEDIA_GRANT_KEY_ID}:${MEDIA_GRANT_PUBLIC_KEY}"

kubectl --context "$CTX" create namespace "$NS" --dry-run=client -o yaml | kubectl --context "$CTX" apply -f -

echo "==> Applying opaque Secret ${RELEASE}-env (keys only logged)"
kubectl --context "$CTX" -n "$NS" create secret generic "${RELEASE}-env" \
  --from-literal=POSTGRES_DB="$POSTGRES_DB" \
  --from-literal=POSTGRES_USER="$POSTGRES_USER" \
  --from-literal=POSTGRES_PASSWORD="$POSTGRES_PASSWORD" \
  --from-literal=BEGINITY_RUNTIME_PASSWORD="$BEGINITY_RUNTIME_PASSWORD" \
  --from-literal=BEGINITY_MEDIA_DB_PASSWORD="$BEGINITY_MEDIA_DB_PASSWORD" \
  --from-literal=REDIS_PASSWORD="$REDIS_PASSWORD" \
  --from-literal=DATABASE_URL="$DATABASE_URL" \
  --from-literal=MIGRATION_DATABASE_URL="$MIGRATION_DATABASE_URL" \
  --from-literal=REDIS_URL="$REDIS_URL" \
  --from-literal=MEDIA_DATABASE_URL="$MEDIA_DATABASE_URL" \
  --from-literal=MEDIA_MIGRATION_DATABASE_URL="$MEDIA_MIGRATION_DATABASE_URL" \
  --from-literal=MEDIA_REDIS_URL="$MEDIA_REDIS_URL" \
  --from-literal=AUTH_PEPPER="$AUTH_PEPPER" \
  --from-literal=PII_ENCRYPTION_KEY="$PII_ENCRYPTION_KEY" \
  --from-literal=MAILER="$MAILER" \
  --from-literal=MAILGUN_DOMAIN="${MAILGUN_DOMAIN:-}" \
  --from-literal=MAILGUN_API_KEY="${MAILGUN_API_KEY:-}" \
  --from-literal=MAILGUN_FROM="${MAILGUN_FROM:-}" \
  --from-literal=MAILGUN_API_BASE="${MAILGUN_API_BASE:-}" \
  --from-literal=SMTP_ADDR="${SMTP_ADDR:-}" \
  --from-literal=SMTP_USERNAME="${SMTP_USERNAME:-}" \
  --from-literal=SMTP_PASSWORD="${SMTP_PASSWORD:-}" \
  --from-literal=SMTP_FROM="${SMTP_FROM:-}" \
  --from-literal=TWILIO_ACCOUNT_SID="${TWILIO_ACCOUNT_SID:-}" \
  --from-literal=TWILIO_AUTH_TOKEN="${TWILIO_AUTH_TOKEN:-}" \
  --from-literal=TWILIO_FROM="${TWILIO_FROM:-}" \
  --from-literal=AI_BASE_URL="${AI_BASE_URL:-}" \
  --from-literal=AI_MODEL="${AI_MODEL:-}" \
  --from-literal=AI_API_KEY="${AI_API_KEY:-}" \
  --from-literal=AI_TIMEOUT_MS="${AI_TIMEOUT_MS:-}" \
  --from-literal=AI_THINKING="${AI_THINKING:-}" \
  --from-literal=AI_MODERATION_ON_ERROR="${AI_MODERATION_ON_ERROR:-}" \
  --from-literal=AI_VISION_MODEL="${AI_VISION_MODEL:-}" \
  --from-literal=AI_VISION_BASE_URL="${AI_VISION_BASE_URL:-}" \
  --from-literal=AI_VISION_API_KEY="${AI_VISION_API_KEY:-}" \
  --from-literal=AI_VISION_TIMEOUT_MS="${AI_VISION_TIMEOUT_MS:-}" \
  --from-literal=AI_VISION_THINKING="${AI_VISION_THINKING:-}" \
  --from-literal=MEDIA_VISION_FRAMES="${MEDIA_VISION_FRAMES:-}" \
  --from-literal=MEDIA_VISION_WAIT_MINUTES="${MEDIA_VISION_WAIT_MINUTES:-}" \
  --from-literal=AI_AUDIO_MODEL="${AI_AUDIO_MODEL:-}" \
  --from-literal=AI_AUDIO_BASE_URL="${AI_AUDIO_BASE_URL:-}" \
  --from-literal=AI_AUDIO_API_KEY="${AI_AUDIO_API_KEY:-}" \
  --from-literal=AI_AUDIO_TIMEOUT_MS="${AI_AUDIO_TIMEOUT_MS:-}" \
  --from-literal=AI_REASONING_MODEL="${AI_REASONING_MODEL:-}" \
  --from-literal=AI_REASONING_BASE_URL="${AI_REASONING_BASE_URL:-}" \
  --from-literal=AI_REASONING_API_KEY="${AI_REASONING_API_KEY:-}" \
  --from-literal=AI_REASONING_TIMEOUT_MS="${AI_REASONING_TIMEOUT_MS:-}" \
  --from-literal=AI_REASONING_THINKING="${AI_REASONING_THINKING:-}" \
  --from-literal=ADMIN_EMAILS="${ADMIN_EMAILS:-}" \
  --from-literal=MEDIA_GRANT_KEY_ID="$MEDIA_GRANT_KEY_ID" \
  --from-literal=MEDIA_GRANT_SIGNING_KEY="$MEDIA_GRANT_SIGNING_KEY" \
  --from-literal=MEDIA_GRANT_PUBLIC_KEYS="$MEDIA_GRANT_PUBLIC_KEYS" \
  --from-literal=MEDIA_RECEIPT_KEY_ID="$MEDIA_RECEIPT_KEY_ID" \
  --from-literal=MEDIA_RECEIPT_SIGNING_KEY="$MEDIA_RECEIPT_SIGNING_KEY" \
  --from-literal=MEDIA_RECEIPT_PUBLIC_KEYS="$MEDIA_RECEIPT_PUBLIC_KEYS" \
  --from-literal=MEDIA_SESSION_KEY="$MEDIA_SESSION_KEY" \
  --from-literal=MEDIA_PLAYBACK_KEY="$MEDIA_PLAYBACK_KEY" \
  --from-literal=S3_BUCKET="$S3_BUCKET" \
  --from-literal=S3_ACCESS_KEY_ID="$S3_ACCESS_KEY_ID" \
  --from-literal=S3_SECRET_ACCESS_KEY="$S3_SECRET_ACCESS_KEY" \
  --from-literal=MEDIA_S3_ACCESS_KEY_ID="$MEDIA_S3_ACCESS_KEY_ID" \
  --from-literal=MEDIA_S3_SECRET_ACCESS_KEY="$MEDIA_S3_SECRET_ACCESS_KEY" \
  --dry-run=client -o yaml | kubectl --context "$CTX" apply -f -

# SeaweedFS S3 identities (admin + least-privilege media service)
S3_JSON=$(python3 - <<'PY'
import json, os
doc = {
  "identities": [
    {
      "name": "admin",
      "credentials": [{
        "accessKey": os.environ["S3_ACCESS_KEY_ID"],
        "secretKey": os.environ["S3_SECRET_ACCESS_KEY"],
      }],
      "actions": ["Admin", "Read", "Write", "List", "Tagging"],
    },
    {
      "name": "media-service",
      "credentials": [{
        "accessKey": os.environ["MEDIA_S3_ACCESS_KEY_ID"],
        "secretKey": os.environ["MEDIA_S3_SECRET_ACCESS_KEY"],
      }],
      "actions": [
        f"Read:{os.environ['S3_BUCKET']}",
        f"Write:{os.environ['S3_BUCKET']}",
        f"List:{os.environ['S3_BUCKET']}",
      ],
    },
  ]
}
print(json.dumps(doc))
PY
)

kubectl --context "$CTX" -n "$NS" create secret generic "${RELEASE}-seaweedfs-s3" \
  --from-literal=s3.json="$S3_JSON" \
  --dry-run=client -o yaml | kubectl --context "$CTX" apply -f -

EXTRA_HELM_ARGS=()
if [[ "${MEDIA_WORKER_REPLICAS:-}" != "" ]]; then
  EXTRA_HELM_ARGS+=(--set "media.worker.replicas=${MEDIA_WORKER_REPLICAS}")
fi
# HELM_WAIT=0 skips --wait (useful over flaky VPN control-plane watches).
echo "==> Helm upgrade --install $RELEASE"
helm_cmd=(helm --kube-context "$CTX" upgrade --install "$RELEASE" "$CHART"
  --namespace "$NS"
  --set "publicHost=$PUBLIC_HOST"
  --set-string "webPort=${WEB_PORT:-3000}"
  --set-string "mediaPort=${MEDIA_PORT:-8090}"
  --set-string "s3Port=${S3_PORT:-8333}"
  --set-string "media.worker.concurrency=${MEDIA_WORKER_CONCURRENCY:-2}"
)
if ((${#EXTRA_HELM_ARGS[@]})); then
  helm_cmd+=("${EXTRA_HELM_ARGS[@]}")
fi
# HELM_VALUES=path/to/values-production.yaml layers your own overrides on the defaults.
if [[ -n "${HELM_VALUES:-}" ]]; then
  helm_cmd+=(-f "$HELM_VALUES")
fi
if [[ "${HELM_WAIT:-1}" != "0" ]]; then
  helm_cmd+=(--wait --timeout 10m)
fi
"${helm_cmd[@]}"

echo "==> Release status"
helm --kube-context "$CTX" status "$RELEASE" -n "$NS"
kubectl --context "$CTX" -n "$NS" get pods,svc,ingress -o wide
echo
echo "API health (VPN/LAN): http://${PUBLIC_HOST}:8080/health/live"
echo "GraphQL:              http://${PUBLIC_HOST}:8080/graphql"
echo "Media:                http://${PUBLIC_HOST}:8090/health/live"
echo "S3 gateway:           http://${PUBLIC_HOST}:8333"
echo "Traefik ingress also serves /health and /graphql on http://${PUBLIC_HOST}/"
