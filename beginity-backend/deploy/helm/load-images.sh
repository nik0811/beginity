#!/usr/bin/env bash
# Build linux/amd64 images on this Mac and import them into every k3s node's containerd.
# Does not require SSH to nodes — uses a privileged DaemonSet + kubectl cp.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
CTX="${KUBE_CONTEXT:-k3s}"
NS="${IMPORT_NAMESPACE:-kube-system}"
TAG="${IMAGE_TAG:-k3s}"
WORKDIR="${WORKDIR:-/tmp/beginity-k3s-images}"
PLATFORM="${PLATFORM:-linux/amd64}"

mkdir -p "$WORKDIR"
export KUBECONFIG="${KUBECONFIG:-$HOME/.kube/config}"

echo "==> Building core-api ($PLATFORM)"
docker buildx build --platform "$PLATFORM" \
  -t "beginity/core-api:${TAG}" \
  -f "$ROOT/Dockerfile" \
  --load \
  "$ROOT"

echo "==> Building media-api ($PLATFORM)"
docker buildx build --platform "$PLATFORM" \
  -t "beginity/media-api:${TAG}" \
  -f "$ROOT/Dockerfile.media" \
  --target media-api \
  --load \
  "$ROOT"

echo "==> Building media-worker ($PLATFORM)"
docker buildx build --platform "$PLATFORM" \
  -t "beginity/media-worker:${TAG}" \
  -f "$ROOT/Dockerfile.media" \
  --target media-worker \
  --load \
  "$ROOT"

IMAGES=(
  "beginity/core-api:${TAG}"
  "beginity/media-api:${TAG}"
  "beginity/media-worker:${TAG}"
)

TAR="$WORKDIR/beginity-images.tar"
echo "==> Saving images to $TAR"
docker save -o "$TAR" "${IMAGES[@]}"
ls -lh "$TAR"

DS=beginity-image-import
# hostPath so kubectl cp lands on the node filesystem; nsenter -m can then see the tar.
cat <<'YAML' | kubectl --context "$CTX" apply -f -
apiVersion: apps/v1
kind: DaemonSet
metadata:
  name: beginity-image-import
  namespace: kube-system
  labels:
    app: beginity-image-import
spec:
  selector:
    matchLabels:
      app: beginity-image-import
  template:
    metadata:
      labels:
        app: beginity-image-import
    spec:
      hostPID: true
      hostNetwork: true
      tolerations:
        - operator: Exists
      containers:
        - name: importer
          image: debian:13-slim
          command: ["bash", "-c", "sleep 3600"]
          securityContext:
            privileged: true
          volumeMounts:
            - name: import
              mountPath: /import
      volumes:
        - name: import
          hostPath:
            path: /var/tmp/beginity-import
            type: DirectoryOrCreate
YAML

echo "==> Waiting for import DaemonSet pods"
kubectl --context "$CTX" -n "$NS" rollout status "ds/$DS" --timeout=300s
PODS=$(kubectl --context "$CTX" -n "$NS" get pods -l app=beginity-image-import -o jsonpath='{.items[*].metadata.name}')

for pod in $PODS; do
  echo "==> Copying image tar to $pod"
  kubectl --context "$CTX" -n "$NS" exec "$pod" -- mkdir -p /import
  kubectl --context "$CTX" -n "$NS" cp "$TAR" "$pod:/import/images.tar"
  echo "==> Importing on $pod (nsenter into host)"
  kubectl --context "$CTX" -n "$NS" exec "$pod" -- bash -c '
    set -euo pipefail
    nsenter -t 1 -m -u -i -n -- k3s ctr -n k8s.io images import /var/tmp/beginity-import/images.tar
    rm -f /import/images.tar
  '
done

echo "==> Cleaning import DaemonSet"
kubectl --context "$CTX" -n "$NS" delete ds "$DS" --wait=false
rm -f "$TAR"
echo "Images imported: ${IMAGES[*]}"
