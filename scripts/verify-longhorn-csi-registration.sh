#!/usr/bin/env bash
# shellcheck disable=SC2016 # jq expands its own variables.
set -euo pipefail

scratch="$(mktemp -d)"
trap 'rm -rf "$scratch"' EXIT

k() {
  kubectl --context admin@prod "$@" --request-timeout=12s -o json
}

unverified() {
  printf '::error::Longhorn CSI registration is unverified\n' >&2
  exit 1
}

k -n longhorn-system get helmrelease longhorn >"$scratch/helm.json" || unverified
if jq -e '.spec.chartRef == null and .spec.chart.spec.chart == "longhorn"' "$scratch/helm.json" >/dev/null; then
  exit 0
fi

image="$(jq -er '
  select(.spec.chartRef.kind == "OCIRepository" and .spec.chartRef.name == "longhorn-platform" and
    (.spec.chartRef.namespace // "longhorn-system") == "longhorn-system" and
    .metadata.generation > 0 and .metadata.generation == .status.observedGeneration and
    any(.status.conditions[]; .type == "Ready" and .status == "True")) |
  .spec.values.image.longhorn.manager |
  select(.registry == "ghcr.io" and .repository == "devantler-tech/platform-longhorn-manager" and
    (.tag | test("^v1\\.13\\.[01]-platform\\.[0-9]+@sha256:[a-f0-9]{64}$"))) |
  "\(.registry)/\(.repository):\(.tag)"
' "$scratch/helm.json")" || unverified

registered() {
  k -n longhorn-system get daemonset longhorn-csi-plugin >"$scratch/driver.json" &&
    k -n longhorn-system get pods -l app=longhorn-csi-plugin >"$scratch/pods.json" &&
    k get csinodes.storage.k8s.io >"$scratch/nodes.json" &&
    jq -ne --arg image "$image" --slurpfile drivers "$scratch/driver.json" \
      --slurpfile pods "$scratch/pods.json" --slurpfile nodes "$scratch/nodes.json" '
      # The Pod requests the exact pin. Containerd can report a cached tag
      # in status.image, so use the running imageID for the digest check.
      def runtime_digest:
        strings | capture("^(?:(?:docker-pullable://)?[^@[:space:]]+@|(?:containerd|docker)://)?(?<digest>sha256:[a-f0-9]{64})$").digest;
      ($image | split("@")[-1]) as $digest |
      $drivers[0] as $set | $set.status.desiredNumberScheduled as $desired |
      [$pods[0].items[] | select(.metadata.deletionTimestamp == null)] as $running |
      [$running[].spec.nodeName] as $driverNodes |
      select($desired > 0 and $set.metadata.uid != null and
        $set.metadata.generation > 0 and $set.metadata.generation == $set.status.observedGeneration and
        $set.status.numberReady == $desired and $set.status.numberAvailable == $desired and
        $set.status.updatedNumberScheduled == $desired and
        ($running | length) == $desired and ($driverNodes | unique | length) == $desired and
        any($set.spec.template.spec.containers[]; .name == "longhorn-csi-plugin" and .image == $image and
          .securityContext.runAsUser == 0 and .securityContext.runAsGroup == 0) and
        all($running[]; . as $pod |
          (.spec.nodeName | type) == "string" and .spec.nodeName != "" and .status.phase == "Running" and
          any(.metadata.ownerReferences[]; .kind == "DaemonSet" and .uid == $set.metadata.uid and .controller == true) and
          any(.spec.containers[]; .name == "longhorn-csi-plugin" and .image == $image and
            .securityContext.runAsUser == 0 and .securityContext.runAsGroup == 0) and
          all(.status.containerStatuses[]; .ready == true and .state.running != null) and
          any(.status.containerStatuses[]; .name == "longhorn-csi-plugin" and (.imageID | runtime_digest) == $digest) and
          any(.status.containerStatuses[]; .name == "node-driver-registrar") and
          any($nodes[0].items[]; .metadata.name == $pod.spec.nodeName and .metadata.deletionTimestamp == null and
            ([.spec.drivers[] | select(.name == "driver.longhorn.io" and .nodeID == $pod.spec.nodeName)] | length) == 1))) |
      $desired
    '
}

started=$SECONDS
for ((attempt = 0; attempt < 13; attempt++)); do
  if workers="$(registered)"; then
    printf 'Longhorn CSI is Ready and registered on %s worker nodes.\n' "$workers"
    exit 0
  fi
  if ((SECONDS - started >= 120 || attempt == 12)); then
    break
  fi
  sleep 10
done
unverified
