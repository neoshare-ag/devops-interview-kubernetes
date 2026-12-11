#!/usr/bin/env bash
# Build and push the application image used by both api and loadgen.
#
#   ./scripts/build-images.sh <registry> [tag]
#
# Examples:
#   ./scripts/build-images.sh "$REGISTRY" my-fix
#   ./scripts/build-images.sh ghcr.io/neoshare-ag 1.0.0
set -euo pipefail

REGISTRY="${1:?usage: build-images.sh <registry> [tag]}"
TAG="${2:-1.0.0}"
PLATFORM="${PLATFORM:-linux/amd64}"
IMAGE="${REGISTRY}/devops-interview-kubernetes-app:${TAG}"
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

echo "building ${IMAGE} for ${PLATFORM}"
docker build --platform "${PLATFORM}" -t "${IMAGE}" "${ROOT}/src/app"
docker push "${IMAGE}"

cat <<MSG

pushed ${IMAGE}

deploy it with:
  helm upgrade adaptive-demo ${ROOT}/chart --reuse-values --set image.tag=${TAG}

or, for a first install:
  helm install adaptive-demo ${ROOT}/chart \\
    --set registry=${REGISTRY} --set image.tag=${TAG} \\
    --set imagePullSecrets[0].name=registry-pull
MSG
