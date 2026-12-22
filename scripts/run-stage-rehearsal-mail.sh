#!/usr/bin/env bash
set +x
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."
# shellcheck source=scripts/stage-rehearsal-workflow.shlib
source scripts/stage-rehearsal-workflow.shlib
if [[ $# != 2 || ! $2 =~ ^(seed|restore|verify-upgrade|verify-fresh)$ ]] || ! require_stage_rehearsal_workflow; then
  echo 'The Stalwart rehearsal requires the protected Stage workflow.' >&2
  exit 1
fi

umask 077
work=$(cd -- "$1" && pwd -P)
phase=$2
custody="/dev/shm/platform-stage-fixture-$GITHUB_RUN_ID-$GITHUB_RUN_ATTEMPT"
cluster_phase=upgrade
if [[ $phase == restore || $phase == verify-fresh ]]; then cluster_phase=fresh; fi
identity=$(bash scripts/verify-stage-rehearsal-cluster.sh "$work" "$cluster_phase")
unset HCLOUD_TOKEN
if ! jq -e --argjson actual "$identity" '. == $actual' "$work/cluster.json" >/dev/null ||
  [[ ! -d $custody || -L $custody ]]; then
  echo 'The Stalwart rehearsal has no verified Stage cluster or fixture storage.' >&2
  exit 1
fi

cluster_name=$(jq -er '.name' <<<"$identity")
namespace=private-mail backup="stage-mail-$GITHUB_RUN_ID" claim=email-data-encrypted-1x
marker="Synthetic Stage recovery marker $GITHUB_RUN_ID"
message_id="stage-$GITHUB_RUN_ID@stage-recovery.example.com"
kube=(kubectl --kubeconfig "$work/kubeconfig.yaml" --context "admin@$cluster_name")

forward_pid=
cleanup_forward() {
  if [[ -n $forward_pid ]]; then
    kill "$forward_pid" 2>/dev/null || true
    wait "$forward_pid" 2>/dev/null || true
  fi
  rm -f -- "$work/mail-curl.conf"
}
trap cleanup_forward EXIT

start_forward() {
  "${kube[@]}" -n "$namespace" port-forward --address 127.0.0.1 pod/private-mail-0 :8080 >"$work/mail-forward.log" 2>&1 &
  forward_pid=$!
  local port
  for _ in {1..20}; do
    kill -0 "$forward_pid" 2>/dev/null || break
    port=$(awk '/^Forwarding from 127[.]0[.]0[.]1:[0-9]+ -> 8080$/ { sub(/^.*:/, "", $3); print $3 }' "$work/mail-forward.log")
    if [[ $port =~ ^[0-9]{1,5}$ ]]; then
      jmap="http://127.0.0.1:$port/jmap"
      printf 'user = "%s"\n' "$(<"$custody/mail-admin")" >"$work/mail-curl.conf"
      return
    fi
    sleep 1
  done
  echo 'Could not connect to the isolated Stalwart recovery listener.' >&2
  return 1
}

jmap_request() {
  curl --disable --config "$work/mail-curl.conf" --noproxy '*' --fail --silent --show-error \
    --max-time 10 --json @- "$jmap"
}

mail_call() {
  local method="$1" arguments="$2"
  jq -cn --arg method "$method" --arg account "$account" --argjson args "$arguments" '
      {using:["urn:ietf:params:jmap:core","urn:ietf:params:jmap:mail"],
       methodCalls:[[$method, ($args+{accountId:$account}),"fixture"]]}' |
    jmap_request |
    jq -ec --arg method "$method" '.methodResponses | select(length==1 and .[0][0]==$method and .[0][2]=="fixture") | .[0][1]'
}

if [[ $phase == seed || $phase == restore ]]; then
  if [[ $phase == seed ]]; then
    {
      printf 'bootstrap:'
      openssl rand -hex 32 | tr -d '\n'
    } >"$custody/mail-admin"
  fi
  [[ -s $custody/mail-admin && ! -L $custody/mail-admin ]]
  jq -n --rawfile credential "$custody/mail-admin" '{
    apiVersion: "v1", kind: "Secret", metadata: {name: "stage-mail-admin", namespace: "private-mail"},
    data: {credential: ($credential | @base64)}
  }' | "${kube[@]}" apply --server-side --field-manager=stage-rehearsal -f - >/dev/null
  bash scripts/render-stage-rehearsal-mail.sh "$phase" >"$work/mail-fixture.yaml"
  "${kube[@]}" apply --server-side --field-manager=stage-rehearsal -f "$work/mail-fixture.yaml" >/dev/null
fi

if [[ $phase == restore ]]; then
  "${kube[@]}" -n "$namespace" wait --for='jsonpath={.metadata.annotations.volume\.kubernetes\.io/selected-node}' "pvc/$claim" --timeout=5m
  claim_uid=$("${kube[@]}" -n "$namespace" get "pvc/$claim" -o json |
    jq -er --arg name "$backup" '
      select(.status.phase == "Pending" and (.spec.volumeName // "") == "" and
        .spec.selector.matchLabels == {"velero.io/dynamic-pv-restore": $name}) | .metadata.uid
    ')
  "${kube[@]}" -n velero wait --for=create "backup/$backup" --timeout=5m
  "${kube[@]}" -n velero get "backup/$backup" -o json >"$work/mail-backup.json"
  jq -e --arg completed "$(<"$custody/mail-backup-completed")" '
    .status.phase == "Completed" and .spec.storageLocation == "default" and
    .spec.includedNamespaces == ["private-mail"] and .status.completionTimestamp == $completed
  ' "$work/mail-backup.json" >/dev/null
  backup_uid=$(jq -er '.metadata.uid' "$work/mail-backup.json")
  snapshot=
  for _ in {1..18}; do
    if snapshot=$("${kube[@]}" -n velero get podvolumebackups.velero.io -l "velero.io/backup-uid=$backup_uid" -o json |
      jq -er --arg name "$backup" --arg claim "$claim_uid" --slurpfile backup "$work/mail-backup.json" \
        -f scripts/select-stalwart-rebuild-snapshot.jq); then break; fi
    sleep 5
  done
  [[ $snapshot == "$(<"$custody/mail-snapshot-id")" ]]
  download_uid=$(bash scripts/render-stage-rehearsal-mail-transfer.sh download "$snapshot" |
    "${kube[@]}" create -f - -o jsonpath='{.metadata.uid}')
  [[ -n $download_uid ]]
  "${kube[@]}" -n velero wait --for=jsonpath='{.status.phase}'=Completed "datadownload/$backup" --timeout=10m
  "${kube[@]}" -n velero get "datadownload/$backup" -o json |
    jq -e --arg uid "$download_uid" --arg snapshot "$snapshot" --arg claim "$claim" '
      .metadata.uid == $uid and .spec.snapshotID == $snapshot and
      .spec.targetVolume.pvc == $claim and .spec.targetVolume.namespace == "private-mail" and
      .status.phase == "Completed" and (.status.progress | .totalBytes > 0 and .totalBytes == .bytesDone)
    ' >/dev/null
  pv=$("${kube[@]}" -n "$namespace" get "pvc/$claim" -o json |
    jq -e --arg uid "$claim_uid" --arg source "$(<"$custody/mail-source-claim")" '
      select(.metadata.uid == $uid and .metadata.uid != $source and .status.phase == "Bound"
        and .spec.storageClassName == "email-encrypted-v2") | .spec.volumeName | strings | select(length > 0)
    ' -r)
  volume=$("${kube[@]}" get "pv/$pv" -o json |
    jq -er --arg uid "$claim_uid" '
      select(.spec.claimRef.uid == $uid and .spec.persistentVolumeReclaimPolicy == "Retain" and
        .spec.csi.driver == "driver.longhorn.io" and
        (.spec.csi | all(.nodeStageSecretRef, .nodePublishSecretRef, .nodeExpandSecretRef;
          .name == "email-storage-key" and .namespace == "private-mail"))) | .spec.csi.volumeHandle
    ')
  "${kube[@]}" -n longhorn-system get "volumes.longhorn.io/$volume" -o json |
    jq -e '.spec.encrypted == true and .spec.dataEngine == "v2" and .spec.numberOfReplicas == 3' >/dev/null
fi

"${kube[@]}" -n "$namespace" rollout status statefulset/private-mail --timeout=6m
if [[ $phase == seed ]]; then
  # The container shell expands its own recovery credential.
  # shellcheck disable=SC2016
  "${kube[@]}" -n "$namespace" exec -i private-mail-0 -c private-mail -- /bin/sh -euc '
    cat >/tmp/stage-fixture.jsonl
    export HOME=/tmp STALWART_URL=http://127.0.0.1:8080 STALWART_USER=bootstrap
    export STALWART_PASSWORD="${STALWART_RECOVERY_ADMIN#bootstrap:}"
    stalwart-cli apply --file /tmp/stage-fixture.jsonl --json
    rm /tmp/stage-fixture.jsonl
  ' >"$work/mail-seed.log" <<'JSONL'
{"@type":"upsert","object":"Domain","matchOn":["name"],"value":{"domain":{"name":"stage-recovery.example.com","enable":true,"allowRelaying":false,"dkimManagement":{"@type":"Manual"},"dnsManagement":{"@type":"Manual"}}}}
{"@type":"create","object":"Account","value":{"fixture":{"@type":"User","name":"fixture","domainId":"#domain","roles":{"@type":"User"}}}}
JSONL
fi

start_forward
account=$(
  jmap_request <<'JSON' | jq -er '
  .methodResponses | select(length==2 and .[0][1].total==1 and .[1][0]=="x:Account/get" and .[1][2]=="account") |
  .[1][1].list | select(length==1 and .[0].name=="fixture" and .[0]["@type"]=="User") |
  .[0].id | select(test("^[A-Za-z0-9_-]+$"))
'
{"using":["urn:ietf:params:jmap:core","urn:stalwart:jmap"],"methodCalls":[["x:Account/query",{"calculateTotal":true},"query"],["x:Account/get",{"#ids":{"resultOf":"query","name":"x:Account/query","path":"/ids"},"properties":["id","name","@type"]},"account"]]}
JSON
)

if [[ $phase == seed ]]; then
  box_id=$(mail_call Mailbox/set '{"create":{"proof":{"name":"Stage recovery fixture","isSubscribed":false}}}' |
    jq -er '.created.proof.id | select(test("^[A-Za-z0-9_-]+$"))')
  # shellcheck disable=SC2016
  message=$(jq -cn --arg box "$box_id" --arg marker "$marker" --arg message_id "$message_id" '
    {create:{proof:{mailboxIds:{($box):true},keywords:{"$draft":true,"$seen":true},
      from:[{email:"fixture@stage-recovery.example.com"}],subject:"Stage recovery fixture",
      "header:Message-ID:asMessageIds":[$message_id],textBody:[{partId:"fixture",type:"text/plain"}],
      bodyValues:{fixture:{value:$marker}}}}}')
  mail_call Email/set "$message" | jq -er '.created.proof.id | select(test("^[A-Za-z0-9_-]+$"))' >"$custody/mail-draft-id"
fi

email_id=$(<"$custody/mail-draft-id")
request=$(jq -cn --arg id "$email_id" '{ids:[$id],properties:["id","messageId","bodyValues"],fetchTextBodyValues:true}')
mail_call Email/get "$request" | jq -e --arg id "$email_id" --arg marker "$marker" --arg message_id "$message_id" '
  .list | length==1 and .[0].id==$id and .[0].messageId==[$message_id] and
    (.[0].bodyValues | any(.[]; .value==$marker or .value==($marker+"\r\n") or .value==($marker+"\n")))
' >/dev/null

if [[ $phase == seed ]]; then
  "${kube[@]}" -n "$namespace" get "pvc/$claim" -o jsonpath='{.metadata.uid}' >"$custody/mail-source-claim"
  bash scripts/render-stage-rehearsal-mail-transfer.sh backup | "${kube[@]}" create -f - >/dev/null
  "${kube[@]}" -n velero wait --for=jsonpath='{.status.phase}'=Completed "backup/$backup" --timeout=10m
  "${kube[@]}" -n velero get "backup/$backup" -o json >"$work/mail-backup.json"
  jq -er '.status.completionTimestamp | strings | select(length > 0)' "$work/mail-backup.json" >"$custody/mail-backup-completed"
  backup_uid=$(jq -er '.metadata.uid' "$work/mail-backup.json")
  "${kube[@]}" -n velero get podvolumebackups.velero.io -l "velero.io/backup-uid=$backup_uid" -o json |
    jq -er '.items | select(length == 1) | .[0] |
      select(.spec.volume == "data-1x" and .status.phase == "Completed" and .status.progress.bytesDone > 0) |
      .status.snapshotID | select(test("^[a-f0-9]{32,64}$"))' >"$custody/mail-snapshot-id"
  echo 'Velero archived the Stage Stalwart draft.'
elif [[ $phase == restore ]]; then
  jq -n --arg name "$backup" --arg cluster "$(jq -er .kubeSystemUID <<<"$identity")" \
    '{backup: $name, kubeSystemUID: $cluster, encryptedRecoveryClaim: true, exactDraftRecovered: true}' \
    >"$work/stalwart-recovery.json"
  echo 'Stalwart returned the Stage draft from the encrypted claim restored by Velero.'
else
  echo 'Stalwart still returned the exact Stage draft after Flux reconciled the graph.'
fi
