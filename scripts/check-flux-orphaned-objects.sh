#!/usr/bin/env bash
#
# Reports objects that Flux applied to the cluster but that no Flux Kustomization
# tracks any more, and fails on those a failed deploy left behind (#3502).
#
# Flux records every object a Kustomization applies in that Kustomization's
# inventory, and prunes an object when a later revision stops declaring it. An
# object carrying `kustomize.toolkit.fluxcd.io/prune: disabled` is the exception:
# Flux drops it from the inventory and leaves it running. Nothing updates or
# removes it after that.
#
# A merge-group deploy that fails after Flux has applied part of its revision
# leaves exactly that behind. On 2026-08-30 an evicted revision created a
# namespace and a HelmRelease that main did not declare. The heal job restored
# main and reported success, and the HelmRelease sat in prod at Ready=False for
# 38 hours until someone found it by hand. The heal runs this check after it has
# re-deployed main, so a green heal means nothing the failed revision applied is
# still running outside Flux.
# A delete that is waiting for finalizers is reported on the last read as an
# advisory. An accepted deletion does not mean the object is gone.
#
# FLUX_ORPHANS_SINCE (a UTC timestamp, such as the merge group's creation time)
# separates that residue from older orphans. An orphan created or written by
# kustomize-controller at or after it fails the check: reapplying a retained
# object preserves its creation time. Status writes and other field managers
# do not establish a Flux apply. Missing or invalid write times cannot prove
# that an object predates the boundary, so those are included conservatively.
# When the heal restores a newer main, those times cannot distinguish a failed
# candidate from a legitimate retirement on main. FLUX_ORPHANS_BASE_SHA is the
# failed merge group's base, and FLUX_ORPHANS_RECOVERY_SHA is the exact checked-
# out recovery commit. Recent untracked objects are UNKNOWN unless both are
# valid matching commit IDs. Without a time boundary every orphan still fails.
# An older one is reported but does not fail it: it is usually a prune-protected
# object whose manifest a retirement removed on purpose and which is waiting to
# be deleted by hand, and the prune-protected-orphan-alert CronJob escalates
# those once that window has passed (#3503). Without FLUX_ORPHANS_SINCE every
# orphan fails the check.
#
# What counts as an orphan: an object that kustomize-controller wrote (it holds a
# managedFields entry from that field manager), that carries the
# `kustomize.toolkit.fluxcd.io/name` label Flux puts on everything it applies, and
# whose inventory ID is in no Kustomization's inventory. Both markers are needed:
# controllers copy the label onto objects they derive (Endpoints and
# EndpointSlices from a Service, cert-manager Orders, Terraform state locks), and
# none of those has a kustomize-controller field manager. The inventory ID follows
# Flux's own encoding, `<namespace>_<name>_<group>_<kind>`, with `:` in the name
# of an RBAC Role, ClusterRole, RoleBinding or ClusterRoleBinding written as `__`.
#
# What is deliberately not reported: an object handed to
# another controller on purpose (annotated
# `platform.devantler.tech/prune-orphan: adopted`),
# because an ownerReference alone proves only a garbage-collection dependency,
# and an object already being deleted. A recent object whose Kustomization exists
# but is not Ready, or has recorded no inventory, cannot be judged, because Flux
# records the inventory only after a whole apply succeeds; that is UNKNOWN.
#
# An inventory says nothing about a revision its Kustomization has not applied
# yet. If one still records the failed revision, that revision's residue is in it
# and would pass as tracked. So every Kustomization must be Ready at the revision
# its source currently holds, with both reporting Ready for their current
# metadata generation; one that is not, and whose inventory lists a recent
# object (any object, without FLUX_ORPHANS_SINCE), makes the result UNKNOWN. The
# result is also UNKNOWN while any Kustomization is Reconciling, reports Ready
# as Unknown, or last attempted a different revision from its current source.
# An old inventory cannot rule out a candidate build that has not applied yet.
# Those states must clear on the settling read before recovery can pass. The
# sources themselves must hold the revision being checked: a cached artifact
# or Ready condition from an earlier spec does not establish this. The heal's
# deploy composite reconciles them through `ksail workload reconcile`, and this
# check verifies the resulting status before trusting the inventories.
#
# Every listable resource type is read except the aggregated APIs, which an
# extension server serves rather than the API server. They hold no objects Flux
# applies here, and the largest of them ignores label selectors and returns every
# object it stores (about 17,000 scan results). The groups skipped are printed, so
# the scope of a read is never implicit. For the same reason, a discovery failure
# confined to aggregated groups does not fail the read.
#
# Flux applies an object before it records the new inventory, so an object
# created during a reconcile can be read before its Kustomization lists it.
# Objects are therefore read before the inventories, and those before the
# sources, and a finding is reported only when a second read after
# FLUX_ORPHANS_SETTLE_SECONDS still has it. Even a clean first snapshot must be
# read again: an in-flight candidate apply may not have created its residue yet.
# A finding the latest read shows and the one before it did not gets one more read after
# the same interval, up to four reads in total (#4551); it is then confirmed if
# it is still there and cleared if it is gone. A clean result always rests on a
# final read without findings.
#
#   exit 0  no orphan to fail on (older orphans, if any, are listed as warnings)
#   exit 1  an orphan to fail on: it is named, and nothing will update or prune it
#   exit 2  the cluster could not be read completely, nothing was examined, or
#           the inventories could not be trusted to judge a recent object
#
# Read-only. Every API request is bounded by a request timeout.

set -euo pipefail

kubectl_bin="${FLUX_ORPHANS_KUBECTL_BIN:-kubectl}"
context="${FLUX_ORPHANS_CONTEXT:-admin@prod}"
since="${FLUX_ORPHANS_SINCE:-}"
base_sha="${FLUX_ORPHANS_BASE_SHA:-}"
recovery_sha="${FLUX_ORPHANS_RECOVERY_SHA:-}"
baseline_matches=false
if [[ "${base_sha}" =~ ^[0-9a-f]{40}$ && "${recovery_sha}" =~ ^[0-9a-f]{40}$ && "${base_sha}" == "${recovery_sha}" ]]; then
  baseline_matches=true
fi
settle_seconds="${FLUX_ORPHANS_SETTLE_SECONDS:-60}"
retry_seconds="${FLUX_ORPHANS_RETRY_SECONDS:-20}"
readonly read_attempts=3
readonly request_timeout='60s'
readonly owner_label='kustomize.toolkit.fluxcd.io/name'
readonly owner_namespace_label='kustomize.toolkit.fluxcd.io/namespace'
readonly prune_annotation='kustomize.toolkit.fluxcd.io/prune'
readonly adopted_annotation='platform.devantler.tech/prune-orphan'
readonly flux_manager='kustomize-controller'
readonly partial_discovery='unable to retrieve the complete list of server APIs: '

# summary appends operator-readable results when GitHub provides a step summary.
summary() {
  if [[ -n "${GITHUB_STEP_SUMMARY:-}" ]]; then
    printf '%s\n' "$@" >>"${GITHUB_STEP_SUMMARY}"
  fi
}

if ! [[ "${settle_seconds}" =~ ^[0-9]+$ && "${retry_seconds}" =~ ^[0-9]+$ ]]; then
  echo "::error::FLUX_ORPHANS_SETTLE_SECONDS and FLUX_ORPHANS_RETRY_SECONDS must be whole numbers of seconds."
  exit 2
fi
# The boundary uses whole UTC seconds. Kubernetes write times may also contain
# fractional seconds, which evaluation normalizes before comparing. A merge-
# group timestamp may carry +00:00; any other offset is refused.
case "${since}" in
  *+00:00) since="${since%+00:00}Z" ;;
esac
if [[ -n "${since}" && ! "${since}" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$ ]]; then
  echo "::error::FLUX_ORPHANS_SINCE '${FLUX_ORPHANS_SINCE}' is not a UTC timestamp."
  exit 2
fi

tmp_dir="$(mktemp -d)"
trap 'rm -rf "${tmp_dir}"' EXIT

# kubectl_cluster binds every read to the selected context without mutating resources.
kubectl_cluster() {
  "${kubectl_bin}" --context "${context}" --request-timeout="${request_timeout}" "$@"
}

# read_projected <file> <jq program> <kubectl arguments...>: no raw response
# reaches disk, even when kubectl emits valid JSON and then returns an error.
read_projected() {
  local output="$1" projection="$2"
  shift 2
  kubectl_cluster "$@" 2>"${tmp_dir}/error.log" |
    jq "${projection}" >"${output}" 2>"${tmp_dir}/projection-error.log" || {
    cat "${tmp_dir}/projection-error.log" >>"${tmp_dir}/error.log"
    return 1
  }
}

# The public job log gets the reason a read failed, without the endpoints and
# addresses kubectl puts in its errors.
print_error() {
  [[ -s "${tmp_dir}/error.log" ]] || return 0
  # Sanitize before truncating, and finish consuming stderr before head reads a
  # regular file. A large error must not abort UNKNOWN through pipefail/SIGPIPE.
  sed -E '/^Warning: /d; s#[a-z]+://[^ "]+#<url>#g; s/[0-9]{1,3}(\.[0-9]{1,3}){3}(:[0-9]+)?/<address>/g' \
    "${tmp_dir}/error.log" >"${tmp_dir}/safe-error.log"
  head -c 2000 "${tmp_dir}/safe-error.log"
  echo
}

# unknown records that incomplete evidence cannot establish the absence of residue.
unknown() {
  echo "::error::Could not tell whether Flux left objects outside every inventory: $1"
  print_error
  summary "- Flux orphaned objects: UNKNOWN — $1"
  exit 2
}

# discovery_partial <dir>: true when `kubectl api-resources` failed only because
# aggregated groups, which are not read, could not be discovered. kubectl still
# prints every other group's resources in that case. Its error names each failed
# group as `<group>/<version>: <reason>`.
discovery_partial() {
  local dir="$1" line failed group
  line="$(grep -F -m1 -- "${partial_discovery}" "${tmp_dir}/error.log")" || return 1
  failed="$(grep -oE ', [a-z0-9.-]+/v[0-9][a-z0-9]*: ' <<<", ${line#*"${partial_discovery}"}" |
    sed -E 's/^, //; s#/.*##' | sort -u)" || return 1
  [[ -n "${failed}" && -s "${dir}/resources.txt" ]] || return 1
  while IFS= read -r group; do
    grep -Fxq -- "${group}" "${dir}/aggregated.txt" || return 1
  done <<<"${failed}"
  echo "Discovery failed for aggregated groups that are not read anyway: $(paste -s -d, - <<<"${failed}" | sed 's/,/, /g')."
}

# source_resource <kind>: the resource that serves a Kustomization's sourceRef kind.
source_resource() {
  case "$1" in
    OCIRepository) echo ocirepositories.source.toolkit.fluxcd.io ;;
    GitRepository) echo gitrepositories.source.toolkit.fluxcd.io ;;
    Bucket) echo buckets.source.toolkit.fluxcd.io ;;
    ExternalArtifact) echo externalartifacts.source.toolkit.fluxcd.io ;;
    *) return 1 ;;
  esac
}

# Discovery includes Secrets. Each batch projects its response before any
# stdout reaches disk, including on an unsuccessful read.
read_object_batch() {
  local resources="$1" output="$2"
  # shellcheck disable=SC2016 # jq variables, passed explicitly below
  kubectl_cluster get "${resources}" --all-namespaces -l "${owner_label}" \
    --show-managed-fields -o json 2>"${output}.error" |
    jq -es --arg owner_label "${owner_label}" --arg owner_namespace_label "${owner_namespace_label}" \
      --arg prune_annotation "${prune_annotation}" --arg adopted_annotation "${adopted_annotation}" '
      if length != 1 or (.[0].items | type) != "array" then error("object response is not a single list") else
      {items: [.[0].items[] | .metadata as $m | {apiVersion, kind,
        metadata: {
          name: $m.name, namespace: $m.namespace, uid: $m.uid,
          creationTimestamp: $m.creationTimestamp, deletionTimestamp: $m.deletionTimestamp,
          hasOwner: (($m.ownerReferences // []) | length > 0),
          waitingForFinalizers: ((($m.finalizers // []) | length > 0)
            or (.apiVersion == "v1" and .kind == "Namespace" and ((.spec.finalizers // []) | length > 0))),
          labels: {($owner_label): $m.labels[$owner_label],
                   ($owner_namespace_label): $m.labels[$owner_namespace_label]},
          annotations: {($prune_annotation): $m.annotations[$prune_annotation],
                        ($adopted_annotation): $m.annotations[$adopted_annotation]},
          managedFields: [$m.managedFields[]? | {manager, operation, subresource, time}]
        }}]} end' >"${output}" 2>"${output}.projection-error"
}

# Join the complete object scan before reading any inventory. A successful
# response from one batch cannot stand in for a failed or incomplete batch.
read_objects() {
  local dir="$1" resources output index failed=false
  shift
  local -a outputs=() workers=()
  for resources in "$@"; do
    [[ -n "${resources}" ]] || continue
    output="${dir}/objects-${#outputs[@]}.json"
    read_object_batch "${resources}" "${output}" &
    workers+=("$!")
    outputs+=("${output}")
  done
  : >"${tmp_dir}/error.log"
  for index in "${!workers[@]}"; do
    if ! wait "${workers[index]}"; then
      output="${outputs[index]}"
      cat "${output}.error" "${output}.projection-error" >>"${tmp_dir}/error.log"
      failed=true
    fi
  done
  [[ "${failed}" == false ]] || return 1
  jq -s '{items: [.[].items[]]}' "${outputs[@]}" >"${dir}/objects.json" 2>"${tmp_dir}/error.log"
}

# read_state <dir>: the objects first, then the inventories, then their sources
# (see the header).
read_state() {
  local dir="$1" resource group kind sources='' batch=0
  local -a listed=('' '')
  mkdir -p "${dir}"
  # Discovery needs only the API group and whether an aggregated service exists.
  read_projected "${dir}/apiservices.json" '
    if (.items | type) != "array" then error("APIService response has no items array") else
    {items: [.items[] | {spec: {group: .spec.group,
      service: (if .spec.service != null then {} else null end)}}]} end' \
    get apiservices.apiregistration.k8s.io -o json || return 1
  jq -r '.items[] | select(.spec.service != null) | .spec.group' "${dir}/apiservices.json" \
    >"${dir}/aggregated.unsorted" 2>"${tmp_dir}/error.log" || return 1
  sort -u "${dir}/aggregated.unsorted" >"${dir}/aggregated.txt"
  if ! kubectl_cluster api-resources --verbs=list -o name \
    >"${dir}/resources.txt" 2>"${tmp_dir}/error.log"; then
    discovery_partial "${dir}" || return 1
  fi
  # `kubectl api-resources -o name` prints `<plural>.<group>`, or `<plural>` for
  # the core group. A plural never contains a dot.
  while IFS= read -r resource; do
    [[ -n "${resource}" ]] || continue
    group=''
    if [[ "${resource}" == *.* ]]; then
      group="${resource#*.}"
    fi
    if [[ -n "${group}" ]] && grep -Fxq -- "${group}" "${dir}/aggregated.txt"; then
      continue
    fi
    listed[batch]+="${listed[batch]:+,}${resource}"
    batch=$((1 - batch))
  done <"${dir}/resources.txt"
  if [[ -z "${listed[0]}" ]]; then
    echo "the API server listed no resource types" >"${tmp_dir}/error.log"
    return 1
  fi
  read_objects "${dir}" "${listed[@]}" || return 1
  # Separate inventory and source reads need no annotations, last-applied
  # documents, managed field payloads, unrelated spec fields or status messages.
  read_projected "${dir}/kustomizations.json" '
    if (.items | type) != "array" then error("Kustomization response has no items array") else
    {items: [.items[] | {kind,
      metadata: {name: .metadata.name, namespace: .metadata.namespace, generation: .metadata.generation},
      spec: {sourceRef: {kind: .spec.sourceRef.kind, name: .spec.sourceRef.name, namespace: .spec.sourceRef.namespace}},
      status: {observedGeneration: .status.observedGeneration, lastAppliedRevision: .status.lastAppliedRevision,
        lastAttemptedRevision: .status.lastAttemptedRevision,
        conditions: [.status.conditions[]? | select(.type == "Ready" or .type == "Reconciling") | {type, status, observedGeneration}],
        inventory: {entries: (if (.status.inventory.entries | type) == "array"
          then [.status.inventory.entries[] | {id}] else null end)}}}]} end' \
    get kustomizations.kustomize.toolkit.fluxcd.io --all-namespaces -o json || return 1
  # Only the source kinds the Kustomizations use. A kind this does not know is
  # left unread, so its Kustomizations read as not at their source's revision.
  jq -r '[.items[].spec.sourceRef.kind] | unique[]' "${dir}/kustomizations.json" \
    >"${dir}/source-kinds.txt" 2>"${tmp_dir}/error.log" || return 1
  while IFS= read -r kind; do
    if resource="$(source_resource "${kind}")"; then
      sources+="${sources:+,}${resource}"
    fi
  done <"${dir}/source-kinds.txt"
  if [[ -z "${sources}" ]]; then
    printf '{"items":[]}\n' >"${dir}/sources.json"
    return 0
  fi
  read_projected "${dir}/sources.json" '
    if (.items | type) != "array" then error("source response has no items array") else
    {items: [.items[] | {kind,
      metadata: {name: .metadata.name, namespace: .metadata.namespace, generation: .metadata.generation},
      status: {observedGeneration: .status.observedGeneration,
        conditions: [.status.conditions[]? | select(.type == "Ready") | {type, status, observedGeneration}],
        artifact: {revision: .status.artifact.revision}}}]} end' \
    get "${sources}" --all-namespaces -o json || return 1
}

# read_with_retry <dir>: a deploy that just finished can still be restarting an
# API server or an aggregated API, which fails discovery for a moment.
read_with_retry() {
  local attempt
  for ((attempt = 1; attempt <= read_attempts; attempt++)); do
    if read_state "$1"; then
      return 0
    fi
    if ((attempt < read_attempts)); then
      echo "Read ${attempt}/${read_attempts} failed; retrying in ${retry_seconds}s."
      sleep "${retry_seconds}"
    fi
  done
  return 1
}

# Writes one line per finding, then the counts the read examined:
#   <category> <uid> <inventory id> <object> claims=<ns/name> created=<time> prune=<annotation|-> [reason=<why>]
#   stale <ns/name> - Kustomization <ns/name> ready=<status> applied=<revision> source=<revision>
#   checked=<Flux-applied objects evaluated>
#   kustomizations=<Kustomizations read>
# <category> is `orphan` (fails the check), `pre-existing` (an orphan created and
# last written by Flux before $since) or `unjudged` (its Kustomization or source
# is not currently Ready or has no inventory). `stale` is a Kustomization not
# Ready at its source's revision whose
# inventory lists an object created or written by Flux since $since (any object
# without $since).
# shellcheck disable=SC2016 # jq program, not shell expansion
readonly evaluate_program='
  def rbac_kind: . as $k | ["Role", "ClusterRole", "RoleBinding", "ClusterRoleBinding"] | any(. == $k);
  def group_of: .apiVersion | if test("/") then split("/")[0] else "" end;
  def inventory_id:
    group_of as $g
    | (if $g == "rbac.authorization.k8s.io" and (.kind | rbac_kind)
       then .metadata.name | gsub(":"; "__")
       else .metadata.name end) as $name
    | "\(.metadata.namespace // "")_\($name)_\($g)_\(.kind)";
  def object_label:
    "\(.kind)\(group_of | if . == "" then "" else ".\(.)" end) \(.metadata.namespace // "" | if . == "" then "" else "\(.)/" end)\(.metadata.name)";
  def since_or_newer:
    if type == "string" and test("^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\\.[0-9]+)?Z$")
    then (sub("\\.[0-9]+Z$"; "Z") | fromdateiso8601) >= ($since | fromdateiso8601)
    else true end;
  def recent:
    $since == "" or (.metadata.creationTimestamp | since_or_newer)
    or any(.metadata.managedFields[]?;
      .manager == $manager and (.subresource // "") != "status" and (.time | since_or_newer));
  def current_ready:
    .metadata.generation as $generation
    | ($generation | type) == "number" and $generation >= 1
      # ExternalArtifact defines the observed generation on its Ready condition.
      # Native Flux sources and Kustomizations also report it on status itself.
      and (.kind == "ExternalArtifact" or .status.observedGeneration == $generation)
      and any(.status.conditions[]?;
        .type == "Ready" and .status == "True" and .observedGeneration == $generation);
  def source_revision($artifacts):
    $artifacts["\(.spec.sourceRef.kind)/\(.spec.sourceRef.namespace // .metadata.namespace)/\(.spec.sourceRef.name)"];
  def potentially_applying($source):
    any(.status.conditions[]?;
      (.type == "Reconciling" and .status == "True") or (.type == "Ready" and .status == "Unknown"))
    or ((.status.lastAttemptedRevision | type) == "string"
      and .status.lastAttemptedRevision != "" and .status.lastAttemptedRevision != $source);
  def entries: if (.status.inventory.entries | type) == "array" then [.status.inventory.entries[].id] else null end;
  ($kustomizations[0].items // []) as $ks
  | (reduce (($sources[0].items // [])[]) as $s ({};
      .["\($s.kind)/\($s.metadata.namespace)/\($s.metadata.name)"] =
        (if ($s | current_ready) and ($s.status.artifact.revision | type) == "string" and $s.status.artifact.revision != ""
         then $s.status.artifact.revision else null end))) as $artifacts
  | (reduce ($ks[] | entries // [] | .[]) as $id ({}; .[$id] = true)) as $inventory
  | (reduce $ks[] as $k ({};
      .["\($k.metadata.namespace)/\($k.metadata.name)"] = {
        ready: (($k | current_ready) and ($k | source_revision($artifacts)) != null
          and $k.status.lastAppliedRevision == ($k | source_revision($artifacts))),
        inventory: (($k | entries) != null)
      })) as $owners
  | [($objects[0].items // [])[]
     | select((.metadata.labels // {})[$owner_label] != null)
     | select(any(.metadata.managedFields[]?; .manager == $manager))] as $applied
  | (reduce ($applied[] | select(recent)) as $o ({}; .[$o | inventory_id] = true)) as $recent_ids
  | ($applied[]
     | select((.metadata.annotations // {})[$adopted_annotation] != "adopted")
     | inventory_id as $id
     | select($inventory[$id] | not)
     | "\(.metadata.labels[$owner_namespace_label] // "")/\(.metadata.labels[$owner_label])" as $claims
     | if .metadata.deletionTimestamp != null then
         select(.metadata.waitingForFinalizers and (.metadata.hasOwner | not))
         | select((.metadata.annotations // {})[$prune_annotation] != "disabled")
         | select($since == "" or (.metadata.deletionTimestamp | since_or_newer))
         | "terminating \(.metadata.uid) \($id) \(object_label) claims=\($claims) deletion-requested=\(.metadata.deletionTimestamp)"
       else
         $owners[$claims] as $owner
         | (if $owner == null then ""
            elif ($owner.inventory | not) then "reason=no-inventory"
            elif ($owner.ready | not) then "reason=not-ready"
            else "" end) as $inventory_unjudged
         | (if $inventory_unjudged != "" then $inventory_unjudged
            elif $since != "" and ($baseline_matches | not) then "reason=ambiguous-recovery-baseline"
            else "" end) as $unjudged
         | (if (recent | not) then "pre-existing"
            elif $unjudged != "" then "unjudged"
            else "orphan" end) as $category
         | "\($category) \(.metadata.uid) \($id) \(object_label) claims=\($claims) created=\(.metadata.creationTimestamp) prune=\((.metadata.annotations // {})[$prune_annotation] // "-")\(if $unjudged == "" or $category == "pre-existing" then "" else " \($unjudged)" end)"
       end),
    ($ks[]
     | "\(.metadata.namespace)/\(.metadata.name)" as $name
     | source_revision($artifacts) as $source
     | current_ready as $ready
     | potentially_applying($source) as $active
     | select($active or (($ready and $source != null and .status.lastAppliedRevision == $source) | not))
     | select($active or any((entries // [])[]; $recent_ids[.]) or $since == "")
     | "stale \($name) - Kustomization \($name) ready=\($ready) applied=\(.status.lastAppliedRevision // "none") source=\($source // "unread")\(if $active then " active=true attempted=\(.status.lastAttemptedRevision // "none")" else "" end)"),
    "checked=\($applied | length)",
    "kustomizations=\($ks | length)"
'

# evaluate <dir>: writes <dir>/findings.txt and sets `checked` and
# `kustomizations`; fails when the read examined nothing.
evaluate() {
  local dir="$1"
  jq -r -n \
    --arg owner_label "${owner_label}" \
    --arg owner_namespace_label "${owner_namespace_label}" \
    --arg prune_annotation "${prune_annotation}" \
    --arg adopted_annotation "${adopted_annotation}" \
    --arg manager "${flux_manager}" \
    --arg since "${since}" \
    --argjson baseline_matches "${baseline_matches}" \
    --slurpfile objects "${dir}/objects.json" \
    --slurpfile kustomizations "${dir}/kustomizations.json" \
    --slurpfile sources "${dir}/sources.json" \
    "${evaluate_program}" >"${dir}/result.txt" 2>"${tmp_dir}/error.log" || return 1
  checked="$(sed -n 's/^checked=//p' "${dir}/result.txt")"
  kustomizations="$(sed -n 's/^kustomizations=//p' "${dir}/result.txt")"
  # A read that saw no Kustomization or no Flux-applied object examined nothing,
  # so it can never report a clean cluster.
  if ! [[ "${checked}" =~ ^[0-9]+$ && "${kustomizations}" =~ ^[0-9]+$ ]] ||
    ((checked == 0 || kustomizations == 0)); then
    printf 'the read found %s Kustomization(s) and %s Flux-applied object(s)\n' \
      "${kustomizations:-no}" "${checked:-no}" >"${tmp_dir}/error.log"
    return 1
  fi
  grep -E '^(orphan|pre-existing|unjudged|stale) ' "${dir}/result.txt" >"${dir}/findings.txt" || true
  grep '^terminating ' "${dir}/result.txt" >"${dir}/terminating.txt" || true
}

# print_findings <file>: one indented line per finding, without the UID and ID.
print_findings() {
  local line object_kind object_name rest
  while IFS= read -r line; do
    read -r _ _ _ object_kind object_name rest <<<"${line}"
    printf '  %s %s (%s)\n' "${object_kind}" "${object_name}" "${rest}"
  done <"$1"
}

# summarise_findings <file>: the same, as Markdown list items in the step summary.
summarise_findings() {
  local line
  while IFS= read -r line; do
    summary "  - \`$(cut -d' ' -f4-5 <<<"${line}")\` ($(cut -d' ' -f6- <<<"${line}"))"
  done <"$1"
}

# skipped_groups discloses aggregated APIs excluded from the inventory comparison.
skipped_groups() {
  if [[ -s "$1/aggregated.txt" ]]; then
    paste -s -d, "$1/aggregated.txt" | sed 's/,/, /g'
  else
    echo none
  fi
}

# report_pre_existing <file>: older orphans, listed but not failed on.
report_pre_existing() {
  [[ -s "$1" ]] || return 0
  echo "::warning::$(wc -l <"$1" | tr -d ' ') object(s) outside every inventory predate ${since} in creation and Flux write times; they are not failed on here:"
  print_findings "$1"
  echo "If a retirement removed their manifests on purpose, delete them by hand once nothing depends on them (the rule \"Persistence retirement is always two-stage\"); the prune-protected-orphan-alert CronJob escalates them after its grace period (#3503)."
  summary "- Flux orphaned objects older than ${since}, not failed on:"
  summarise_findings "$1"
}

# scope separates newly attributable residue from objects predating the failed deploy.
scope() {
  if [[ -n "${since}" ]]; then
    printf 'Flux-applied objects created or written by Flux since %s' "${since}"
  else
    printf 'all Flux-applied objects'
  fi
}

# The check answers on its latest read, compared with the one before it. A
# finding that read shows and the one before it did not is neither confirmed nor cleared,
# so one more read is taken after the same settle interval, up to max_reads in
# total. Without that, a Kustomization that goes briefly not Ready during its
# own routine reconcile between two reads ended the heal red (#4551).
readonly max_reads=4
readonly read_ordinals=('' first second third fourth)

previous="${tmp_dir}/first"
read_with_retry "${previous}" || unknown "the cluster could not be read."
evaluate "${previous}" || unknown "the first read examined nothing."
grep -E '^(orphan|unjudged|stale) ' "${previous}/findings.txt" | cut -d' ' -f2-3 >"${tmp_dir}/earlier-keys.txt" || true
first_findings="$(wc -l <"${tmp_dir}/earlier-keys.txt" | tr -d ' ')"
echo "${first_findings} finding(s) on the first read; reading again in ${settle_seconds}s to rule out a reconcile in progress."

for ((read_number = 2; read_number <= max_reads; read_number++)); do
  sleep "${settle_seconds}"
  ordinal="${read_ordinals[read_number]}"
  current="${tmp_dir}/${ordinal}"
  read_with_retry "${current}" || unknown "the cluster could not be read a ${ordinal} time."
  evaluate "${current}" || unknown "the ${ordinal} read examined nothing."

  # A finding is confirmed when the same object (UID and inventory ID), or the
  # same Kustomization, has one in this read and the one before it; its category
  # is the one this read gives. A finding only this read has appeared in
  # between, so it is not confirmed.
  cut -d' ' -f2-3 "${previous}/findings.txt" | sort -u >"${tmp_dir}/previous-keys.txt"
  : >"${tmp_dir}/confirmed.txt"
  : >"${tmp_dir}/unconfirmed.txt"
  while IFS= read -r line; do
    if grep -Fxq -- "$(cut -d' ' -f2-3 <<<"${line}")" "${tmp_dir}/previous-keys.txt"; then
      printf '%s\n' "${line}" >>"${tmp_dir}/confirmed.txt"
    else
      printf '%s\n' "${line}" >>"${tmp_dir}/unconfirmed.txt"
    fi
  done <"${current}/findings.txt"
  grep '^orphan ' "${tmp_dir}/confirmed.txt" >"${tmp_dir}/orphans.txt" || true
  grep -E '^(unjudged|stale) ' "${tmp_dir}/confirmed.txt" >"${tmp_dir}/unjudged.txt" || true
  grep '^pre-existing ' "${current}/findings.txt" >"${tmp_dir}/pre-existing.txt" || true
  grep -Ev '^pre-existing ' "${tmp_dir}/unconfirmed.txt" >"${tmp_dir}/unconfirmed-new.txt" || true

  # Only an otherwise clean read is taken again: a confirmed finding already
  # decides the result, and the last permitted read has to answer.
  if [[ -s "${tmp_dir}/unconfirmed-new.txt" && ! -s "${tmp_dir}/orphans.txt" && ! -s "${tmp_dir}/unjudged.txt" ]] &&
    ((read_number < max_reads)); then
    echo "The ${ordinal} read found these and the one before it did not, so they are neither confirmed nor cleared; reading again in ${settle_seconds}s (read $((read_number + 1)) of at most ${max_reads}):"
    print_findings "${tmp_dir}/unconfirmed-new.txt"
    cut -d' ' -f2-3 "${tmp_dir}/unconfirmed-new.txt" >>"${tmp_dir}/earlier-keys.txt"
    previous="${current}"
    continue
  fi
  break
done

report_pre_existing "${tmp_dir}/pre-existing.txt"
if [[ -s "${current}/terminating.txt" ]]; then
  echo "::warning::$(wc -l <"${current}/terminating.txt" | tr -d ' ') terminating object(s) outside every inventory are still waiting for finalizers:"
  print_findings "${current}/terminating.txt"
  summary "- Flux objects outside every inventory waiting for finalizers on the last read:"
  summarise_findings "${current}/terminating.txt"
fi

if [[ -s "${tmp_dir}/orphans.txt" ]]; then
  count="$(wc -l <"${tmp_dir}/orphans.txt" | tr -d ' ')"
  echo "::error::${count} object(s) among $(scope) are in no Kustomization's inventory, so nothing will update or prune them:"
  print_findings "${tmp_dir}/orphans.txt"
  cat <<'EOF'
Flux drops an object from its inventory when a revision stops declaring it, and
deletes it unless it carries kustomize.toolkit.fluxcd.io/prune: disabled. These
were left by a revision that applied them and was then replaced, such as a
merge-group deploy that failed or was evicted (#3502). Delete each one, or
declare it in Git again so its Kustomization adopts it.
EOF
  summary "- Flux orphaned objects: **${count} found** among $(scope) — in no Kustomization inventory:"
  summarise_findings "${tmp_dir}/orphans.txt"
  if [[ -s "${tmp_dir}/unjudged.txt" ]]; then
    echo "These could not be judged:"
    print_findings "${tmp_dir}/unjudged.txt"
  fi
  exit 1
fi

if [[ -s "${tmp_dir}/unjudged.txt" ]]; then
  if grep -Fq 'reason=ambiguous-recovery-baseline' "${tmp_dir}/unjudged.txt"; then
    echo "Write times cannot attribute these objects to the failed candidate when the recovery checkout differs from its base, or either commit ID is missing or invalid:"
    print_findings "${tmp_dir}/unjudged.txt"
    : >"${tmp_dir}/error.log"
    unknown "the failed revision could not be distinguished from a newer or unknown recovery baseline."
  fi
  echo "These could not be judged. An object outside every inventory whose Kustomization is not Ready or has no inventory may simply not be recorded yet, and a Kustomization that is not Ready at its source's revision may still list what a replaced revision applied:"
  print_findings "${tmp_dir}/unjudged.txt"
  : >"${tmp_dir}/error.log"
  unknown "the inventories could not be trusted to judge every recent object."
fi

if [[ -s "${tmp_dir}/unconfirmed-new.txt" ]]; then
  echo "The ${ordinal} read found these and the one before it did not, so they are not confirmed and cannot establish a clean result:"
  print_findings "${tmp_dir}/unconfirmed-new.txt"
  : >"${tmp_dir}/error.log"
  unknown "the final read contains findings that have not settled."
fi
cleared="$(sort -u "${tmp_dir}/earlier-keys.txt" | wc -l | tr -d ' ')"
if ((read_number == 2)); then
  reads_phrase='both reads'
  cleared_phrase="the ${cleared} finding(s) on the first read had cleared by the second"
else
  reads_phrase="all ${read_number} reads"
  cleared_phrase="the ${cleared} finding(s) on earlier reads had cleared by the ${ordinal}"
fi
# A further read is only taken for a finding, so nothing cleared means two reads.
finding_label='Flux orphaned objects'
if [[ -s "${current}/terminating.txt" ]]; then
  finding_label='Non-terminating Flux orphaned objects'
  echo "✅ No non-terminating Flux orphan was confirmed among $(scope). See the finalizer warning above."
elif ((cleared == 0)); then
  echo "✅ No object is outside every inventory across both reads among $(scope) (${checked} Flux-applied objects, ${kustomizations} Kustomizations; aggregated API groups not read: $(skipped_groups "${current}"))."
else
  echo "✅ Nothing stayed outside every inventory across ${reads_phrase} among $(scope): ${cleared_phrase} (${checked} Flux-applied objects, ${kustomizations} Kustomizations; aggregated API groups not read: $(skipped_groups "${current}"))."
fi
summary "- ${finding_label}: none confirmed among $(scope) — ${checked} Flux-applied objects, ${kustomizations} Kustomizations (${cleared} cleared on re-read)."
exit 0
