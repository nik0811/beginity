#!/usr/bin/env bash
# Issue a publicly trusted Let's Encrypt certificate for:
#   api.beginity.com, app.beginity.com, assets.beginity.com, media.beginity.com
# then load it into k8s as Secret beginity-tls for Traefik Ingress TLS.
#
# Uses lego (ACME client) with GoDaddy DNS-01. Certbot's GoDaddy plugin is not
# available via Homebrew; lego talks to the same Let's Encrypt CA and produces
# the same class of valid certificate. HTTP-01 cannot work while A records point
# at private VPN IPs (192.168.110.x).
#
# Prerequisites:
#   export GODADDY_API_KEY='...'
#   export GODADDY_API_SECRET='...'
#   export LETSENCRYPT_EMAIL='you@example.com'
# Create a production key at https://developer.godaddy.com/keys
set -euo pipefail

CTX="${KUBE_CONTEXT:-k3s}"
NS="${NAMESPACE:-beginity}"
SECRET_NAME="${TLS_SECRET_NAME:-beginity-tls}"
EMAIL="${LETSENCRYPT_EMAIL:?set LETSENCRYPT_EMAIL}"
PATH_LEGO="${PATH_LEGO:-$HOME/.local/share/beginity/lego}"
mkdir -p "$PATH_LEGO"

: "${GODADDY_API_KEY:?set GODADDY_API_KEY}"
: "${GODADDY_API_SECRET:?set GODADDY_API_SECRET}"

export GODADDY_API_KEY
export GODADDY_API_SECRET

echo "==> Issuing cert via Let's Encrypt DNS-01 (GoDaddy)"
lego --accept-tos \
  --email "$EMAIL" \
  --dns godaddy \
  --path "$PATH_LEGO" \
  --domains api.beginity.com \
  --domains app.beginity.com \
  --domains assets.beginity.com \
  --domains media.beginity.com \
  run

CERT="$PATH_LEGO/certificates/api.beginity.com.crt"
KEY="$PATH_LEGO/certificates/api.beginity.com.key"
[[ -f "$CERT" && -f "$KEY" ]] || { echo "missing $CERT / $KEY" >&2; exit 1; }

echo "==> Applying Secret ${NS}/${SECRET_NAME}"
kubectl --context "$CTX" -n "$NS" create secret tls "$SECRET_NAME" \
  --cert="$CERT" \
  --key="$KEY" \
  --dry-run=client -o yaml | kubectl --context "$CTX" apply -f -

kubectl --context "$CTX" -n "$NS" get secret "$SECRET_NAME"
echo "Renew: lego --path $PATH_LEGO --dns godaddy --domains ... renew && re-apply secret"
echo "Then ensure Ingress tls: secretName: ${SECRET_NAME}"
