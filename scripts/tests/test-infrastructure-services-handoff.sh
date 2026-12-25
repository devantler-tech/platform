#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/../.."
scratch=$(mktemp -d)
trap 'rm -rf -- "$scratch"' EXIT

yq -N -o=json '.runs.steps' .github/actions/deploy-prod/action.yml |
  jq -e '
    def run_index($prefix):
      [to_entries[] | select((.value.run // "") | startswith($prefix)) | .key] |
      select(length == 1) | .[0];
    run_index("bash scripts/check-platform-operations.sh before-publish ") as $capture |
    run_index("bash scripts/check-platform-operations.sh after-reconcile ") as $handoff |
    run_index("bash scripts/check-platform-operations.sh wait") as $operations |
    [to_entries[] | select(.value.id == "publish_platform_manifest") | .key] as $publish |
    (.[] | select(.id == "verify_flux_handoff_protection") | .env) as $parallel |
    ($publish | length) == 1 and $capture < $publish[0] and $publish[0] < $handoff and $handoff < $operations and
    $parallel.VERIFY_TESTKUBE_HANDOFF == "false" and
    $parallel.VERIFY_AGENT_HANDOFF == "false" and
    $parallel.VERIFY_TENANT_HANDOFF == "false"
  ' >/dev/null

# The deployment refuses a moved resource without prune protection. Find one here,
# because a new kind needs its own entry in the flux-ownership-handoff component.
unprotected=$(for bundle in apps/stalwart infrastructure/operations/agent-schedules \
  infrastructure/operations/alert-publisher-heartbeat; do
  kubectl kustomize "k8s/providers/hetzner/$bundle"
  printf '%s\n' '---'
done | yq -N 'select(. != null and .metadata.annotations["kustomize.toolkit.fluxcd.io/prune"] != "disabled") |
  .kind + "/" + .metadata.name')
if [[ -n "$unprotected" ]]; then
  printf 'FAIL: moved resources without prune protection:\n%s\n' "$unprotected" >&2
  exit 1
fi

export SERVICES_FIXTURE="$scratch"
export SERVICES_KUBECTL
SERVICES_KUBECTL=$(command -v kubectl)
export MAIL_ID=private-mail_email-data-encrypted-1x__PersistentVolumeClaim
export HEARTBEAT_ID=healthchecks_alert-publisher-heartbeat_batch_CronJob
export MAIL_UID=aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee
export HEARTBEAT_UID=11111111-2222-3333-4444-555555555555

kubectl kustomize k8s/providers/hetzner/apps >"$scratch/apps.yaml"
kubectl kustomize k8s/providers/hetzner/infrastructure/operations >"$scratch/operations.yaml"
yq -N -o=json 'select(.kind == "PersistentVolumeClaim" and .metadata.name == "email-data-encrypted-1x")' \
  "$scratch/apps.yaml" >"$scratch/mail.json"
yq -N -o=json 'select(.kind == "CronJob" and .metadata.name == "alert-publisher-heartbeat")' \
  "$scratch/operations.yaml" >"$scratch/heartbeat.json"

mkdir "$scratch/bin"
cat >"$scratch/bin/services-kubectl" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
[[ "$1 $2 $3" == '--context fixture@services --request-timeout=15s' ]]
shift 3

case "$*" in
  'kustomize '*/apps)
    if [[ "$SERVICES_CASE" == prune-destination ]]; then
      yq 'del(select(.kind == "PersistentVolumeClaim" and .metadata.name == "email-data-encrypted-1x") |
        .metadata.annotations["kustomize.toolkit.fluxcd.io/prune"])' "$SERVICES_FIXTURE/apps.yaml"
    else
      cat "$SERVICES_FIXTURE/apps.yaml"
    fi
    ;;
  'kustomize '*/infrastructure/operations)
    cat "$SERVICES_FIXTURE/operations.yaml"
    if [[ "$SERVICES_CASE" == duplicate-destination ]]; then
      printf '%s\n' '---'
      cat "$SERVICES_FIXTURE/mail.json"
    fi
    ;;
  '-n flux-system get kustomization infrastructure-services --ignore-not-found -o json')
    case "$SERVICES_CASE" in
      absent) exit 0 ;;
      unreadable) exit 91 ;;
      prune-source) policy=Delete ;;
      *) policy=Orphan ;;
    esac
    jq -n --arg policy "$policy" '{spec:{deletionPolicy:$policy},
      status:{inventory:{entries:[{id:env.MAIL_ID,v:"v1"},{id:env.HEARTBEAT_ID,v:"v1"}]}}}'
    ;;
  '-n flux-system wait --for=delete kustomization/infrastructure-services --timeout=10m')
    [[ "$SERVICES_CASE" != legacy-retained ]] || exit 93
    ;;
  '-n flux-system get kustomizations -o json')
    jq -n '
      def layer($name; $ids): {metadata:{name:$name},status:{inventory:{entries:[$ids[] | {id:.,v:"v1"}]}}};
      {items:[layer("apps";[env.MAIL_ID]),
        layer("infrastructure-operations"; (if env.SERVICES_CASE=="missing-inventory" then [] else [env.HEARTBEAT_ID] end))]} |
      if env.SERVICES_CASE=="duplicate-inventory" then .items += [layer("infrastructure";[env.MAIL_ID])] else . end'
    ;;
  'get persistentvolumeclaim email-data-encrypted-1x -n private-mail -o go-template='*)
    object=mail uid=$MAIL_UID owner=apps
    ;;
  'get cronjob.batch alert-publisher-heartbeat -n healthchecks -o go-template='*)
    object=heartbeat uid=$HEARTBEAT_UID owner=infrastructure-operations
    ;;
  *) exit 92 ;;
esac
[[ -n ${object:-} ]] || exit 0

if [[ "$SERVICES_PHASE" == before-publish ]]; then owner=infrastructure-services; fi
jq --arg uid "$uid" --arg owner "$owner" '
  .metadata.uid = $uid |
  .metadata.labels["kustomize.toolkit.fluxcd.io/name"] = $owner |
  .metadata.labels["kustomize.toolkit.fluxcd.io/namespace"] = "flux-system" |
  if env.SERVICES_CASE=="uid-replaced" then .metadata.uid="55555555-4444-3333-2222-111111111111"
  elif env.SERVICES_CASE=="prune-enabled" then del(.metadata.annotations["kustomize.toolkit.fluxcd.io/prune"])
  else . end
' "$SERVICES_FIXTURE/$object.json" |
  "$SERVICES_KUBECTL" patch --local --type=merge -p '{}' -f - -o "${@: -1}"
STUB

# Fail immediately if the guard has to wait on an invalid inventory.
printf '#!/usr/bin/env bash\nexit 90\n' >"$scratch/bin/sleep"
chmod +x "$scratch/bin/services-kubectl" "$scratch/bin/sleep"
export KUBECTL="$scratch/bin/services-kubectl" PLATFORM_CONTEXT=fixture@services
export PATH="$scratch/bin:$PATH"

snapshot="$scratch/snapshot"
check() {
  SERVICES_PHASE="$1" SERVICES_CASE="$2" bash scripts/check-platform-operations.sh "$1" "$snapshot"
}

reject() {
  local result=0 evidence="${4:-}"
  check "$1" "$2" >"$scratch/verdict" 2>&1 || result=$?
  if [[ "$result" -ne "$3" ]] || [[ -n "$evidence" && $(<"$scratch/verdict") != *"$evidence"* ]]; then
    printf 'Unexpected result for %s %s (exit %s)\n' "$1" "$2" "$result" >&2
    cat "$scratch/verdict" >&2
    exit 1
  fi
}

check before-publish valid
printf '%s\n' "apps|$MAIL_ID|$MAIL_UID" "infrastructure-operations|$HEARTBEAT_ID|$HEARTBEAT_UID" >"$scratch/expected"
cmp "$scratch/expected" "$snapshot"
check after-reconcile valid

reject after-reconcile legacy-retained 93
reject after-reconcile uid-replaced 1 'The ownership handoff did not preserve'
reject after-reconcile prune-enabled 1 'The ownership handoff did not preserve'
for scenario in missing-inventory duplicate-inventory; do
  reject after-reconcile "$scenario" 90
done

reject before-publish prune-source 1 'does not preserve its resources'
reject before-publish unreadable 91
for scenario in prune-destination duplicate-destination; do
  reject before-publish "$scenario" 5 'must have exactly one prune-protected destination'
done
check before-publish absent
[[ -f "$snapshot" && ! -s "$snapshot" ]]
check after-reconcile absent
printf 'PASS: retiring services retain their UIDs and one prune-protected Flux owner\n'
