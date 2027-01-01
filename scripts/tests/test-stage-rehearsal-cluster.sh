#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/../.."
scratch=$(mktemp -d)
trap 'rm -rf -- "$scratch"' EXIT
export RUNNER_TEMP="$scratch"
export GITHUB_RUN_ID=12345678 GITHUB_RUN_ATTEMPT=1

upgrade=$(bash scripts/prepare-stage-rehearsal-cluster.sh upgrade 203.0.113.1)
fresh=$(bash scripts/prepare-stage-rehearsal-cluster.sh fresh 203.0.113.1)
export WORK_DIR="$upgrade"
export STAGE_NAME=stage-recovery-12345678-1-upgrade
export STAGE_CONTEXT="admin@$STAGE_NAME"
export HCLOUD_TOKEN=offline-test

if bash scripts/prepare-stage-rehearsal-cluster.sh upgrade 0.0.0.0/0 ||
  GITHUB_RUN_ID=abc bash scripts/prepare-stage-rehearsal-cluster.sh upgrade 203.0.113.1; then
  echo 'The Stage plan accepted an invalid firewall or run identity.' >&2
  exit 1
fi

yq -o=json "$upgrade/ksail.yaml" | jq -e --arg dir "$upgrade" --arg name "$STAGE_NAME" '
  .metadata.name == $name and (.spec.cluster |
    .distribution == "Talos" and .provider == "Hetzner" and .workers == 3 and .controlPlanes == 1
    and .loadBalancer == "Disabled" and .gitOpsEngine == "None"
    and .connection == {context: ("admin@" + $name), kubeconfig: ($dir + "/kubeconfig.yaml"), timeout: "35m"}
    and (has("autoscaler") or has("localRegistry") | not))
  and .spec.provider.hetzner.allowedCidrs == ["203.0.113.1/32"]
  and .spec.provider.hetzner.networkCidr == "10.70.0.0/16"
' >/dev/null
test "$(yq -r '.spec.provider.hetzner.networkCidr' "$fresh/ksail.yaml")" = 10.71.0.0/16
test "$(yq -r '.resources | length' "$upgrade/k8s/kustomization.yaml")" = 0
for name in drop-generated-kubelet-document enable-longhorn-v2 label-nodes mount-longhorn-data reserve-ephemeral-space reserve-longhorn-data restore-kubelet-defaults; do
  cmp "talos/workers/$name.yaml" "$upgrade/talos/workers/$name.yaml"
done

# A rehearsal checks this pin only after it has created paid servers.
platform_operator=$(yq -er '.spec.ref.tag' k8s/bases/infrastructure/controllers/flux-operator/oci-repository.yaml)
if ! grep -qF "\"\$operator\") != $platform_operator ]]" scripts/start-stage-rehearsal-storage.sh; then
  echo "Pin the Stage Flux Operator chart to $platform_operator, with the digest of that chart." >&2
  exit 1
fi

mkdir "$scratch/bin"
export PATH="$scratch/bin:$PATH"
touch "$upgrade/kubeconfig.yaml"

cat >"$scratch/bin/curl" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
read -r header
[[ "$header" == 'Authorization: Bearer offline-test' &&
  ${*: -1} == "api.hetzner.cloud/v1/servers?per_page=5&label_selector=ksail.owned%3Dtrue%2Cksail.cluster.name%3D$STAGE_NAME" ]]
jq -n --arg name "$STAGE_NAME" --arg owner "${FIXTURE_PROVIDER_OWNER:-$STAGE_NAME}" '
  {servers: [range(1;5) as $id |
    (if $id == 1 then "control-plane" else "worker" end) as $role |
    (if $id == 1 then "1" else ($id - 1 | tostring) end) as $index |
    {id:$id, name:($name + "-" + $role + "-" + $index), status:"running",
      labels:{"ksail.owned":"true", "ksail.cluster.name":$owner, "ksail.node.type":$role, "ksail.node.index":$index},
      private_net:[{ip:("10.70.0." + ($id | tostring))}],
      public_net:{ipv4:{blocked:false,ip:"203.0.113.2"}}}
  ]}'
EOF

cat >"$scratch/bin/kubectl" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
[[ "$1 $2 $3 $4 $5" == "--kubeconfig $WORK_DIR/kubeconfig.yaml --context $STAGE_CONTEXT --request-timeout=15s" ]]
shift 5
case "$*" in
  "config view -o json")
    jq -n --arg context "$STAGE_CONTEXT" --arg endpoint "${FIXTURE_ENDPOINT:-https://203.0.113.2:6443}" '
      {"current-context":$context, contexts:[{name:$context, context:{cluster:"stage",user:"admin"}}],
        clusters:[{name:"stage", cluster:{server:$endpoint}}], users:[{name:"admin",user:{}}]}'
    ;;
  "get nodes -o json")
    touch "$RUNNER_TEMP/contacted-api"
    jq -n --arg name "$STAGE_NAME" --arg last_state "${FIXTURE_LAST_NODE:-True}" '
      {items: [range(1;5) as $id |
        (if $id == 1 then "control-plane-1" else ("worker-" + ($id - 1 | tostring)) end) as $suffix |
        {metadata:{name:($name + "-" + $suffix),uid:($id | tostring),
          labels:(if $id == 1 then {"node-role.kubernetes.io/control-plane":""} else {} end)},
          spec:{providerID:("hcloud://" + ($id | tostring))},
          status:{addresses:[{type:"InternalIP",address:("10.70.0." + ($id | tostring))}],
            conditions:[{type:"Ready",status:(if $id == 4 then $last_state else "True" end)}]}}
      ]}'
    ;;
  "get namespace kube-system -o json")
    printf '%s\n' '{"metadata":{"uid":"12345678-1234-1234-1234-123456789012"}}'
    ;;
  *) exit 8 ;;
esac
EOF
chmod +x "$scratch/bin/curl" "$scratch/bin/kubectl"

bash scripts/verify-stage-rehearsal-cluster.sh "$upgrade" upgrade | jq -e --arg name "$STAGE_NAME" '
  . == {name:$name,kubeSystemUID:"12345678-1234-1234-1234-123456789012"}
' >/dev/null
rm "$scratch/contacted-api"
if FIXTURE_PROVIDER_OWNER=foreign bash scripts/verify-stage-rehearsal-cluster.sh "$upgrade" upgrade ||
  FIXTURE_ENDPOINT=https://203.0.113.3:6443 bash scripts/verify-stage-rehearsal-cluster.sh "$upgrade" upgrade ||
  [[ -e "$scratch/contacted-api" ]]; then
  echo 'The Stage verifier contacted an unexpected Kubernetes API.' >&2
  exit 1
fi
if FIXTURE_LAST_NODE=False bash scripts/verify-stage-rehearsal-cluster.sh "$upgrade" upgrade ||
  bash scripts/verify-stage-rehearsal-cluster.sh "$upgrade" fresh; then
  echo 'The Stage verifier accepted an unready or foreign cluster.' >&2
  exit 1
fi
echo 'PASS: isolated Stage plans and project-bound cluster ownership'
