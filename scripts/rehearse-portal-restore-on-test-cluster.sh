#!/usr/bin/env bash
# Rehearse the protected portal restore on a throwaway cluster inside this
# runner, while busy programs compete for its processors.
#
# It runs the protected workflow's own steps, read from the workflow file, with
# the real program and images and fictional data. It needs no secret and cannot
# reach production. Stand-ins replace what only production has: the removal
# journal's storage, the session issuer, and GitHub's answers about the issuer.
set -euo pipefail
umask 077

[[ ${GITHUB_ACTIONS:-} == true && ${RUNNER_TEMP:-} == /* && ${GITHUB_RUN_ID:-} =~ ^[0-9]+$ ]] || {
  printf '%s\n' 'Run this only inside a GitHub Actions runner.' >&2
  exit 2
}

readonly cluster=portal-rehearsal
readonly controllers=k8s/bases/infrastructure/controllers
readonly workflow=.github/workflows/verify-paired-portal-restore-fixture.yaml
readonly work="$RUNNER_TEMP"
readonly test_ca="$work/test-ca"
readonly journal_account=0123456789abcdef0123456789abcdef
readonly journal_bucket=fictional-removal-journal
readonly journal_host="$journal_account.eu.r2.cloudflarestorage.com"
readonly restore_namespace="portal-recovery-$GITHUB_RUN_ID"
# The program only ever sees the cluster created here.
export HOME="$work/home" KUBECONFIG="$work/home/.kube/config"
mkdir -p "$HOME/.kube" "$test_ca" "$work/shims"
export DOCKER_CONFIG="$work/paired-registry"
# The program and the workflow's scripts accept only the protected invocation.
export GITHUB_EVENT_NAME=workflow_dispatch GITHUB_REF=refs/heads/main GITHUB_REF_PROTECTED=true GITHUB_RUN_ATTEMPT=1
export GITHUB_WORKFLOW_REF="devantler-tech/platform/$workflow@refs/heads/main"
PORTAL_RESTORE_CONFIRM=$(yq -e '.jobs[].env.PORTAL_RESTORE_CONFIRM' "$workflow")
PORTAL_PAIRED_POSTGRES_IMAGE=$(yq -e '.jobs[].env.PORTAL_PAIRED_POSTGRES_IMAGE' "$workflow")
export PORTAL_RESTORE_CONFIRM PORTAL_PAIRED_POSTGRES_IMAGE ISSUE_JOURNAL_SESSIONS=true
export RELEASE_VERSION=$PORTAL_PAIRED_RELEASE_VERSION RELEASE_SOURCE=$PORTAL_PAIRED_RELEASE_SOURCE EXPECTED_HEAD=$GITHUB_SHA

scope() { printf '%s' "$journal_account/$1" | sha256sum | cut -d' ' -f1; }
PORTAL_PAIRED_JOURNAL_BUCKET_SCOPE=$(scope "$journal_bucket")
PORTAL_PAIRED_JOURNAL_CONTROL_SCOPE=$(scope portal-rehearsal-control)
export PORTAL_PAIRED_JOURNAL_BUCKET_SCOPE PORTAL_PAIRED_JOURNAL_CONTROL_SCOPE
export JOURNAL_BUCKET_SCOPE=$PORTAL_PAIRED_JOURNAL_BUCKET_SCOPE JOURNAL_CONTROL_SCOPE=$PORTAL_PAIRED_JOURNAL_CONTROL_SCOPE

report() {
  local rc=$?
  if ((rc != 0)); then
    kubectl get pods -A -o wide || true
    kubectl get events -n "$restore_namespace" --sort-by=.lastTimestamp | tail -60 || true
    kubectl get ciliumnetworkpolicies,networkpolicies -A || true
    kubectl get clusters.postgresql.cnpg.io -A -o wide || true
    docker logs portal-journal 2>&1 | tail -20 || true
    kubectl logs -n "$restore_namespace" job/replay-customer-removals --tail=20 || true
    kubectl -n cnpg-system logs deployment/cloudnative-pg --tail=8 | cut -c1-400 || true
  fi
  docker rm -f portal-journal >/dev/null 2>&1 || true
  kind delete cluster --name "$cluster" >/dev/null 2>&1 || true
  exit "$rc"
}
trap report EXIT

step() {
  local name=$1 began=$SECONDS
  shift
  printf '==> %s\n' "$name"
  "$@"
  printf '    done in %ss\n' "$((SECONDS - began))"
}

# Run one step exactly as the protected workflow does.
workflow_step() {
  local name=$1 script="$work/workflow-step.sh"
  step=$name yq -e '[.jobs[].steps[] | select(.name == strenv(step))] | select(length == 1) | .[0].run' "$workflow" >"$script"
  # An expression would need GitHub, so it must not be in a step's commands.
  # shellcheck disable=SC2016
  [[ $(<"$script") != *'${{'* ]]
  bash --noprofile --norc -eo pipefail "$script"
}

# Give the journal's stand-in a certificate that this runner and the throwaway
# cluster trust, next to the public ones.
prepare_trust() {
  openssl req -x509 -nodes -days 1 -newkey rsa:2048 -subj "/CN=Throwaway rehearsal CA" \
    -keyout "$test_ca/ca.key" -out "$test_ca/ca.crt" 2>/dev/null
  openssl req -new -nodes -newkey rsa:2048 -subj "/CN=portal-journal" \
    -keyout "$test_ca/tls.key" -out "$test_ca/tls.csr" 2>/dev/null
  openssl x509 -req -days 1 -in "$test_ca/tls.csr" -CA "$test_ca/ca.crt" -CAkey "$test_ca/ca.key" -set_serial 1 \
    -extfile <(printf 'subjectAltName=DNS:%s\nextendedKeyUsage=serverAuth\n' "$journal_host") -out "$test_ca/tls.crt" 2>/dev/null
  mkdir "$test_ca/bundle"
  cat /etc/ssl/certs/ca-certificates.crt "$test_ca/ca.crt" >"$test_ca/bundle/ca-certificates.crt"
  chmod 755 "$test_ca/bundle"
  chmod 644 "$test_ca/bundle/ca-certificates.crt"
  export SSL_CERT_FILE="$test_ca/bundle/ca-certificates.crt"
}

# Every container of the node gets the extended list of trusted certificates
# from the runtime, so the program's own manifests stay as they are.
trust_in_cluster() {
  docker exec "$cluster-control-plane" cat /etc/containerd/cri-base.json |
    jq '.mounts += [{destination: "/etc/ssl/certs/ca-certificates.crt", type: "bind",
      source: "/etc/test-ca/ca-certificates.crt", options: ["bind", "ro"]}]' >"$work/cri-base.json"
  docker exec -i "$cluster-control-plane" sh -c 'cat >/etc/containerd/cri-base.json' <"$work/cri-base.json"
  docker exec "$cluster-control-plane" systemctl restart containerd
}

# Install a controller from the chart version this repository deploys.
install_controller() {
  local name=$1 namespace=$2 url version
  shift 2
  url=$(yq '.spec.url' "$controllers/$name/helm-repository.yaml")
  version=$(yq '.spec.chart.spec.version' "$controllers/$name/helm-release.yaml")
  helm install "$name" "$name" --repo "$url" --version "$version" --namespace "$namespace" --create-namespace \
    --wait --timeout 6m "$@" >/dev/null
}

start_cluster() {
  kind create cluster --name "$cluster" --kubeconfig "$KUBECONFIG" --config - <<YAML
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
networking:
  disableDefaultCNI: true
  kubeProxyMode: none
nodes:
  - role: control-plane
    labels:
      platform.devantler.tech/baseline-worker: "true"
    extraMounts:
      - hostPath: $test_ca/bundle
        containerPath: /etc/test-ca
        readOnly: true
YAML
  trust_in_cluster
  # The program names its cluster "admin@prod". Only this file, inside this
  # runner, gives the throwaway cluster that name, and only on this machine.
  [[ $(kubectl config view --minify -o 'jsonpath={.clusters[0].cluster.server}') == https://127.0.0.1:* ]]
  kubectl config rename-context "kind-$cluster" admin@prod
  install_controller cilium kube-system \
    --set kubeProxyReplacement=true --set "k8sServiceHost=$cluster-control-plane" --set k8sServicePort=6443 \
    --set ipam.mode=kubernetes --set operator.replicas=1 --set hubble.enabled=true
  kubectl wait --for=condition=Ready node --all --timeout=3m
  # The restore uses this storage class; the runner's own disk stands in for it.
  kubectl -n local-path-storage set env deployment/local-path-provisioner PROVISIONER_NAME=csi.hetzner.cloud
  kubectl -n local-path-storage rollout status deployment/local-path-provisioner --timeout=3m
  kubectl create -f - <<YAML
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: hcloud
provisioner: csi.hetzner.cloud
reclaimPolicy: Delete
volumeBindingMode: WaitForFirstConsumer
---
apiVersion: scheduling.k8s.io/v1
kind: PriorityClass
metadata:
  name: hcloud-volume-workload
value: 1000
YAML
  install_controller cloudnative-pg cnpg-system
  yq '.spec.values | {"admissionController": {"rbac": .admissionController.rbac}, "backgroundController": {"rbac": .backgroundController.rbac}}' \
    "$controllers/kyverno/helm-release.yaml" >"$work/kyverno.yaml"
  install_controller kyverno kyverno --values "$work/kyverno.yaml"
  # Every namespace gets the platform's own default network rules. The
  # controllers above bring no rules of their own here, so they are left out.
  yq '.spec.matchConditions[0].expression |= sub("\"kube-public\"", "\"kube-public\", \"cnpg-system\", \"kyverno\", \"local-path-storage\", \"default\"")' \
    k8s/bases/infrastructure/cluster-policies/best-practices/add-default-deny.yaml >"$work/default-deny.yaml"
  grep -q '"kube-public", "cnpg-system", "kyverno"' "$work/default-deny.yaml"
  # The policy engine reports ready shortly before its webhook can be reached.
  for attempt in {1..12}; do
    if kubectl apply -f "$work/default-deny.yaml"; then break; fi
    [[ $attempt != 12 ]]
    sleep 5
  done
  kubectl wait --for=jsonpath='{.status.conditionStatus.ready}'=true generatingpolicy/add-default-deny --timeout=2m
}

# Twice as many endless loops as processors, with twenty times the provider's
# reserved share: each restored service keeps little more than it reserves.
start_competition() {
  local cores
  cores=$(nproc)
  kubectl create deployment busy --image=docker.io/library/busybox:1.37.0 --replicas=1 -- \
    sh -c "i=0; while [ \$i -lt $((2 * cores)) ]; do (while :; do :; done) & i=\$((i+1)); done; wait"
  kubectl set resources deployment/busy --requests=cpu=2
  kubectl rollout status deployment/busy --timeout=3m
}

create_namespace() {
  export GITHUB_OUTPUT="$work/outputs"
  : >"$GITHUB_OUTPUT"
  workflow_step 'Record a cleanup marker before requesting the namespace'
  PORTAL_PAIRED_NAMESPACE_MARKER=$(sed -n 's/^marker=//p' "$GITHUB_OUTPUT")
  export PORTAL_PAIRED_NAMESPACE_MARKER
  workflow_step 'Create the disposable namespace and record its UID'
  PORTAL_PAIRED_NAMESPACE_UID=$(sed -n 's/^uid=//p' "$GITHUB_OUTPUT")
  export PORTAL_PAIRED_NAMESPACE_UID
}

# Answer at the journal's real address, but only inside this runner.
start_journal() {
  local address
  CGO_ENABLED=0 go build -o "$test_ca/portal-journal" ./scripts/portal-journal-stand-in
  docker run --detach --name portal-journal --network kind --user "$(id -u):$(id -g)" --volume "$test_ca:/journal:ro" \
    gcr.io/distroless/static-debian13@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5 \
    /journal/portal-journal -bucket "$journal_bucket" -prefix "account-deletion/v1/$restore_namespace/" \
    -writer-session fictional-writer-session -reader-session fictional-reader-session \
    -certificate /journal/tls.crt -key /journal/tls.key >/dev/null
  address=$(docker inspect --format '{{.NetworkSettings.Networks.kind.IPAddress}}' portal-journal)
  [[ $address =~ ^[0-9.]+$ ]]
  printf '%s %s\n' "$address" "$journal_host" | sudo tee -a /etc/hosts >/dev/null
  kubectl -n kube-system get configmap coredns -o json |
    hosts="$address $journal_host" jq '.data.Corefile |= sub("(?<indent> *)forward "; "\(.indent)hosts {\n\(.indent)   \(env.hosts)\n\(.indent)   fallthrough\n\(.indent)}\n\(.indent)forward ")' |
    kubectl replace -f -
  [[ $(kubectl -n kube-system get configmap coredns -o jsonpath='{.data.Corefile}') == *"$journal_host"* ]]
  kubectl -n kube-system rollout restart deployment/coredns
  kubectl -n kube-system rollout status deployment/coredns --timeout=3m
  # The workflow writes the fictional removal from a plain container.
  cat >"$work/shims/docker" <<SHIM
#!/usr/bin/env bash
if [[ \$1 == run && \$* == *--seed-paired-removal-fixture-projection=* ]]; then
  shift
  set -- run --network kind --add-host "$journal_host:$address" \\
    --mount "type=bind,src=$SSL_CERT_FILE,dst=/etc/ssl/certs/ca-certificates.crt,readonly" "\$@"
fi
exec "$(command -v docker)" "\$@"
SHIM
  chmod 700 "$work/shims/docker"
}

# Exchange the sessions through the workflow's own script and the issuer's own
# rules. Only GitHub's answers and Cloudflare's credentials are made up.
exchange_sessions() {
  local handoff="$work/paired-fixture-sessions" issuer="$work/issuer" source="$work/issuer-source"
  export GH_TOKEN ISSUER_RUN=9876543210 ISSUER_HEAD
  GH_TOKEN="ghs_$(printf '%040d' 0)"
  git clone --quiet --depth 1 https://github.com/devantler-tech/cloudflare "$source"
  ISSUER_HEAD=$(git -C "$source" rev-parse HEAD)
  mkdir "$issuer"
  cat >"$work/shims/gh" <<'SHIM'
#!/usr/bin/env bash
set -euo pipefail
issuer="$RUNNER_TEMP/issuer"
case "$*" in
  *'--method POST repos/devantler-tech/cloudflare/actions/workflows/portal-rehearsal-session-issuer.yaml/dispatches '*"inputs[platform_run]=$GITHUB_RUN_ID"*)
    jq -n --arg run "$ISSUER_RUN" '{workflow_run_id: ($run | tonumber)}' ;;
  *"repos/devantler-tech/cloudflare/actions/runs/$ISSUER_RUN")
    jq -n --arg run "$ISSUER_RUN" --arg head "$ISSUER_HEAD" --argjson done "$([[ -f $issuer/sessions.zip ]] && echo true || echo false)" '
      {id: ($run | tonumber), repository: {full_name: "devantler-tech/cloudflare", id: 1367177154}, head_branch: "main",
       path: ".github/workflows/portal-rehearsal-session-issuer.yaml", event: "workflow_dispatch", run_attempt: 1,
       actor: {type: "Bot", login: "botantler-1[bot]", id: 185060876}, head_sha: $head,
       status: (if $done then "completed" else "in_progress" end), conclusion: (if $done then "success" else null end)} |
      .head_repository = .repository' ;;
  *"repos/devantler-tech/cloudflare/actions/runs/$ISSUER_RUN/artifacts?"*)
    digest=$(sha256sum "$issuer/sessions.zip")
    jq -n --arg run "$ISSUER_RUN" --arg head "$ISSUER_HEAD" --arg digest "sha256:${digest%% *}" \
      --argjson size "$(wc -c <"$issuer/sessions.zip")" '
      {total_count: 1, artifacts: [{id: 1234567890, name: "portal-rehearsal-encrypted-sessions", expired: false,
        size_in_bytes: $size, digest: $digest, workflow_run: {id: ($run | tonumber), head_sha: $head,
        repository_id: 1367177154, head_repository_id: 1367177154}}]}' ;;
  *) printf 'Unexpected gh call: %s\n' "$*" >&2; exit 1 ;;
esac
SHIM
  cat >"$work/shims/curl" <<'SHIM'
#!/usr/bin/env bash
set -euo pipefail
configuration=$(cat)
if [[ $* == *'--url https://api.github.com/repos/devantler-tech/cloudflare/actions/artifacts/1234567890/zip' ]]; then
  printf '302 https://fictional.blob.core.windows.net/sessions'
elif [[ $configuration == 'url = "https://fictional.blob.core.windows.net/sessions"' ]]; then
  while [[ $1 != --output ]]; do shift; done
  cp "$RUNNER_TEMP/issuer/sessions.zip" "$2"
else
  exit 1
fi
SHIM
  chmod 700 "$work/shims/gh" "$work/shims/curl"
  PATH="$work/shims:$PATH" workflow_step 'Request journal sessions for this held fixture'
  issue_sessions "$handoff/authorization.json" "$issuer"
  PATH="$work/shims:$PATH" workflow_step 'Verify and receive the encrypted sessions'
}

issue_sessions() (
  local authorization=$1 issuer=$2 role token platform_head=$GITHUB_SHA
  # shellcheck source=/dev/null disable=SC2154
  source "$work/issuer-source/scripts/portal-rehearsal-session-common.shlib"
  rehearsal_authorization "$authorization" "$GITHUB_RUN_ID" "$platform_head" "$ISSUER_RUN"
  for role in writer reader; do
    token="fictional-$role-session"
    jq -n --arg key "$(printf parent | md5sum | cut -d' ' -f1)" --arg secret "$(printf '%s' "$role" | sha256sum | cut -d' ' -f1)" \
      --arg token "$token" '{success: true, errors: [], result: {accessKeyId: $key, secretAccessKey: $secret, sessionToken: $token}}' \
      >"$issuer/$role.json"
  done
  # shellcheck disable=SC2154
  GITHUB_SHA=$ISSUER_HEAD rehearsal_session_bundle "$issuer/writer.json" "$issuer/reader.json" \
    "$(jq -nr --argjson ttl "$rehearsal_session_seconds" '(now | floor) + $ttl | todateiso8601')" "$authorization" \
    "$(sha256sum "$authorization" | cut -d' ' -f1)" "$journal_account" "$journal_bucket" "$rehearsal_control_bucket" |
    age -r "$(jq -er .recipient "$authorization")" -o "$issuer/portal-rehearsal-sessions.age"
  cd "$issuer"
  zip -q sessions.tmp.zip portal-rehearsal-sessions.age
  mv sessions.tmp.zip sessions.zip
)

replay_and_sign_in() {
  PATH="$work/shims:$PATH" workflow_step 'Seed the fictional removal and verify sign-in after replay'
  jq '{removedRejected, controlWorkspace, operatorAccessDenied, resealed}' "$work/paired-fixture-removal-proof.json"
}

install_age() {
  export GITHUB_PATH="$work/added-path"
  workflow_step 'Set up age for issued journal sessions'
  PATH="$(<"$GITHUB_PATH"):$PATH"
  age --version
}

# Three failed checks take a service out of use. Refused connections are normal
# while it starts, but three timeouts mean the check itself is too slow.
health_check_failures() {
  local failures
  failures=$(kubectl get events -n "$restore_namespace" --field-selector reason=Unhealthy -o json |
    jq -r '.items[] | "\(.count // 1) \(.involvedObject.name): \(.message)"')
  printf '%s\n' "$failures"
  if awk 'tolower($0) ~ /timed out|timeout|deadline exceeded/ && $1 >= 3 { slow = 1 } END { exit !slow }' <<<"$failures"; then
    printf '%s\n' 'A health check is too slow for busy processors.' >&2
    return 1
  fi
}

name='Require first attempt and exact release inputs'
step "$name" workflow_step "$name"
step 'Trust the stand-in for the journal' prepare_trust
step 'Install the encryption tool' install_age
for name in 'Verify the published portal image and manifests' 'Prepare both fictional backups inside the runner'; do
  step "$name" workflow_step "$name"
done
step 'Start the throwaway cluster' start_cluster
step 'Start the stand-in for the journal' start_journal
step 'Create the disposable namespace' create_namespace
for name in 'Hold both private databases and verify their exact Ready revisions' \
  'Import both archives under the hold and verify workspace membership'; do
  step "$name" workflow_step "$name"
done
step 'Keep the processors busy' start_competition
for name in 'Start and verify the restored identity provider under the hold' \
  'Start the signed customer grant guard on its private HTTPS service' \
  'Start and verify the private sign-in broker under the hold' \
  'Start the signed portal behind the hold' \
  'Verify the private HTTPS gateway without opening client access' \
  'Observe denied connections to each private sign-in listener'; do
  step "$name" workflow_step "$name"
done
step 'Exchange the journal sessions' exchange_sessions
step 'Seed the fictional removal and verify sign-in after replay' replay_and_sign_in
step 'Show every failed health check' health_check_failures
step 'Clean up as the rehearsal does' workflow_step 'Verify temporary namespace, reader and volume cleanup'
for name in 'Erase the runner backups and fixture credentials' 'Record the isolated fixture result'; do
  step "$name" workflow_step "$name"
done
printf '%s\n' 'PORTAL_RESTORE_TEST_CLUSTER=PASSED'
