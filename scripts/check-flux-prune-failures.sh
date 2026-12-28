#!/usr/bin/env bash
# Fail a deploy whose Flux layers could not delete an object they tried to
# prune at the revision this deploy published (#4734).
#
# Two reads, because neither is enough alone:
#
# 1. The Kustomization events that carry this deploy's revision. A `PruneFailed`
#    event names the object, so it fails the deploy at once. Kubernetes merges
#    or drops events when one object records many in a short time, and a merged
#    event loses its revision, so a missing event proves nothing.
# 2. The status of every platform layer, which is never dropped. When a delete
#    fails, kustomize-controller sets the layer's Ready condition to False with
#    the reason PruneFailed, keeps the object in the inventory and tries again on
#    the next reconcile. So a layer that is Ready at this revision has deleted
#    everything it had to. Each layer must reach that state here; an unreadable
#    or unproven status fails, never passes.
#
# Only the object identity, or the layer's Ready status and reason, is printed,
# never the rest of Flux's message.

set -euo pipefail

usage() {
  printf 'Usage: %s sha256:<64-lowercase-hex-digits>\n' "${0##*/}" >&2
  exit 2
}

[[ "$#" -eq 1 ]] || usage
readonly digest="$1"
[[ "${digest}" =~ ^sha256:[0-9a-f]{64}$ ]] || usage

readonly kubectl_bin="${KUBECTL:-kubectl}"
readonly revision="latest@${digest}"
# A layer can be reconciling again when this runs, so its status gets time to settle.
readonly timeout="${FLUX_PRUNE_TIMEOUT_SECONDS:-300}"
readonly interval="${FLUX_PRUNE_INTERVAL_SECONDS:-10}"
[[ "${timeout}" =~ ^[1-9][0-9]*$ && "${interval}" =~ ^[0-9]+$ ]] || usage
# The root sync and the stages that gate a production deployment.
readonly layers_json='["flux-system","bootstrap","infrastructure-controllers","infrastructure","infrastructure-tenants","infrastructure-services","apps"]'

if ! events="$("${kubectl_bin}" --context admin@prod -n flux-system get events \
  --field-selector involvedObject.kind=Kustomization -o json --request-timeout=20s)"; then
  printf '::error::Could not read the Flux Kustomization events, so a failed prune cannot be ruled out.\n' >&2
  exit 1
fi

# One TSV row per failed prune at this revision: layer, then one identity per
# message line that starts `Kind/namespace/name` or `Kind/name` (or `-` when no
# line names an object).
if ! rows="$(jq -r --arg revision "${revision}" --argjson layers "${layers_json}" '
  [.items[]?
    | select(.involvedObject.name as $name | $layers | index($name))
    | select((.metadata.annotations // {})["kustomize.toolkit.fluxcd.io/revision"] == $revision)
    | select(.reason == "PruneFailed")]
  | .[]
  | [.involvedObject.name,
     ([(.message // "") | split("\n")[]
       | capture("^(?<id>[A-Z][A-Za-z0-9]*(/[a-z0-9][a-z0-9.-]*){1,2})(\\s|$)")?
       | .id] | if length == 0 then "-" else join(",") end)]
  | @tsv' <<<"${events}")"; then
  printf '::error::The Flux Kustomization events could not be parsed, so a failed prune cannot be ruled out.\n' >&2
  exit 1
fi

if [[ -n "${rows}" ]]; then
  failed=0
  while IFS=$'\t' read -r layer objects; do
    failed=$((failed + 1))
    if [[ "${objects}" == '-' ]]; then
      printf '::error::Flux layer %s could not delete an object it was pruning, and its event does not name the object.\n' \
        "${layer}" >&2
    else
      printf '::error::Flux layer %s could not delete %s, which is no longer in the repository but still runs in the cluster.\n' \
        "${layer}" "${objects//,/, }" >&2
    fi
  done <<<"${rows}"
  printf 'Flux reported %d failed prune(s) for %s.\n' "${failed}" "${revision}" >&2
  exit 1
fi

# Names every layer that is not proven to be Ready at this revision, or nothing.
# $1 is the time limit of the request in seconds.
unproven_layers() {
  local status
  if ! status="$("${kubectl_bin}" --context admin@prod -n flux-system get \
    kustomizations.kustomize.toolkit.fluxcd.io -o json --request-timeout="$1s")"; then
    printf 'the Kustomizations could not be read'
    return
  fi
  jq -er --arg revision "${revision}" --argjson layers "${layers_json}" '
    if (.items | type) != "array" then error("not a list") else . end
    | (reduce .items[] as $item ({}; .[$item.metadata.name] = $item)) as $found
    | [$layers[] as $layer
        | $found[$layer] as $item
        | ([$item.status.conditions[]? | select(.type == "Ready")][0] // {}) as $ready
        | if $item == null then "\($layer) does not exist"
          elif $item.status.lastAppliedRevision != $revision then
            "\($layer) has not applied this revision (Ready=\($ready.status // "none"), reason \($ready.reason // "none"))"
          elif $ready.status != "True" or $item.metadata.generation == null
            or $item.status.observedGeneration != $item.metadata.generation then
            "\($layer) is not Ready (Ready=\($ready.status // "none"), reason \($ready.reason // "none"))"
          else empty end]
    | join("; ")' <<<"${status}" || printf 'the Kustomizations could not be parsed'
}

# The deploy holds the shared production lock while this waits, so the time is
# bounded: a request gets at most 20 seconds and never more than what is left.
readonly deadline=$((SECONDS + timeout))
while true; do
  request=$((deadline - SECONDS))
  [[ "${request}" -ge 1 ]] || request=1
  [[ "${request}" -le 20 ]] || request=20
  unproven="$(unproven_layers "${request}")"
  if [[ -z "${unproven}" ]]; then
    printf 'Every Flux layer is Ready at %s, so none of them has a failed prune.\n' "${revision}"
    exit 0
  fi
  ((SECONDS + interval < deadline)) || break
  sleep "${interval}"
done

printf '::error::A failed prune cannot be ruled out for %s: %s.\n' "${revision}" "${unproven}" >&2
exit 1
