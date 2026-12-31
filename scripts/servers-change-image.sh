#!/usr/bin/env bash
#
# Tells a production deploy to leave the servers alone while remove-iscsi-from-servers.yaml
# (#5781) is half done: some permanent servers run the image without iSCSI, the others still
# the one main describes. KSail would move the finished servers back, so the plan check stops
# every cluster update then, and with it every deploy. With `running=true` the deploy publishes
# its manifests and skips only the cluster update.
#
# It says so only for exactly these two images on exactly the declared servers. Anything else,
# also a state that cannot be read, leaves the cluster update and its plan check in place.
#
# Delete this script and its step together with that workflow.
#
# PUBLIC LOG: print numbers only, never a server's name or kubectl's own error text.

set -euo pipefail

# The SHA-256 of talos/factory-schematic.yaml with and without iSCSI.
readonly old=93f5f26de33d6534dcd3444c2b244d125f8e72eac7d6b9eddd17e11046cf50d1
readonly new=cbe8b54248ecae548fdd6a6240d0cbd5ad1ce85d4f5d1c1e250a69d619c5d1c2

keep_update() {
  echo "$1 The cluster update runs as usual."
  exit 0
}

described="$(openssl dgst -sha256 -r talos/factory-schematic.yaml 2>/dev/null | cut -d ' ' -f 1 || true)"
[[ "${described}" == "${old}" ]] || keep_update "This change does not describe the image with iSCSI."
servers="$(yq -r '.spec.cluster | .controlPlanes + .workers' ksail.prod.yaml 2>/dev/null || true)"
[[ "${servers}" =~ ^[1-9][0-9]*$ ]] || keep_update "The number of servers cannot be read."

finished="$(kubectl --context admin@prod --request-timeout=30s get nodes --output=json 2>/dev/null |
  jq --slurp --raw-output --exit-status --arg old "${old}" --arg new "${new}" --argjson servers "${servers}" '
    select(length == 1) | [.[0].items[]
      | select(((.metadata.labels // {}) | has("ksail.io/autoscaled") | not) and (.metadata.name | startswith("autoscale-") | not))
      | .metadata.annotations["extensions.talos.dev/schematic"]]
    | select(length == $servers and all(.[]; . == $old or . == $new))
    | map(select(. == $new)) | length' 2>/dev/null)" ||
  keep_update "The servers do not all run one of the two images, or cannot be read."
((finished > 0 && finished < servers)) || keep_update "All servers run the same image."

echo 'running=true' >>"${GITHUB_OUTPUT:?}"
echo "::warning title=Servers left alone::${finished} of ${servers} servers run the image without iSCSI. The manifests go live, but no server setting changes until the restarts are finished: docs/dr/runbook.md, scenario 2."
