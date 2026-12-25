#!/usr/bin/env bash
# Load Let's Encrypt certbot material into k8s Secret beginity-tls.
# Default paths match the Mac certbot config used for beginity.com DNS-01.
set -euo pipefail

CTX="${KUBE_CONTEXT:-k3s}"
NS="${NAMESPACE:-beginity}"
SECRET_NAME="${TLS_SECRET_NAME:-beginity-tls}"
LE_LIVE="${LE_LIVE:-$HOME/.config/beginity/letsencrypt/config/live/beginity.com}"
CERT="${CERT:-$LE_LIVE/fullchain.pem}"
KEY="${KEY:-$LE_LIVE/privkey.pem}"

[[ -f "$CERT" && -f "$KEY" ]] || { echo "missing $CERT / $KEY" >&2; exit 1; }

openssl x509 -in "$CERT" -noout -subject -dates -ext subjectAltName

kubectl --context "$CTX" -n "$NS" create secret tls "$SECRET_NAME" \
  --cert="$CERT" \
  --key="$KEY" \
  --dry-run=client -o yaml | kubectl --context "$CTX" apply -f -

kubectl --context "$CTX" -n "$NS" get secret "$SECRET_NAME"
echo "Ensure Ingress tls.secretName=${SECRET_NAME} (helm tls.enabled=true)."
