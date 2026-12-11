#!/usr/bin/env bash
# Reset the exercise to its original broken state. Run between candidates.
#
#   ./scripts/reset.sh [release] [namespace]
#
# This uninstalls before installing on purpose. A `helm upgrade` cannot move a
# Deployment from strategy RollingUpdate back to Recreate - the API server
# rejects it because the defaulted spec.strategy.rollingUpdate field persists:
#   "spec.strategy.rollingUpdate: Forbidden: may not be specified when
#    strategy `type` is 'Recreate'"
# Since switching api.strategy is one of the fixes we expect candidates to make,
# an upgrade-based reset would fail exactly when it matters.
set -euo pipefail

RELEASE="${1:-adaptive-demo}"
NAMESPACE="${2:-default}"
# The chart has no default registry, so the reset has to supply the one this
# environment was provisioned with.
REGISTRY="${REGISTRY:?set REGISTRY to the registry hostname for this environment}"
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
EXTRA_VALUES="${EXTRA_VALUES:-}"

# Discard any chart edits a previous candidate left behind.
git -C "${ROOT}" checkout -- chart/

if helm status "${RELEASE}" -n "${NAMESPACE}" >/dev/null 2>&1; then
  echo "uninstalling previous release"
  helm uninstall "${RELEASE}" -n "${NAMESPACE}" --wait --timeout 5m
  # Deployments are gone; nothing persists because storage is emptyDir.
fi

# shellcheck disable=SC2086
helm install "${RELEASE}" "${ROOT}/chart" \
  -n "${NAMESPACE}" --create-namespace \
  -f "${ROOT}/chart/values.yaml" \
  --set "registry=${REGISTRY}" \
  --set 'imagePullSecrets[0].name=registry-pull' ${EXTRA_VALUES} \
  --wait --timeout 10m

echo "waiting for traffic to settle"
sleep 15
kubectl -n "${NAMESPACE}" exec deploy/loadgen -- wget -qO- --post-data= http://localhost:8081/reset >/dev/null
echo
echo "reset complete. Confirm the dashboard shows loss on:"
echo "  kubectl -n ${NAMESPACE} rollout restart deployment/api"
