#!/usr/bin/env bash
# Check pruning protection before a Flux handoff, then verify the new
# Flux owners and compare their UIDs after reconciliation.
set -euo pipefail

if [[ ($# != 2 && $# != 3) || ("$1" != before-publish && "$1" != after-reconcile) ]]; then
  printf 'Usage: %s <before-publish|after-reconcile> <snapshot-file> [agents|infrastructure-tenants|testkube]\n' "$0" >&2
  exit 2
fi

phase="$1"
snapshot="$2"
readonly testkube_id='testkube_testkube_helm.toolkit.fluxcd.io_HelmRelease'
readonly testkube_rollback_owner=infrastructure-operations
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "${work}"' EXIT
# A live object can omit the entire map when Flux clears its last annotation.
metadata='{{.metadata.uid}}|'
metadata+='{{with .metadata.labels}}{{index . "kustomize.toolkit.fluxcd.io/namespace"}}|{{index . "kustomize.toolkit.fluxcd.io/name"}}{{else}}<no value>|<no value>{{end}}|'
metadata+='{{with .metadata.annotations}}{{index . "kustomize.toolkit.fluxcd.io/prune"}}{{else}}<no value>{{end}}'

live_metadata() {
  kubectl --context admin@prod --request-timeout=10s "$@" -o "go-template=${metadata}"
}

read_object_metadata() {
  local version="$1" kind="$2" namespace="$3" name="$4" allow_missing="${5:-false}" resource metadata_read
  local -a args=("${name}")
  resource="$(printf '%s' "${kind}" | tr '[:upper:]' '[:lower:]')" || return 1
  if [[ "${namespace}" != "-" ]]; then
    args+=(--namespace "${namespace}")
  fi
  if [[ "${allow_missing}" == true ]]; then
    args+=(--ignore-not-found)
  fi
  if [[ "${version}" == */* ]]; then
    # Given only a dotted group, kubectl takes its first part for a version,
    # fails to find it, and downloads the whole API discovery again. Name the
    # version first. A change can introduce a version the cluster does not serve
    # yet, so a failed read is repeated with the group alone, which decides.
    if metadata_read="$(live_metadata get "${resource}.${version#*/}.${version%/*}" "${args[@]}" 2>/dev/null)"; then
      printf '%s' "${metadata_read}"
      return 0
    fi
    resource+=".${version%/*}"
  fi
  live_metadata get "${resource}" "${args[@]}"
}

wait_for_metadata_reads() {
  local pid status=0
  for pid in "$@"; do
    wait "${pid}" || status=1
  done
  return "${status}"
}

is_copied_sign_in() {
  [[ "${cohort}:$1:$2:$3:$4" == agents:v1:PersistentVolumeClaim:codex-engineer:sign-in-v2 ]]
}

may_be_new_object() {
  [[ "${phase}" == before-publish ]] || return 1
  [[ "${cohort}" == infrastructure-tenants ]] ||
    { [[ "${cohort}" == agents ]] && ! is_copied_sign_in "$@"; }
}

# read_metadata reads COUNT objects at once, starting at INDEX.
read_metadata() {
  local index="$1" count="$2" row version kind namespace name allow_missing
  local -a workers=()
  for row in "${objects[@]:index:count}"; do
    IFS=$'\t' read -r version kind namespace name _ <<<"${row}"
    allow_missing=false
    if may_be_new_object "${version}" "${kind}" "${namespace}" "${name}"; then
      allow_missing=true
    fi
    read_object_metadata "${version}" "${kind}" "${namespace}" "${name}" "${allow_missing}" >"${work}/metadata-${index}" &
    workers+=("$!")
    index=$((index + 1))
  done
  wait_for_metadata_reads "${workers[@]}"
}

capture_inventories() {
  local allow_apps_health_failure="$1" revision source_info verified_production_source
  source_info="$(kubectl --context admin@prod --request-timeout=10s -n flux-system \
    get ocirepositories.source.toolkit.fluxcd.io flux-system -o json |
    jq -er --argjson allow_apps_health_failure "${allow_apps_health_failure}" '
        .metadata.generation as $generation |
        select(any(.status.conditions[]; .type=="SourceVerified" and .status=="True" and
          (($allow_apps_health_failure|not) or ($generation != null and .observedGeneration == $generation)))) |
        (.status.artifact.revision | select(test("^latest@sha256:[0-9a-f]{64}$"))) as $revision |
        [$revision, (.spec.url == "oci://ghcr.io/devantler-tech/platform/manifests" and .spec.verify.provider == "cosign" and
          .status.observedGeneration == $generation and any(.status.conditions[]; .type == "Ready" and .status == "True" and
            .observedGeneration == $generation))] | @tsv')" || return 1
  IFS=$'\t' read -r revision verified_production_source <<<"${source_info}"
  kubectl --context admin@prod --request-timeout=10s -n flux-system \
    get kustomizations.kustomize.toolkit.fluxcd.io -o json |
    jq -e --arg revision "${revision}" --argjson allow_apps_health_failure "${allow_apps_health_failure}" \
      --argjson verified_production_source "${verified_production_source}" '
        def ready_inventory:
          .metadata.generation as $generation |
          .status.lastAppliedRevision == $revision and
          any(.status.conditions[]; .type == "Ready" and .status == "True" and
            (($allow_apps_health_failure|not) or ($generation != null and .observedGeneration == $generation)));
        # Flux records the inventory after apply and prune, before health checks.
        # The conditions observe the failed generation even when status keeps
        # the last successful generation. Every attempt at a revision, the
        # first or a retry, applies and records the inventory before it reports
        # a running health check for that revision, so that state is the same
        # evidence. While a retry is still applying, Healthy keeps the last
        # failure and Ready is Unknown, so neither form accepts it (#7347).
        def inventory_applied_during_health_check:
          .metadata.generation as $generation |
          $allow_apps_health_failure and $generation != null and
          .status.lastAttemptedRevision == $revision and
          ([.status.conditions[] | select(.observedGeneration == $generation)] as $current |
            ([$current[] | select(.status == "False" and .reason == "HealthCheckFailed") | .type] | sort) ==
              ["Healthy", "Ready"] or
            (([$current[] | select(.status == "Unknown" and .reason == "Progressing") | .type] | sort) ==
              ["Healthy", "Ready"] and
              any($current[]; .type == "Healthy" and (.message | type == "string" and
                startswith("Running health checks for revision \($revision) ")))));
        def apps_inventory_applied:
          .metadata.name == "apps" and inventory_applied_during_health_check;
        def production_stage:
          .metadata.namespace == "flux-system" and .metadata.deletionTimestamp == null and
          (.spec.suspend // false) == false and .metadata.generation != null and
          .spec.sourceRef.kind == "OCIRepository" and .spec.sourceRef.name == "flux-system" and
          (.spec.sourceRef.namespace // "flux-system") == "flux-system";
        def depends_on($name):
          any(.spec.dependsOn[]?; .name == $name and (.namespace // "flux-system") == "flux-system");
        def waiting_for($name):
          .metadata.generation as $generation |
          [.status.conditions[]? | select(.type == "Ready")] as $ready |
          depends_on($name) and ($ready | length) == 1 and
          ($ready[0] | .observedGeneration == $generation and .status == "False" and
            .reason == "DependencyNotReady" and
            (.message | type == "string" and test("(^|[^[:alnum:]-])flux-system/\($name)([^[:alnum:]-]|$)")));
        def new_inventory:
          (.status.lastAppliedRevision // "") == "" and (.status.lastAttemptedRevision // "") == "" and
          (.status.inventory.entries // []) == [];
        def attempted_prior($previous):
          .status.lastAppliedRevision == $previous and .status.lastAttemptedRevision == $previous;
        def prior_revision($previous):
          ($previous | type == "string" and test("^latest@sha256:[0-9a-f]{64}$")) and $previous != $revision;
        def observed_generation($bridges):
          .metadata.generation as $generation |
          .status.observedGeneration |
          . == $generation or (($bridges | length) > 0 and type == "number" and . > 0 and . < $generation);
        # A newly registered stage can report its current dependency condition
        # before it has an applied revision or inventory. Existing stages must
        # still show the same prior revision, with no attempt at the new one.
        def apps_wait_for_chain($root; $bridges; $previous):
          ([$root] + ($bridges | map(.metadata.name))) as $chain |
          all(range(0; $bridges | length); . as $index |
            $bridges[$index] | production_stage and waiting_for($chain[$index]) and
              (attempted_prior($previous) or new_inventory)) and
          production_stage and waiting_for($chain[-1]) and attempted_prior($previous);
        # A controller root can fail in its build, before it applies
        # anything; in a dry-run, after its earlier apply stages; or after
        # apply during health checks. In every case both dependent roots must
        # still report their common prior revision. This evidence is only for
        # an already unprotected object that still has its settled owner. The
        # caller reads these inventories only for objects that infrastructure
        # owns and requires that exactly infrastructure lists them, so the
        # inventory of the failed root counts only by not listing them,
        # whichever revision it describes (see below).
        def prior_inventories_after_controller_failure($bridges):
          (map(.status.lastAppliedRevision) | unique) as $previous |
          $allow_apps_health_failure and $verified_production_source and ($previous | length) == 1 and
          prior_revision($previous[0]) and
          all(.[];
            .metadata.generation as $generation |
            [.status.conditions[] | select(.type == "Ready")] as $ready_conditions |
            $ready_conditions[0] as $ready |
            production_stage and
            (if ($bridges | length) == 0 then true
            elif .metadata.name == "apps" then apps_wait_for_chain("infrastructure"; $bridges; $previous[0])
            elif .metadata.name == "infrastructure" then waiting_for("infrastructure-controllers")
            else true end) and
            ($ready_conditions | length) == 1 and
            $ready.observedGeneration == $generation and
            if .metadata.name == "infrastructure-controllers" then
              .status.lastAttemptedRevision == $revision and
              (($ready.status == "False" and ($ready.reason == "BuildFailed" or
                ($ready.reason == "ReconciliationFailed" and
                  ($ready.message | type == "string" and test("^[A-Za-z][A-Za-z0-9]*/[^[:space:]]+ dry-run failed:"))))) or
              (.status.observedGeneration == $generation and inventory_applied_during_health_check))
            else
              .status.lastAttemptedRevision == $previous[0] and $ready.status == "False" and
              $ready.reason == "DependencyNotReady"
            end);
        # Flux builds the manifests and substitutes their variables, then
        # applies them in stages: cluster definitions such as CRDs, Namespaces
        # and ClusterRoles, then class definitions, then any custom staged
        # kinds, then the rest, each dry-run first. It records the inventory
        # only after every stage applied. A build failure (BuildFailed) thus
        # applies nothing in the attempt that reports it, and a refused dry-run
        # records no inventory, though earlier stages can already be applied.
        # Neither proves the inventory still describes the prior revision: an
        # earlier attempt, at this revision or at one the source has since
        # moved past, can have applied and pruned and then failed its health
        # check. The inventory is still the one Flux diffs against next, and
        # the caller compares it with the live owner of each object whose
        # ownership it settles, so this holds either way. The controller
        # inventory can already be current while infrastructure and its apps
        # dependent still report their shared previous revision.
        def prior_inventories_after_infrastructure_dry_run($bridges):
          (map(select(.metadata.name != "infrastructure-controllers") | .status.lastAppliedRevision) | unique) as $previous |
          $allow_apps_health_failure and $verified_production_source and ($previous | length) == 1 and
          prior_revision($previous[0]) and
          all(.[];
            .metadata.generation as $generation |
            [.status.conditions[] | select(.type == "Ready")] as $ready_conditions |
            $ready_conditions[0] as $ready |
            production_stage and
            (.status.observedGeneration == $generation or
              (.metadata.name == "apps" and observed_generation($bridges))) and
            ($ready_conditions | length) == 1 and $ready.observedGeneration == $generation and
            if .metadata.name == "infrastructure-controllers" then
              ready_inventory and .status.lastAttemptedRevision == $revision
            elif .metadata.name == "infrastructure" then
              .status.lastAttemptedRevision == $revision and $ready.status == "False" and
              depends_on("infrastructure-controllers") and
              ($ready.reason == "BuildFailed" or ($ready.reason == "ReconciliationFailed" and
                ($ready.message | type == "string" and test("^[A-Za-z][A-Za-z0-9]*/[^[:space:]]+ dry-run failed:"))))
            else
              apps_wait_for_chain("infrastructure"; $bridges; $previous[0])
            end);
        # Infrastructure can apply and prune, then fail or retry its health
        # check. Its inventory then describes this revision. Apps waits for it
        # and has not attempted this revision, so its inventory still describes
        # the last revision both applied. As with the two prior-revision paths
        # above, if the infrastructure check passes before the source moves on,
        # apps applies this revision, whose apps objects are never read here;
        # a check that is still running makes that likelier.
        def prior_apps_after_infrastructure_health_check($bridges):
          (map(select(.metadata.name == "apps") | .status.lastAppliedRevision) | unique) as $previous |
          $allow_apps_health_failure and $verified_production_source and ($previous | length) == 1 and
          prior_revision($previous[0]) and
          all(.[];
            .metadata.generation as $generation |
            [.status.conditions[] | select(.type == "Ready")] as $ready_conditions |
            $ready_conditions[0] as $ready |
            production_stage and
            ($ready_conditions | length) == 1 and $ready.observedGeneration == $generation and
            if .metadata.name == "infrastructure-controllers" then
              .status.observedGeneration == $generation and ready_inventory and .status.lastAttemptedRevision == $revision
            elif .metadata.name == "infrastructure" then
              inventory_applied_during_health_check and .status.lastAppliedRevision == $previous[0] and
              depends_on("infrastructure-controllers")
            else
              observed_generation($bridges) and
              apps_wait_for_chain("infrastructure"; $bridges; $previous[0])
            end);
        def current_production_stage:
          production_stage and ready_inventory and .status.lastAttemptedRevision == $revision;
        def build_or_dry_run_failed:
          .metadata.generation as $generation |
          [.status.conditions[]? | select(.type == "Ready")] |
          length == 1 and (.[0] | .observedGeneration == $generation and .status == "False" and
            (.reason == "BuildFailed" or (.reason == "ReconciliationFailed" and
              (.message | type == "string" and test("^[A-Za-z][A-Za-z0-9]*/[^[:space:]]+ dry-run failed:")))));
        # A substage can itself fail while apps is still on the prior revision.
        # Prove the upstream stages are current and the downstream stages are
        # blocked by this failure before using the recorded inventories.
        def prior_apps_after_substage_failure($bridges):
          (map(select(.metadata.name == "apps")) | first) as $apps |
          $apps.status.lastAppliedRevision as $previous |
          (["infrastructure"] + ($bridges | map(.metadata.name))) as $chain |
          $allow_apps_health_failure and $verified_production_source and prior_revision($previous) and
          all(.[] | select(.metadata.name != "apps"); current_production_stage) and
          any(range(0; $bridges | length); . as $index |
            all($bridges[:$index][]; current_production_stage) and
            ($bridges[$index] | production_stage and depends_on($chain[$index]) and
              .status.lastAttemptedRevision == $revision and
              ((.status.lastAppliedRevision // "") == "" or .status.lastAppliedRevision == $previous) and
              (inventory_applied_during_health_check or build_or_dry_run_failed)) and
            ($apps | observed_generation($bridges) and
              apps_wait_for_chain($chain[$index + 1]; $bridges[$index + 1:]; $previous)));
        def valid_entries:
          type == "array" and all(.[]; .id | type == "string" and length > 0);
        .items |
        [.[] | select(.metadata.name as $name |
          ["apps", "infrastructure", "infrastructure-controllers"] | index($name))] as $roots |
        ([.[] | select(.metadata.name == "infrastructure-tenants")] +
          [.[] | select(.metadata.name == "infrastructure-stalwart" or .metadata.name == "infrastructure-services")]) as $bridges |
        $roots |
        if (map(.metadata.name) | sort) == ["apps", "infrastructure", "infrastructure-controllers"] and
          all(.[]; (.status.inventory.entries | valid_entries and length > 0)) and
          ($bridges | (map(.metadata.name) | . == [] or . == ["infrastructure-tenants"] or
              . == ["infrastructure-tenants", "infrastructure-stalwart"] or
              . == ["infrastructure-tenants", "infrastructure-services"]) and
            all(.[]; (.status.inventory.entries // [] | valid_entries))) and
          (all(.[]; ready_inventory or apps_inventory_applied) or prior_inventories_after_controller_failure($bridges) or
            prior_inventories_after_infrastructure_dry_run($bridges) or prior_apps_after_infrastructure_health_check($bridges) or
            prior_apps_after_substage_failure($bridges)) then
          (. + $bridges) | map({key:.metadata.name, value:[.status.inventory.entries[]?.id]}) | from_entries
        elif $verified_production_source and any($roots[];
          production_stage and .status.lastAppliedRevision == $revision and
          .status.lastAttemptedRevision == $revision and
          any(.status.conditions[]?; .type == "Ready" and .status == "Unknown" and .reason == "Progressing")) then
          "agent handoff requires current Flux inventories (reconciliation in progress)\n" | halt_error(75)
        else error("agent handoff requires current Flux inventories") end
      '
}

# A live NotFound alone cannot distinguish a new object from one that has
# disappeared. Use the complete inventories of the currently verified source.
inventory_owners() {
  local id="$1" allow_apps_health_failure="${2:-false}" inventories attempt status
  inventories="${work}/inventories-${allow_apps_health_failure}"
  if [[ ! -s "${inventories}" ]]; then
    for attempt in 1 2 3 4; do
      if capture_inventories "${allow_apps_health_failure}" >"${inventories}" 2>"${inventories}.error"; then
        break
      else
        status=$?
      fi
      # A periodic reconciliation briefly reports Ready=Unknown on the same
      # artifact. Re-read the source and inventories without using that snapshot.
      if [[ "${status}" != 75 || "${attempt}" == 4 ]]; then
        cat "${inventories}.error" >&2
        return 1
      fi
      sleep 2
    done
  fi
  jq -r --arg id "${id}" 'to_entries[] | select(.value | index($id)) | .key' "${inventories}"
}

# The guarded copy creates this claim before GitOps adopts it. Accept its
# recorded identity only on first adoption, then require normal Flux ownership
# and the same UID in the post-reconciliation check.
verify_first_codex_sign_in_adoption() {
  local uid="$1" pv
  kubectl --context admin@prod --request-timeout=10s get configmap longhorn-v2-codex-sign-in \
    --namespace longhorn-system -o json >"${work}/sign-in-journal" || return 1
  kubectl --context admin@prod --request-timeout=10s get persistentvolumeclaim sign-in-v2 \
    --namespace codex-engineer -o json >"${work}/sign-in-claim" || return 1
  pv="$(jq -er --arg uid "${uid}" --slurpfile claim "${work}/sign-in-claim" '
    . as $journal | (.data.record | fromjson) as $record | $claim[0] as $pvc |
    "storage.platform.devantler.tech/sign-in-copy-owner" as $owner |
    select($journal.metadata.deletionTimestamp==null and $record.Phase=="copy-verified-detached" and
      ($record.Run|test("^[1-9][0-9]{0,18}$")) and ($record.Source|test("^[0-9a-f]{40}$")) and
      $journal.metadata.annotations[$owner]==($record.Run+":"+$record.Source) and
      ($uid|test("^[0-9a-f-]{36}$")) and $record.Target.UID==$uid and
      $record.Target.Name=="sign-in-v2" and $record.Target.Namespace=="codex-engineer" and
      $record.PV.Name==("pvc-"+$uid) and $record.Volume.Name==$record.PV.Name and
      $pvc.metadata.uid==$uid and $pvc.metadata.deletionTimestamp==null and
      $pvc.metadata.labels["kustomize.toolkit.fluxcd.io/namespace"]==null and
      $pvc.metadata.labels["kustomize.toolkit.fluxcd.io/name"]==null and
      $pvc.metadata.labels["velero.io/exclude-from-backup"]=="true" and
      $pvc.metadata.annotations["kustomize.toolkit.fluxcd.io/prune"]=="disabled" and
      $pvc.metadata.annotations[$owner]==$journal.metadata.annotations[$owner] and
      $pvc.spec.volumeName==$record.PV.Name and $pvc.spec.storageClassName=="longhorn-v2" and
      $pvc.status.phase=="Bound" and $pvc.status.capacity.storage=="1Gi") | $record.PV.Name
  ' "${work}/sign-in-journal")" || return 1
  kubectl --context admin@prod --request-timeout=10s get persistentvolume "${pv}" -o json >"${work}/sign-in-pv" || return 1
  kubectl --context admin@prod --request-timeout=10s get volumes.longhorn.io "${pv}" \
    --namespace longhorn-system -o json >"${work}/sign-in-volume" || return 1
  jq -e --arg uid "${uid}" --arg pv "${pv}" --slurpfile bound "${work}/sign-in-pv" \
    --slurpfile volume "${work}/sign-in-volume" '
    (.data.record | fromjson) as $record | $bound[0] as $p | $volume[0] as $v |
    $p.metadata.name==$pv and $p.metadata.uid==$record.PV.UID and $p.metadata.deletionTimestamp==null and
    $p.status.phase=="Bound" and $p.spec.claimRef.uid==$uid and
    $p.spec.claimRef.namespace=="codex-engineer" and $p.spec.claimRef.name=="sign-in-v2" and
    $p.spec.persistentVolumeReclaimPolicy=="Retain" and $p.spec.csi.driver=="driver.longhorn.io" and
    $p.spec.csi.volumeHandle==$pv and $v.metadata.name==$pv and $v.metadata.uid==$record.Volume.UID and
    $v.metadata.deletionTimestamp==null and $v.spec.dataEngine=="v2" and $v.status.state=="detached" and
    ($v.status.currentNodeID//"")=="" and ($v.spec.nodeID//"")==""
  ' "${work}/sign-in-journal" >/dev/null
}

if [[ "${phase}" == after-reconcile && ! "${PLATFORM_MANIFEST_DIGEST:-}" =~ ^sha256:[0-9a-f]{64}$ ]]; then
  printf 'The published production manifest digest is required\n' >&2
  exit 2
fi

case "${3:-agents}" in
  agents) cohorts=(kagent-crds substrate-crds agents) ;;
  infrastructure-tenants) cohorts=(infrastructure-tenants openbao-provider-credentials) ;;
  testkube) cohorts=(testkube) ;;
  *)
    printf "Unknown Flux handoff group\n" >&2
    exit 2
    ;;
esac

for cohort in "${cohorts[@]}"; do
  rollback_owner=''
  case "${cohort}" in
    kagent-crds)
      source=k8s/bases/infrastructure/controllers/kagent
      stage=infrastructure-controllers
      previous_owner=infrastructure
      ;;
    substrate-crds)
      source=k8s/bases/infrastructure/controllers/substrate
      stage=infrastructure-controllers
      previous_owner=infrastructure
      ;;
    agents)
      source=k8s/providers/hetzner/infrastructure/agents
      stage=infrastructure
      previous_owner=apps
      ;;
    infrastructure-tenants)
      source=k8s/providers/hetzner/infrastructure/tenants
      stage=infrastructure-tenants
      previous_owner=apps
      ;;
    openbao-provider-credentials)
      source=k8s/bases/infrastructure/openbao/provider-credentials
      stage=infrastructure
      previous_owner=infrastructure-tenants
      ;;
    testkube)
      source=k8s/providers/hetzner/infrastructure/testkube/runtime
      stage=infrastructure-services
      previous_owner=apps
      # The deploy action verifies this checkout against signed main before
      # supplying the recovery source to the handoff checks.
      if [[ "${RECOVERY_SOURCE_SHA:-}" =~ ^[0-9a-f]{40}$ ]]; then
        rollback_owner="${testkube_rollback_owner}"
      fi
      ;;
  esac
  if [[ "${phase}" == after-reconcile && "${cohort}" != substrate-crds ]]; then
    kubectl --context admin@prod -n flux-system wait "kustomization/${stage}" \
      --for="jsonpath={.status.lastAppliedRevision}=latest@${PLATFORM_MANIFEST_DIGEST}" --timeout=5m
    kubectl --context admin@prod -n flux-system wait "kustomization/${stage}" --for=condition=Ready --timeout=5m
  fi
  : >"${work}/handoff-inventories"
  if [[ "${phase}" == after-reconcile && ("${cohort}" == infrastructure-tenants ||
    "${cohort}" == openbao-provider-credentials || "${cohort}" == testkube) ]]; then
    # A new owner label can appear before the old Kustomization drops its entry.
    # Read both settled inventories for this revision alongside other possible owners.
    revision="latest@${PLATFORM_MANIFEST_DIGEST}"
    kubectl --context admin@prod -n flux-system wait "kustomization/${previous_owner}" \
      --for="jsonpath={.status.lastAppliedRevision}=${revision}" --timeout=5m
    kubectl --context admin@prod -n flux-system wait "kustomization/${previous_owner}" --for=condition=Ready --timeout=5m
    # A retried recovery can already see the restored owner label, so every
    # signed recovery needs proof from Operations, whatever the snapshot shows.
    if [[ -z "${rollback_owner}" && "${cohort}" == testkube && -s "${snapshot}" ]] &&
      awk -F '\t' -v owner="${testkube_rollback_owner}" '
        $1 ~ /^helm\.toolkit\.fluxcd\.io\// && $2 == "HelmRelease" && $3 == "testkube/testkube" && $5 == owner {found=1}
        END {exit !found}
      ' "${snapshot}"; then
      printf 'The Testkube rollback requires a verified recovery source\n' >&2
      exit 1
    fi
    if [[ -n "${rollback_owner}" ]]; then
      # Operations can still be assessing its independent health checks.
      # Attempting the restored revision proves that its earlier apply has ended,
      # and the inventory then shows whether it still holds Testkube.
      deadline=$((SECONDS + 1200))
      until kubectl --context admin@prod --request-timeout=10s -n flux-system get "kustomization/${rollback_owner}" -o json |
        jq -e --arg owner "${rollback_owner}" --arg id "${testkube_id}" --arg revision "${revision}" '
          .metadata.name == $owner and .metadata.deletionTimestamp == null and
          .status.lastAttemptedRevision == $revision and
          (.status.inventory.entries | type == "array") and all(.status.inventory.entries[]; .id != $id)
        ' >/dev/null; do
        if ((SECONDS >= deadline)); then
          printf 'Infrastructure operations did not relinquish Testkube on rollback\n' >&2
          exit 1
        fi
        sleep 5
      done
    fi
    kubectl --context admin@prod --request-timeout=10s -n flux-system get kustomizations.kustomize.toolkit.fluxcd.io -o json |
      jq -er --arg revision "${revision}" --arg stage "${stage}" --arg previous "${previous_owner}" '
        def settled($name):
          [.items[] | select(.metadata.name == $name)] |
          length == 1 and all(.[];
            .metadata.generation as $generation |
            $generation != null and .metadata.deletionTimestamp == null and
            .status.observedGeneration == $generation and .status.lastAppliedRevision == $revision and
            any(.status.conditions[]; .type == "Ready" and .status == "True" and .observedGeneration == $generation) and
            (.status.inventory.entries | type == "array"));
        if settled($stage) and settled($previous) then
          .items[] | .metadata.name as $owner | .status.inventory.entries[]? | [$owner, .id] | @tsv
        else error("the handoff inventories have not reconciled the deployed revision") end
      ' >"${work}/handoff-inventories"
  fi
  kubectl kustomize "${root}/${source}" |
    yq -N -r '[.apiVersion, .kind, (.metadata.namespace // "-"), .metadata.name,
      (.metadata.annotations."kustomize.toolkit.fluxcd.io/prune" // "-")] | @tsv' >"${work}/objects"
  [[ -s "${work}/objects" ]] || {
    printf 'The %s bundle rendered no objects\n' "${cohort}" >&2
    exit 1
  }

  objects=()
  while IFS= read -r row; do
    objects+=("${row}")
  done <"${work}/objects"
  if [[ "${phase}" == after-reconcile ]]; then
    # These reads all finish before the first check, so they can overlap more.
    for ((index = 0; index < ${#objects[@]}; index += 8)); do
      read_metadata "${index}" 8
    done
  fi
  for index in "${!objects[@]}"; do
    if [[ "${phase}" == before-publish ]] && ((index % 2 == 0)); then
      # Finish checking this pair before reading the next. Any inventory
      # checks and live re-reads follow the first read of the same object.
      read_metadata "${index}" 2
    fi
    IFS=$'\t' read -r version kind namespace name desired_protection <<<"${objects[index]}"
    case "${cohort}" in
      kagent-crds | substrate-crds)
        # The controllers aggregate supplies this annotation to both CRD bundles.
        desired_protection=disabled
        ;;
      infrastructure-tenants | openbao-provider-credentials | testkube)
        if [[ "${desired_protection}" != disabled ]]; then
          printf 'Missing rendered pruning protection for %s %s/%s\n' "${kind}" "${namespace}" "${name}" >&2
          exit 1
        fi
        ;;
    esac
    group=''
    if [[ "${version}" == */* ]]; then
      group="${version%/*}"
    fi
    inventory_id="${namespace/#-/}_${name}_${group}_${kind}"
    copied_sign_in=false
    if is_copied_sign_in "${version}" "${kind}" "${namespace}" "${name}"; then
      copied_sign_in=true
    fi
    # A newly registered tenant renders objects that no cluster holds yet.
    # A missing object still fails below when any Flux inventory records it.
    may_be_new=false
    if may_be_new_object "${version}" "${kind}" "${namespace}" "${name}"; then
      may_be_new=true
    fi
    result="$(<"${work}/metadata-${index}")"
    if [[ -z "${result}" && "${phase}" == before-publish && "${may_be_new}" == true ]]; then
      owners="$(inventory_owners "${inventory_id}")"
      if [[ -n "${owners}" ]]; then
        printf 'Missing inventoried object %s %s/%s\n' "${kind}" "${namespace}" "${name}" >&2
        exit 1
      fi
      # Flux saves the conditions of a running health check before the inventory it
      # applied, so an inventory read between those writes is the previous one.
      # The apply came first, so a live read after the inventory read shows it.
      reread="$(read_object_metadata "${version}" "${kind}" "${namespace}" "${name}" "${may_be_new}")"
      if [[ -n "${reread}" ]]; then
        printf 'Object %s %s/%s appeared while its owner was verified\n' "${kind}" "${namespace}" "${name}" >&2
        exit 1
      fi
      printf '%s\t%s\t%s\tnew\n' "${version}" "${kind}" "${namespace}/${name}" >>"${work}/uids"
      continue
    fi
    IFS='|' read -r uid owner_namespace owner protection <<<"${result}"
    if [[ "${protection}" == '<no value>' ]]; then protection=-; fi
    if [[ -z "${uid}" || "${uid}" == '<no value>' ]]; then
      printf 'Missing live identity for %s %s/%s\n' "${kind}" "${namespace}" "${name}" >&2
      exit 1
    fi
    permitted_previous="${previous_owner}"
    if [[ -n "${rollback_owner}" && "${inventory_id}" == "${testkube_id}" && "${owner}" == "${rollback_owner}" ]]; then
      permitted_previous="${rollback_owner}"
    fi
    if [[ "${phase}" == before-publish && "${copied_sign_in}" == true &&
      "${owner_namespace}" == '<no value>' && "${owner}" == '<no value>' ]]; then
      if ! verify_first_codex_sign_in_adoption "${uid}"; then
        printf 'The copied Codex sign-in claim does not match the verified adoption record\n' >&2
        exit 1
      fi
    elif [[ "${owner_namespace}" != flux-system ||
      ("${owner}" != "${stage}" && ("${phase}" != before-publish ||
      "${owner}" != "${permitted_previous}")) ]]; then
      printf 'Unexpected Flux owner for %s %s/%s during %s\n' "${kind}" "${namespace}" "${name}" "${phase}" >&2
      exit 1
    fi
    if [[ "${phase}" == before-publish && "${desired_protection}" == - ]]; then
      allow_apps_health_failure=false
      if [[ "${protection}" == - && "${owner}" == "${stage}" ]]; then
        allow_apps_health_failure=true
      fi
      owners="$(inventory_owners "${inventory_id}" "${allow_apps_health_failure}")"
      # As above: an object a layer applied after the first live read must not
      # pass on an inventory read before that layer saved its new inventory.
      reread="$(read_object_metadata "${version}" "${kind}" "${namespace}" "${name}" "${may_be_new}")"
      if [[ "${reread}" != "${result}" ]]; then
        printf 'The Flux owner changed while it was verified for %s %s/%s\n' "${kind}" "${namespace}" "${name}" >&2
        exit 1
      fi
      if [[ "${owners}" != "${stage}" || "${owner}" != "${stage}" ||
        ("${protection}" != disabled && "${protection}" != -) ]]; then
        printf 'The Flux owner has not settled for %s %s/%s\n' "${kind}" "${namespace}" "${name}" >&2
        exit 1
      fi
    elif [[ "${protection}" != "${desired_protection}" ]]; then
      printf 'Missing verified pruning protection for %s %s/%s\n' "${kind}" "${namespace}" "${name}" >&2
      exit 1
    fi
    if [[ -s "${work}/handoff-inventories" ]]; then
      owners="$(awk -F '\t' -v id="${inventory_id}" '$2 == id {print $1}' "${work}/handoff-inventories")"
      if [[ "${owners}" != "${stage}" ]]; then
        printf 'The Flux inventory owner is not exclusive for %s %s/%s\n' "${kind}" "${namespace}" "${name}" >&2
        exit 1
      fi
    fi
    printf '%s\t%s\t%s\t%s\t%s\n' "${version}" "${kind}" "${namespace}/${name}" "${uid}" "${owner}" >>"${work}/uids"
  done
done

sort -o "${work}/uids" "${work}/uids"
if [[ "${phase}" == before-publish ]]; then
  cp "${work}/uids" "${snapshot}"
elif [[ ! -s "${snapshot}" ]] || ! awk -F '\t' '
    { key = $1 FS $2 FS $3 }
    FNR == NR { before[key] = $4; next }
    {
      if (!(key in before) || (before[key] != "new" && before[key] != $4)) invalid = 1
      delete before[key]
    }
    END {
      for (key in before) invalid = 1
      exit invalid
    }
  ' "${snapshot}" "${work}/uids"; then
  printf 'A resource UID changed during the handoff\n' >&2
  exit 1
fi
printf 'Flux handoff %s passed for %s objects.\n' "${phase}" "$(wc -l <"${work}/uids" | tr -d '[:space:]')"
