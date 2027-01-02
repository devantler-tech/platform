#!/bin/bash
set -euo pipefail

refuse() {
  printf '%s\n' 'AGENT_MAIL_ROTATION_JOB=UNVERIFIED' >&2
  exit 2
}

# Read the fenced workload's approved pre-maintenance StatefulSet from stdin.
# The protected caller must verify the image signature, fence the serving claim,
# and create the named immutable input Secret before applying this Job.
[[ $# == 5 && ("$1" == stage || "$1" == retire) &&
  "$2" =~ ^[1-9][0-9]{0,20}$ && "$3" =~ ^[a-f0-9]{32}$ &&
  "$4" =~ ^ghcr\.io/devantler-tech/platform-private-mail-bootstrap(-candidate)?@sha256:[a-f0-9]{64}$ &&
  "$5" == email-data-encrypted-1x ]] || refuse

worker=$(
  cat <<'EOF'
mode=$1
shift
umask 077
dir=/run/agent-rotation
mkdir -m 0700 -- "$dir"
run_bootstrap() {
  result=$(/usr/local/bin/private-mail-bootstrap bootstrap "$@" 2>&1) || {
    printf '%s\n' 'AGENT_MAIL_ROTATION_JOB=UNVERIFIED' >&2
    exit 2
  }
  printf '%s\n' "$result"
}
if [[ "$mode" == stage ]]; then
  scratch=$(mktemp -d /run/agent-rotation-staging.XXXXXXXX)
  run_bootstrap "$@" --agent-rotation-staging-dir="$scratch" --agent-rotation-recoverable
  grep -Fxq 'AGENT_MAIL_ENROLLMENT=STAGED' <<<"$result"
  [[ -s "$scratch/agent-rotation-receipt.age.json" ]]
  # Publish to the collector path only after bootstrap's clean shutdown.
  mv -- "$scratch/agent-rotation-receipt.age.json" "$dir/agent-rotation-receipt.age.json"
  rmdir "$scratch"
  # The protected collector receives ciphertext. The locked bootstrap already
  # checkpointed it on the mail volume before releasing the recovery server.
  # Stop at once when the collector removes the Job.
  trap "exit 0" TERM
  /bin/sleep 120 &
  wait "$!"
  exit 0
fi
install -m 0600 /etc/private-mail/agent-rotation-retirement.json "$dir/agent-rotation-retirement.json"
run_bootstrap "$@" --agent-rotation-retirement-dir="$dir"
grep -Fxq 'AGENT_MAIL_RETIREMENT=VERIFIED' <<<"$result"
EOF
)

head -c 262145 |
  jq -cseRS --arg mode "$1" --arg run "$2" --arg rotation "$3" --arg image "$4" --arg claim "$5" --arg worker "$worker" '
    def mount($path; $volume): select(.mountPath == $path and .name == $volume);
    def readonly_mount($path; $volume): [ .[] | mount($path; $volume) | select(.readOnly == true) ] | length == 1;
    def store_mount: [ .[] | mount("/var/lib/stalwart"; "data-1x") |
      select((.readOnly // false) == false and .subPath == null and .subPathExpr == null) ] | length == 1;
    def calendar_proof_projection:
      keys == ["configMap"] and
      (.configMap | keys == ["items","name"]
        and (.name | strings | test("\\Aprivate-mail-portal-booking-proof-[a-z0-9]{10}\\z"))
        and .items == [{key:"portal-booking-proof-start",path:"portal-booking-proof-start"}]);
    select(length <= 262144) | fromjson |
    select(.apiVersion == "apps/v1" and .kind == "StatefulSet" and .metadata.name == "private-mail"
      and .metadata.namespace == "private-mail" and .metadata.deletionTimestamp == null and .spec.replicas == 1) |
    .metadata.uid as $owner |
    select($owner | strings | test("\\A[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}\\z")) |
    .spec.template.spec |
    select(.automountServiceAccountToken == false and .serviceAccountName == "private-mail"
      and (.initContainers | map(.name)) == ["configure"]
      and (.containers | map(.name) | sort) == ["client-proxy","private-mail"]
      and (.securityContext | .runAsNonRoot == true and .runAsUser == 2000 and .runAsGroup == 2000
        and .fsGroup == 2000 and .seccompProfile.type == "RuntimeDefault")) |
    .initContainers[0] as $configure | (.containers[] | select(.name == "private-mail")) as $serving |
    select($configure.image == $image and $serving.image == $image
      and ($serving.volumeMounts | store_mount)
      and ($configure.volumeMounts | store_mount
        and readonly_mount("/etc/private-mail"; "private-inputs")
        and readonly_mount("/etc/stalwart/config.json"; "datastore")
        and readonly_mount("/etc/stalwart/tls"; "tls")
        and (map({name,mountPath}) | sort_by(.name)) == [
          {name:"data-1x",mountPath:"/var/lib/stalwart"},
          {name:"datastore",mountPath:"/etc/stalwart/config.json"},
          {name:"initialization-temporary",mountPath:"/tmp"},
          {name:"private-inputs",mountPath:"/etc/private-mail"},
          {name:"tls",mountPath:"/etc/stalwart/tls"}])
      and ($configure.securityContext | .allowPrivilegeEscalation == false and .readOnlyRootFilesystem == true
        and .runAsNonRoot == true and (.privileged // false) == false and .seccompProfile.type == "RuntimeDefault"
        and .capabilities.add == ["NET_BIND_SERVICE"] and .capabilities.drop == ["ALL"])
      and (($configure.env // []) | length == 0) and (($configure.envFrom // []) | length == 0)
      and ($configure.args | (. | index("--migrated-store")) != null
        and ([.[] | select(type == "string" and test("\\A--?runtime-version(=|\\z)"))] == ["--runtime-version=1.3.2"])
        and all(.[]; type == "string" and (test("\\A--(agent-rotation-|input-dir|portal-booking-enrollment)") | not)))) |
    (.volumes | map(select(.name as $name | $configure.volumeMounts | any(.name == $name)))) as $volumes |
    select(($volumes | map(.name) | sort) == ["data-1x","datastore","initialization-temporary","private-inputs","tls"]
      and ([ $volumes[] | select(has("persistentVolumeClaim")) | .persistentVolumeClaim ] == [{claimName:$claim}])
      and ([ $volumes[] | select(.name == "initialization-temporary") | .emptyDir.medium ] == ["Memory"])
      and ([ $volumes[] | select(.name == "datastore") | .configMap.name ] == ["private-mail-datastore"])
      and ([ $volumes[] | select(.name == "tls") | .secret.secretName ] == ["private-mail-tls"])
      and ([ $volumes[] | select(.name == "private-inputs") | .projected.sources |
        select(type == "array" and any(.[]; keys == ["secret"])
          and all(.[]; keys == ["secret"] or calendar_proof_projection)
          and ([ .[] | select(calendar_proof_projection) ] | length) <= 1) ] | length == 1)) |
    ("agent-mail-" + $mode + "-" + $run) as $job |
    (if $mode == "stage" then "agent-rotation-request.json" else "agent-rotation-retirement.json" end) as $input |
    {"platform.devantler.tech/agent-mail-rotation":$rotation,
     "platform.devantler.tech/agent-mail-source-uid":$owner} as $annotations |
    # The worker does not run the serving wrapper that uses the calendar proof.
    (($volumes | map(if .name == "private-inputs"
      then .projected.sources |= (map(select(keys == ["secret"])) +
        [{secret:{name:$job,items:[{key:$input,path:$input}]}}]) else . end)) +
      [{name:"rotation-memory",emptyDir:{medium:"Memory",sizeLimit:"1Mi"}}]) as $jobVolumes |
    {apiVersion:"batch/v1",kind:"Job",metadata:{name:$job,namespace:"private-mail",annotations:$annotations},
     spec:{backoffLimit:0,parallelism:1,completions:1,activeDeadlineSeconds:420,ttlSecondsAfterFinished:600,
       template:{metadata:{annotations:$annotations,labels:{"platform.devantler.tech/agent-mail-rotation-job":"true"}},
         spec:{restartPolicy:"Never",serviceAccountName:.serviceAccountName,automountServiceAccountToken:false,
           imagePullSecrets:(.imagePullSecrets // []),terminationGracePeriodSeconds:60,securityContext:.securityContext,
           volumes:$jobVolumes,
           containers:[($configure | {name:$mode,image,imagePullPolicy,resources,securityContext,
               command:["/bin/bash","--noprofile","--norc","-euo","pipefail","-c"],
               args:([$worker,"agent-mail-rotation",$mode] + .args),
               volumeMounts:(.volumeMounts + [{name:"rotation-memory",mountPath:"/run"}])})]}}}}
  ' 2>/dev/null || refuse
