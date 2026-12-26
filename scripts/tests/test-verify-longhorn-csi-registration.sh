#!/usr/bin/env bash
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

yq -o=json '.runs.steps' "$root/.github/actions/deploy-prod/action.yml" |
  jq -e '
    to_entries as $steps |
    [$steps[] | select(.value.id == "wait_flux_revision")] as $reconcile |
    [$steps[] | select(.value.run == "bash scripts/verify-longhorn-csi-registration.sh")] as $guard |
    ($reconcile | length) == 1 and ($guard | length) == 1 and $reconcile[0].key < $guard[0].key and
    $guard[0].value.if == null and $guard[0].value."continue-on-error" == null
  ' >/dev/null

# The verifier runs after production has moved, so it must accept the tag this
# checkout deploys, not a tag copied here.
LONGHORN_IMAGE="$(yq -er '
  .patches[].patch | from_yaml | select(tag == "!!map") |
  .spec.values.image.longhorn.manager | .registry + "/" + .repository + ":" + .tag
' "$root/k8s/bases/components/longhorn-platform-runtime/kustomization.yaml")"
export LONGHORN_IMAGE

cat >"$work/kubectl" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
image="$LONGHORN_IMAGE"
case " $* " in
  *" get helmrelease longhorn "*)
    if [[ "$FIXTURE" == stock ]]; then
      jq -n '{spec:{chart:{spec:{chart:"longhorn"}}}}'
      exit
    fi
    jq -n --arg tag "${image##*:v}" '
      {metadata:{uid:"release",generation:2},status:{observedGeneration:2,conditions:[{type:"Ready",status:"True"}]},
       spec:{chartRef:{kind:"OCIRepository",name:"longhorn-platform"},values:{image:{longhorn:{manager:{
         registry:"ghcr.io",repository:"devantler-tech/platform-longhorn-manager",tag:("v"+$tag)}}}}}}'
    ;;
  *" get daemonset longhorn-csi-plugin "*)
    root=0
    [[ "$FIXTURE" != nonroot ]] || root=65532
    jq -n --arg image "$image" --argjson root "$root" '
      {metadata:{uid:"driver",generation:3},status:{observedGeneration:3,desiredNumberScheduled:2,
       numberReady:2,numberAvailable:2,updatedNumberScheduled:2},spec:{template:{spec:{containers:[
        {name:"longhorn-csi-plugin",image:$image,securityContext:{runAsUser:$root,runAsGroup:$root}}]}}}}'
    ;;
  *" get pods "*)
    jq -n --arg image "$image" --arg fixture "$FIXTURE" '
      ($image | split("@")) as [$tag, $digest] |
      ($tag | split(":")[0]) as $repo |
      {items:[range(1;3) as $n|{metadata:{ownerReferences:[{kind:"DaemonSet",uid:"driver",controller:true}]},
        spec:{nodeName:("worker-"+($n|tostring)),containers:[{name:"longhorn-csi-plugin",image:(if $fixture=="wrong-pod-image" then $tag else $image end),
          securityContext:{runAsUser:(if $fixture=="pod-nonroot" then 65532 else 0 end),runAsGroup:0}}]},
        status:{phase:"Running",containerStatuses:[
          {name:"longhorn-csi-plugin",image:$tag, imageID:
            (if $fixture=="wrong-image" then $repo+"@sha256:"+("f"*64)
             elif $fixture=="missing-image-id" then null
             elif $fixture=="runtime-image-id" then "containerd://"+$digest
             elif $fixture=="pullable-image-id" then "docker-pullable://"+$repo+"@"+$digest
             else $repo+"@"+$digest end),
           ready:($fixture!="crash"),state:{running:{}}},
          {name:"node-driver-registrar",ready:true,state:{running:{}}}]}}]}'
    ;;
  *" get csinodes.storage.k8s.io "*)
    jq -n --arg fixture "$FIXTURE" '
      {items:[range(1;3) as $n|("worker-"+($n|tostring)) as $node|
        {metadata:{name:$node},spec:{drivers:(if $fixture=="missing" and $n==2 then []
          else [{name:"driver.longhorn.io",nodeID:$node}] end)}}]}'
    ;;
  *) exit 2 ;;
esac
STUB
cat >"$work/sleep" <<'STUB'
#!/usr/bin/env bash
exit 0
STUB
chmod +x "$work/kubectl" "$work/sleep"
export PATH="${work}:$PATH"

FIXTURE=stock bash "$root/scripts/verify-longhorn-csi-registration.sh"
for fixture in healthy runtime-image-id pullable-image-id; do
  output="$(FIXTURE="$fixture" bash "$root/scripts/verify-longhorn-csi-registration.sh")"
  [[ "$output" == 'Longhorn CSI is Ready and registered on 2 worker nodes.' ]]
done
for fixture in missing wrong-image wrong-pod-image missing-image-id crash nonroot pod-nonroot; do
  if FIXTURE="$fixture" bash "$root/scripts/verify-longhorn-csi-registration.sh" >"$work/$fixture.log" 2>&1; then
    printf 'Accepted the invalid Longhorn CSI fixture %s\n' "$fixture" >&2
    exit 1
  fi
  grep -Fq 'Longhorn CSI registration is unverified' "$work/$fixture.log"
done
