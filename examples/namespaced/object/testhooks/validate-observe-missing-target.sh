#!/usr/bin/env bash
set -aeuo pipefail

# This script validates that an observe-only Object becomes unavailable when
# its target is deleted and available again once the target is restored,
# triggered by the uptest framework via `uptest.upbound.io/post-assert-hook`:
# https://github.com/crossplane/uptest/tree/e64457e2cce153ada54da686c8bf96143f3f6329?tab=readme-ov-file#hooks
KUBECTL="kubectl"
NAMESPACE="default"
OBJECT="object.kubernetes.m.crossplane.io/observed-secret"
TARGET="observed-secret"

# An annotation change makes the provider reconcile the Object without waiting
# for the poll interval.
reconcile() {
  ${KUBECTL} -n "${NAMESPACE}" annotate "${OBJECT}" "e2e.crossplane.io/reconcile=$1" --overwrite
}

observed_name() {
  ${KUBECTL} -n "${NAMESPACE}" get "${OBJECT}" -o jsonpath='{.status.atProvider.manifest.metadata.name}'
}

if [ "$(observed_name)" != "${TARGET}" ]; then
  echo "Expected status.atProvider.manifest to hold the observed Secret before deleting it"
  exit 1
fi

echo "Deleting the observed Secret"
${KUBECTL} -n "${NAMESPACE}" delete secret "${TARGET}" --wait
reconcile target-deleted

echo "Checking that the Object becomes unavailable"
${KUBECTL} -n "${NAMESPACE}" wait "${OBJECT}" --for=condition=Ready=false --timeout=60s
if [ -n "$(observed_name)" ]; then
  echo "Expected status.atProvider.manifest to be cleared but it still holds the deleted Secret"
  exit 1
fi
echo "Checking that the Object becomes unavailable...Success"

echo "Restoring the observed Secret"
${KUBECTL} -n "${NAMESPACE}" create secret generic "${TARGET}" --from-literal=key=value
reconcile target-restored

echo "Checking that the Object becomes available again"
${KUBECTL} -n "${NAMESPACE}" wait "${OBJECT}" --for=condition=Ready=true --timeout=60s
if [ "$(observed_name)" != "${TARGET}" ]; then
  echo "Expected status.atProvider.manifest to hold the restored Secret"
  exit 1
fi
echo "Checking that the Object becomes available again...Success"
