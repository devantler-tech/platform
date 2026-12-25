#!/bin/bash
set +x
set -euo pipefail
umask 077

stage=dispatch
refuse() {
  printf 'AGENT_MAIL_ROTATION_FENCE=UNVERIFIED stage=%s\n' "$stage" >&2
  exit 2
}

[[ $# == 2 && "$1" =~ ^(render|identify|pause|detached|released|resume|ready)$ &&
  "${GITHUB_EVENT_NAME:-}" == workflow_dispatch && "${GITHUB_REF:-}" == refs/heads/main &&
  "${GITHUB_REPOSITORY:-}" == devantler-tech/platform &&
  "${GITHUB_WORKFLOW_REF:-}" == devantler-tech/platform/.github/workflows/maintain-agent-mail-credential.yaml@refs/heads/main &&
  "${GITHUB_ACTOR:-}" == devantler && "${GITHUB_RUN_ATTEMPT:-}" == 1 &&
  "${RUNNER_ENVIRONMENT:-}" == github-hosted ]] || refuse
readonly action=$1 workspace=$2
readonly k=(kubectl --context=admin@prod --request-timeout=8s)
readonly claim=email-data-encrypted-1x ns=private-mail sts=private-mail
readonly owner_key=platform.devantler.tech/agent-mail-rotation-fence
readonly flux_key=kustomize.toolkit.fluxcd.io/reconcile

stage=checkout
if [[ "$action" == render || "$action" == pause ]]; then
  "$(dirname "${BASH_SOURCE[0]}")/verify-prod-recovery-source.sh" "$GITHUB_SHA" >/dev/null 2>&1 || refuse
else
  # Once mail is paused, a merge to main or a GitHub API error must not stop it
  # from being restored. The unchanged checkout of this run is enough.
  [[ -n "${GITHUB_WORKSPACE:-}" &&
    $(git --no-replace-objects -C "$GITHUB_WORKSPACE" rev-parse --verify "HEAD^{commit}" 2>/dev/null) == "${GITHUB_SHA:-}" ]] || refuse
  git --no-replace-objects -C "$GITHUB_WORKSPACE" diff --quiet --no-ext-diff HEAD 2>/dev/null || refuse
fi
stage=input
[[ "$workspace" == /* && -d "$workspace" && ! -L "$workspace" &&
  $(stat -c '%a' "$workspace" 2>/dev/null) == 700 &&
  $(stat -f -c '%T' "$workspace" 2>/dev/null) == tmpfs ]] || refuse
input="$workspace/agent-rotation-operation.json"
[[ -f "$input" && ! -L "$input" && $(stat -c '%a' "$input" 2>/dev/null) == 600 &&
$(stat -c '%s' "$input" 2>/dev/null) -le 4096 ]] || refuse
private=$(mktemp -d "$workspace/fence.XXXXXXXX") || refuse
forward=''
stop_forward() {
  if [[ -n "$forward" ]]; then
    kill "$forward" 2>/dev/null || true
    wait "$forward" 2>/dev/null || true
    forward=''
  fi
}
trap 'stop_forward; rm -r -- "$private"' EXIT
trap 'exit 2' HUP INT TERM

jq -cesS '
  def matches($p): type == "string" and test("\\A" + $p + "\\z");
  def uid: matches("[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}");
  select(length == 1) | first |
  select(keys == ["claimUid","image","jobUid","phase","pv","pvUid","rotation","run","source","statefulSetUid"]
    and (.phase == "stage" or .phase == "retire") and (.run | matches("[1-9][0-9]{0,20}"))
    and (.source | matches("[a-f0-9]{40}")) and (.rotation | matches("[a-f0-9]{32}"))
    and (.statefulSetUid | uid) and (.jobUid | uid) and (.claimUid | uid) and (.pvUid | uid)
    and (.pv | matches("pvc-[a-f0-9-]{36}")) and .pv == ("pvc-" + .claimUid)
    and (.image | matches("ghcr\\.io/devantler-tech/platform-private-mail-bootstrap(-candidate)?@sha256:[a-f0-9]{64}")))
' "$input" >"$private/input.json" 2>/dev/null || refuse
run=$(jq -er .run "$private/input.json")
source_sha=$(jq -er .source "$private/input.json")
phase=$(jq -er .phase "$private/input.json")
pv=$(jq -er .pv "$private/input.json")
image=$(jq -er .image "$private/input.json")
readonly job="agent-mail-$phase-$run" policy="agent-mail-rotation-$run" stage_job_user=system:serviceaccount:kube-system:job-controller
if [[ "$action" == render || "$action" == pause || "$action" == detached ]]; then
  [[ "$run" == "$GITHUB_RUN_ID" && "$source_sha" == "$GITHUB_SHA" ]] || refuse
fi

jq -nc --slurpfile approved "$private/input.json" --arg name "$policy" --arg namespace "$ns" \
  --arg claim "$claim" --arg job "$job" --arg jobUser "$stage_job_user" --arg ownerKey "$owner_key" '
  $approved[0] as $a |
  {($ownerKey):($a.run + ":" + $a.source)} as $annotations |
  {apiVersion:"v1",kind:"List",items:[
    {apiVersion:"admissionregistration.k8s.io/v1",kind:"ValidatingAdmissionPolicy",
     metadata:{name:$name,annotations:$annotations},
     spec:{failurePolicy:"Fail",matchConstraints:{matchPolicy:"Exact",namespaceSelector:{},objectSelector:{},resourceRules:[
       {apiGroups:[""],apiVersions:["v1"],operations:["CREATE"],resources:["pods"],scope:"Namespaced"}]},
       matchConditions:[{name:"mail-claim",expression:(
         "request.namespace == " + ($namespace|@json) + " && has(object.spec.volumes) && " +
         "object.spec.volumes.exists(v, has(v.persistentVolumeClaim) && v.persistentVolumeClaim.claimName == " + ($claim|@json) + ")")}],
       validations:[{reason:"Forbidden",message:"AGENT_MAIL_ROTATION_VOLUME_FENCED",expression:(
         "request.userInfo.username == " + ($jobUser|@json) + " && has(object.metadata.ownerReferences) && " +
         "object.metadata.ownerReferences.exists(o, has(o.controller) && o.controller && o.apiVersion == \"batch/v1\" && o.kind == \"Job\" && o.name == " +
         ($job|@json) + " && o.uid == " + ($a.jobUid|@json) + ")")}] }},
    {apiVersion:"admissionregistration.k8s.io/v1",kind:"ValidatingAdmissionPolicyBinding",
     metadata:{name:$name,annotations:$annotations},spec:{policyName:$name,validationActions:["Deny"]}}
  ]}
' >"$private/admission.json" 2>/dev/null || refuse

read_job() {
  "${k[@]}" -n "$ns" get job "$job" -o json >"$private/job.json" 2>/dev/null || return 1
  jq -e --slurpfile a "$private/input.json" --arg job "$job" --arg ns "$ns" '
    $a[0] as $expected | .metadata.name == $job and .metadata.namespace == $ns and .metadata.uid == $expected.jobUid
    and .metadata.deletionTimestamp == null and .spec.suspend == true and .spec.parallelism == 1
    and .spec.completions == 1 and .spec.backoffLimit == 0 and (.status.active // 0) == 0
    and .spec.template.metadata.annotations["platform.devantler.tech/agent-mail-rotation"] == $expected.rotation
    and .spec.template.metadata.annotations["platform.devantler.tech/agent-mail-source-uid"] == $expected.statefulSetUid
    and (.spec.template.spec.containers | map({name,image})) == [{name:$expected.phase,image:$expected.image}]
  ' "$private/job.json" >/dev/null 2>&1
}

if [[ "$action" == render ]]; then
  stage=job
  read_job || refuse
  [[ ! -e "$workspace/agent-rotation-admission.json" && ! -L "$workspace/agent-rotation-admission.json" ]] || refuse
  (
    set -C
    cat "$private/admission.json" >"$workspace/agent-rotation-admission.json"
  ) 2>/dev/null || refuse
  printf '%s\n' 'AGENT_MAIL_ROTATION_FENCE=RENDERED'
  exit
fi

read_live() {
  "${k[@]}" -n "$ns" get sts "$sts" -o json >"$private/sts.json" 2>/dev/null || return 1
  "${k[@]}" -n "$ns" get pvc "$claim" -o json >"$private/claim.json" 2>/dev/null || return 1
  "${k[@]}" get pv "$pv" -o json >"$private/pv.json" 2>/dev/null || return 1
  jq -e --slurpfile a "$private/input.json" --slurpfile pvc "$private/claim.json" --slurpfile pv "$private/pv.json" '
    $a[0] as $expected | $pvc[0] as $claim | $pv[0] as $volume |
    .metadata.uid == $expected.statefulSetUid and .metadata.deletionTimestamp == null
    and (.metadata.labels["kustomize.toolkit.fluxcd.io/name"] | . == "apps" or . == "infrastructure-services")
    and .metadata.labels["kustomize.toolkit.fluxcd.io/namespace"] == "flux-system"
    and ([.spec.template.spec.containers[] | select(.name == "private-mail") | .image] == [$expected.image])
    and ([.spec.template.spec.volumes[] | select(has("persistentVolumeClaim")) | .persistentVolumeClaim]
      == [{claimName:"email-data-encrypted-1x"}])
    and $claim.metadata.uid == $expected.claimUid and $claim.metadata.deletionTimestamp == null
    and $claim.spec.volumeName == $expected.pv and $claim.spec.storageClassName == "email-encrypted-v2" and $claim.status.phase == "Bound"
    and $volume.metadata.uid == $expected.pvUid and $volume.metadata.deletionTimestamp == null and $volume.status.phase == "Bound"
    and $volume.spec.claimRef.uid == $expected.claimUid and $volume.spec.claimRef.name == "email-data-encrypted-1x"
    and $volume.spec.claimRef.namespace == "private-mail" and $volume.spec.persistentVolumeReclaimPolicy == "Retain"
    and $volume.spec.csi.driver == "driver.longhorn.io" and $volume.spec.csi.volumeHandle == $expected.pv
    and $volume.spec.csi.volumeAttributes.encrypted == "true" and $volume.spec.csi.volumeAttributes.dataEngine == "v2"
  ' "$private/sts.json" >/dev/null 2>&1
}

# Reloader writes a pod template annotation when the TLS certificate renews, also
# while mail is paused. Leave those annotations out of the digest.
spec_digest() {
  jq -cS ".spec | del(.replicas, .template.metadata.annotations)" "$private/sts.json" | sha256sum
}

read_owner() {
  jq -ce --arg owner "$owner_key" --arg flux "$flux_key" --slurpfile desired "$private/input.json" '
    select(.spec.replicas == 0 and .metadata.annotations[$flux] == "disabled") |
    .metadata.annotations[$owner] | fromjson | select(del(.specDigest) == $desired[0])
  ' "$private/sts.json" >"$private/held.json" 2>/dev/null || return 1
  local digest
  digest=$(spec_digest) || return 1
  jq -e --arg digest "${digest%% *}" '.specDigest == $digest' "$private/held.json" >/dev/null 2>&1
}

read_ready_mail() {
  jq -e --arg owner "$owner_key" --arg flux "$flux_key" '
    .spec.replicas == 1 and .metadata.annotations[$owner] == null and .metadata.annotations[$flux] == null
    and .metadata.labels[$flux] == null and .status.readyReplicas == 1
    and .status.observedGeneration == .metadata.generation and .status.currentRevision == .status.updateRevision
  ' "$private/sts.json" >/dev/null 2>&1 || return 1
  "${k[@]}" -n "$ns" get pod private-mail-0 -o json >"$private/pod.json" 2>/dev/null || return 1
  jq -e --slurpfile approved "$private/input.json" --slurpfile stateful "$private/sts.json" '
    $approved[0] as $expected |
    .metadata.deletionTimestamp == null and .status.phase == "Running"
    and ([.metadata.ownerReferences[] | select(.controller == true) | {name,uid,kind,apiVersion}]
      == [{name:"private-mail",uid:$expected.statefulSetUid,kind:"StatefulSet",apiVersion:"apps/v1"}])
    and .metadata.labels["controller-revision-hash"] == $stateful[0].status.currentRevision
    and any(.status.conditions[]; .type == "Ready" and .status == "True")
    and ([.status.containerStatuses[] | select(.name == "private-mail" and .ready == true) | .imageID] == [$expected.image])
    and ([.spec.volumes[] | select(has("persistentVolumeClaim")) | .persistentVolumeClaim]
      == [{claimName:"email-data-encrypted-1x"}])
  ' "$private/pod.json" >/dev/null 2>&1
}

no_active_backup() {
  "${k[@]}" -n velero get backups.velero.io -o json >"$private/backups.json" 2>/dev/null || return 1
  jq -e --arg namespace "$ns" '(.items | type == "array") and
    all(.items[];
      (.status.phase as $phase | ["Completed","PartiallyFailed","Failed","FailedValidation","Deleting"] | index($phase)) != null
      or (.spec.excludedNamespaces // [] | index($namespace)) != null
      or (.spec.includedNamespaces // [] | length > 0 and
        all(.[]; type == "string" and test("\\A[a-z0-9-]+\\z") and . != $namespace)))' \
    "$private/backups.json" >/dev/null 2>&1
}

verify_admission_objects() {
  local resource index
  : >"$private/admission-epoch"
  for resource in validatingadmissionpolicy validatingadmissionpolicybinding; do
    index=0
    [[ "$resource" == validatingadmissionpolicy ]] || index=1
    "${k[@]}" get "$resource" "$policy" -o json >"$private/policy.json" 2>/dev/null || return 1
    jq -ce --argjson index "$index" --slurpfile wanted "$private/admission.json" '
      $wanted[0].items[$index] as $expected |
      select(.kind == $expected.kind and .spec == $expected.spec and .metadata.name == $expected.metadata.name
        and .metadata.deletionTimestamp == null and .metadata.annotations == $expected.metadata.annotations) |
      .metadata | select((.uid | strings | length > 0) and (.resourceVersion | strings | length > 0)) |
      {uid,resourceVersion}
    ' "$private/policy.json" >>"$private/admission-epoch" 2>/dev/null || return 1
  done
}

verify_isolation() {
  "${k[@]}" -n "$ns" get ciliumnetworkpolicy agent-mail-rotation-isolated -o json >"$private/isolation.json" 2>/dev/null || return 1
  jq -e --arg ns "$ns" '
    .metadata.name == "agent-mail-rotation-isolated" and .metadata.namespace == $ns and .metadata.deletionTimestamp == null
    and .spec == {endpointSelector:{matchLabels:{"platform.devantler.tech/agent-mail-rotation-job":"true"}},
      ingressDeny:[{fromEntities:["all"]}],egressDeny:[{toEntities:["all"]}]}
  ' "$private/isolation.json" >/dev/null 2>&1
}

read_api_roster() {
  "${k[@]}" -n default get endpoints kubernetes -o json >"$private/endpoints.json" 2>/dev/null || return 1
  "${k[@]}" -n kube-system get pods -l component=kube-apiserver,tier=control-plane -o json >"$private/api-pods.json" 2>/dev/null || return 1
  jq -er '
    select(.metadata.name == "kubernetes" and .metadata.namespace == "default") |
    select(.subsets | length == 1 and .[0].ports[0].port == 6443 and (.[0].ports | length) == 1
      and ((.[0].notReadyAddresses // []) | length) == 0) |
    [.subsets[0].addresses[].ip | select(test("\\A([0-9]{1,3}\\.){3}[0-9]{1,3}\\z"))] |
    select(length == 3 and (unique | length) == 3) | sort
  ' "$private/endpoints.json" >"$private/addresses.json" 2>/dev/null || return 1
  jq -cesS --slurpfile endpoints "$private/addresses.json" '
    select(length == 1) | first | select(.items | length == 3) |
    [.items[] |
     select(.metadata.namespace == "kube-system" and .metadata.deletionTimestamp == null
       and (.metadata.annotations["kubernetes.io/config.mirror"] | strings | length > 0)
       and .spec.hostNetwork == true and .status.podIP == .status.hostIP
       and .metadata.name == ("kube-apiserver-" + .spec.nodeName)
       and .status.phase == "Running" and any(.status.conditions[]; .type == "Ready" and .status == "True")) |
     {name:.metadata.name,uid:.metadata.uid,ip:.status.hostIP,
      process:(.status.containerStatuses[] |
        select(.name == "kube-apiserver" and .ready == true and (.state.running.startedAt | strings | length > 0)) |
        .containerID)}] |
    select(length == 3 and (map(.name) | unique | length) == 3 and (map(.ip) | sort) == $endpoints[0]
      and all(.[]; (.uid | strings | length > 0) and (.process | strings | length > 0))) | sort_by(.name)
  ' "$private/api-pods.json" >"$1" 2>/dev/null
}

prove_admission() {
  local peer deny port=38443
  verify_admission_objects || return 1
  cp "$private/admission-epoch" "$private/admission-before" || return 1
  read_api_roster "$private/roster-before.json" || return 1
  jq -er '.[].name' "$private/roster-before.json" >"$private/peers" 2>/dev/null || return 1
  jq -nc --arg ns "$ns" --arg name "agent-mail-fence-probe-$run" --arg image "$image" --arg claim "$claim" '
    {apiVersion:"v1",kind:"Pod",metadata:{name:$name,namespace:$ns},spec:{
      restartPolicy:"Never",automountServiceAccountToken:false,securityContext:{runAsNonRoot:true,runAsUser:2000,
      seccompProfile:{type:"RuntimeDefault"}},containers:[{name:"probe",image:$image,
      securityContext:{allowPrivilegeEscalation:false,readOnlyRootFilesystem:true,capabilities:{drop:["ALL"]}},
      volumeMounts:[{name:"target",mountPath:"/data"}]}],
      volumes:[{name:"target",persistentVolumeClaim:{claimName:$claim}}]}}
  ' >"$private/probe.json" 2>/dev/null || return 1
  jq -c --slurpfile expected "$private/input.json" --arg job "$job" --arg ns "$ns" --arg name "agent-mail-fence-probe-$run" '
    .spec.template |
    {apiVersion:"v1",kind:"Pod",spec,metadata:(.metadata + {name:$name,namespace:$ns,ownerReferences:[
      {apiVersion:"batch/v1",kind:"Job",name:$job,uid:$expected[0].jobUid,controller:true}]})}
  ' "$private/job.json" >"$private/worker-probe.json" 2>/dev/null || return 1
  while IFS= read -r peer; do
    "${k[@]}" -n kube-system port-forward --address=127.0.0.1 "pod/$peer" "$port:6443" >"$private/forward.log" 2>&1 &
    forward=$!
    for ((attempt = 0; attempt < 12; attempt++)); do
      kill -0 "$forward" 2>/dev/null || return 1
      grep -Fxq "Forwarding from 127.0.0.1:$port -> 6443" "$private/forward.log" && break
      sleep 1
    done
    grep -Fxq "Forwarding from 127.0.0.1:$port -> 6443" "$private/forward.log" || return 1
    if "${k[@]}" --server="https://127.0.0.1:$port" --tls-server-name=kubernetes.default.svc -n "$ns" \
      create --dry-run=server -f "$private/probe.json" >"$private/probe.log" 2>&1; then
      return 1
    fi
    deny=$(cat "$private/probe.log") || return 1
    [[ "$deny" == *"ValidatingAdmissionPolicy '$policy' with binding '$policy' denied request: AGENT_MAIL_ROTATION_VOLUME_FENCED"* ]] || return 1
    "${k[@]}" --server="https://127.0.0.1:$port" --tls-server-name=kubernetes.default.svc -n "$ns" \
      --as="$stage_job_user" --as-group=system:serviceaccounts --as-group=system:serviceaccounts:kube-system \
      --as-group=system:authenticated create --dry-run=server -f "$private/worker-probe.json" >/dev/null 2>&1 || return 1
    stop_forward
  done <"$private/peers"
  read_api_roster "$private/roster-after.json" || return 1
  cmp -s "$private/roster-before.json" "$private/roster-after.json" || return 1
  verify_admission_objects || return 1
  cmp -s "$private/admission-before" "$private/admission-epoch"
}

no_rotation_objects() {
  local resource gone
  for resource in validatingadmissionpolicy validatingadmissionpolicybinding; do
    gone=$("${k[@]}" get "$resource" "$policy" --ignore-not-found -o name 2>/dev/null) || return 1
    [[ -z "$gone" ]] || return 1
  done
  for resource in job secret; do
    gone=$("${k[@]}" -n "$ns" get "$resource" "$job" --ignore-not-found -o name 2>/dev/null) || return 1
    [[ -z "$gone" ]] || return 1
  done
}

wait_without_holders() {
  "${k[@]}" -n "$ns" get pods -o json >"$private/pods.json" 2>/dev/null || return 1
  jq -e --arg claim "$claim" '(.items | type == "array") and
    all(.items[]; all(.spec.volumes[]?; .persistentVolumeClaim.claimName != $claim))' \
    "$private/pods.json" >/dev/null 2>&1 || return 1
  "${k[@]}" get volumeattachments.storage.k8s.io -o json >"$private/attachments.json" 2>/dev/null || return 1
  jq -e --arg pv "$pv" '(.items | type == "array") and
    all(.items[]; .spec.source.persistentVolumeName != $pv)' "$private/attachments.json" >/dev/null 2>&1 || return 1
  "${k[@]}" -n longhorn-system get volumes.longhorn.io "$pv" -o json >"$private/longhorn.json" 2>/dev/null || return 1
  jq -e --arg pv "$pv" '.metadata.name == $pv and .metadata.deletionTimestamp == null and .status.state == "detached"
    and (.spec.nodeID // "") == "" and (.status.currentNodeID // "") == ""' "$private/longhorn.json" >/dev/null 2>&1 || return 1
  "${k[@]}" -n longhorn-system get volumeattachments.longhorn.io "$pv" --ignore-not-found -o json >"$private/longhorn-tickets.json" 2>/dev/null || return 1
  [[ -s "$private/longhorn-tickets.json" ]] || return 0
  jq -e --arg pv "$pv" '.metadata.name == $pv and .metadata.deletionTimestamp == null and .spec.volume == $pv
    and ((.spec.attachmentTickets // {}) | type == "object" and length == 0)' "$private/longhorn-tickets.json" >/dev/null 2>&1
}

stage=serving-source
read_live || refuse
case "$action" in
  identify)
    stage=ownership
    if jq -e --arg owner "$owner_key" '.metadata.annotations[$owner] != null' "$private/sts.json" >/dev/null; then
      read_owner || refuse
      printf '%s\n' 'AGENT_MAIL_ROTATION_FENCE=OWNED'
    else
      jq -e --arg flux "$flux_key" '.spec.replicas == 1 and
        .metadata.annotations[$flux] == null and .metadata.labels[$flux] == null' "$private/sts.json" >/dev/null || refuse
      printf '%s\n' 'AGENT_MAIL_ROTATION_FENCE=UNHELD'
    fi
    ;;
  pause)
    stage=admission
    read_job || refuse
    verify_isolation || refuse
    prove_admission || refuse
    if ! read_owner; then
      stage=backup
      no_active_backup || refuse
      stage=pause
      read_live || refuse
      read_ready_mail || refuse
      digest=$(spec_digest) || refuse
      jq -ce --arg owner "$owner_key" --arg flux "$flux_key" --arg digest "${digest%% *}" --slurpfile input "$private/input.json" '
        .metadata as $meta |
        [{op:"test",path:"/metadata/uid",value:$meta.uid},
         {op:"test",path:"/metadata/resourceVersion",value:$meta.resourceVersion},
         {op:"test",path:"/spec/replicas",value:1},
         {op:"add",path:"/metadata/annotations",value:(($meta.annotations // {}) +
           {($owner):(($input[0] + {specDigest:$digest})|tojson),($flux):"disabled"})},
         {op:"replace",path:"/spec/replicas",value:0}]
      ' "$private/sts.json" >"$private/patch.json" 2>/dev/null || refuse
      "${k[@]}" -n "$ns" patch sts "$sts" --type=json --patch-file "$private/patch.json" >/dev/null 2>&1 || true
      read_live || refuse
      read_owner || refuse
    fi
    printf '%s\n' 'AGENT_MAIL_ROTATION_FENCE=PAUSED'
    ;;
  detached)
    stage=admission
    read_job || refuse
    verify_isolation || refuse
    prove_admission || refuse
    stage=backup
    no_active_backup || refuse
    stage=detach
    read_owner || refuse
    wait_without_holders || refuse
    read_live || refuse
    read_owner || refuse
    jq -e '.status.observedGeneration == .metadata.generation and (.status.replicas // 0) == 0' \
      "$private/sts.json" >/dev/null 2>&1 || refuse
    printf '%s\n' 'AGENT_MAIL_ROTATION_FENCE=DETACHED'
    ;;
  released)
    stage=worker-release
    verify_admission_objects || refuse
    gone=$("${k[@]}" -n "$ns" get job "$job" --ignore-not-found -o name 2>/dev/null) || refuse
    [[ -z "$gone" ]] || refuse
    read_owner || refuse
    wait_without_holders || refuse
    read_live || refuse
    read_owner || refuse
    printf '%s\n' 'AGENT_MAIL_ROTATION_FENCE=RELEASED'
    ;;
  resume)
    stage=resume
    no_rotation_objects || refuse
    if read_owner; then
      wait_without_holders || refuse
      read_live || refuse
      read_owner || refuse
      jq -ce --arg owner "$owner_key" --arg flux "$flux_key" '
        .metadata as $meta |
        [{op:"test",path:"/metadata/uid",value:$meta.uid},
         {op:"test",path:"/metadata/resourceVersion",value:$meta.resourceVersion},
         {op:"test",path:"/spec/replicas",value:0},
         {op:"replace",path:"/metadata/annotations",value:($meta.annotations | del(.[$owner],.[$flux]))},
         {op:"replace",path:"/spec/replicas",value:1}]
      ' "$private/sts.json" >"$private/patch.json" 2>/dev/null || refuse
      "${k[@]}" -n "$ns" patch sts "$sts" --type=json --patch-file "$private/patch.json" >/dev/null 2>&1 || true
      read_live || refuse
    fi
    jq -e --arg owner "$owner_key" --arg flux "$flux_key" '
      .spec.replicas == 1 and .metadata.annotations[$owner] == null and .metadata.annotations[$flux] == null
      and .metadata.labels[$flux] == null
    ' "$private/sts.json" >/dev/null 2>&1 || refuse
    printf '%s\n' 'AGENT_MAIL_ROTATION_FENCE=RESUME_REQUESTED'
    ;;
  ready)
    stage=serving-ready
    no_rotation_objects || refuse
    read_ready_mail || refuse
    printf '%s\n' 'AGENT_MAIL_ROTATION_FENCE=SERVING'
    ;;
esac
