#!/usr/bin/env bash
# Evaluate the retirement fence in the real pinned Kyverno admission engine, with distinct
# old and new objects and the Namespace lookup. No Kubernetes connection or credentials.
# The decisions are those of the ClusterPolicy these policies replaced.
set -euo pipefail
repo_root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
cd "$repo_root"
policies="${1:-k8s/bases/infrastructure/cluster-policies/best-practices}"
policies=$(cd "$policies" && pwd)
scratch=$(mktemp -d)
trap 'rm -rf "$scratch"' EXIT
fail() {
  printf 'ARC retirement admission: FAIL %s\n' "$1" >&2
  exit 1
}
rules=(fence-pool-retirement fence-scale-set-retirement fence-listener-retirement fence-retired-listener-pod
  fence-credential-recreation fence-retired-secret preserve-retirement-journal preserve-retiring-namespace)
files=()
for rule in "${rules[@]}"; do
  file="$policies/restrict-arc-retirement-$rule.yaml"
  [[ -f "$file" ]] || fail "missing-policy $rule"
  yq -o=json '.' "$file" | jq -e --arg rule "$rule" '
    .kind == "ValidatingPolicy" and .metadata.name == "restrict-arc-retirement-" + $rule and
    .spec.failurePolicy == "Fail" and .spec.validationActions == ["Deny"] and
    .spec.evaluation == {background:{enabled:false}} and
    (.spec.validations | length > 0 and all(.message | startswith($rule + ": ")))
  ' >/dev/null || fail "enforcement $rule"
  files+=("$file")
done
GITHUB_OUTPUT="$scratch/version" bash .github/scripts/kyverno-version.sh
engine_version="$(cd scripts/tests/tenant-webapp-admission && go list -m -f '{{.Version}}' github.com/kyverno/kyverno)"
[[ "$(<"$scratch/version")" == "release=$engine_version" ]] || fail 'engine does not match reviewed CLI pin'

jq -n '{apiVersion:"helm.toolkit.fluxcd.io/v2",kind:"HelmRelease",
  metadata:{name:"platform-runners",namespace:"arc-runners"},
  spec:{suspend:false,values:{minRunners:0,maxRunners:0}}}' >"$scratch/base.json"
cases=0
# run_case <name> <operation> <journal> <change> <expected> [rule] [old fields] [groups]
# journal: the annotation's text, "missing" for a Namespace without it, or 403, 404 or 500 for a
# failed read. expected: pass, fail or error from the rule; skip where a condition leaves the
# object alone; excluded where the rule does not cover the request at all.
run_case() {
  local name=$1 operation=$2 flag=$3 change=$4 expected=$5
  local rule=${6:-fence-pool-retirement} old=${7:-'{}'} groups=${8:-'["system:serviceaccounts:flux-system"]'}
  if [[ "$flag" == owned ]]; then flag='{"phase":"fenced"}'; fi
  jq -c --arg name "$name" --arg op "$operation" --arg flag "$flag" --arg expected "$expected" --arg rule "$rule" \
    --argjson old "$old" --argjson groups "$groups" "$change"' | . as $object |
    (if $old == {} then $object else ($object | del(.spec, .metadata.annotations)) * $old end) as $previous | {
    label: $name, policy: ("restrict-arc-retirement-" + $rule), actor: "fixture", groups: $groups, operation: $op,
    object: (if $op == "DELETE" then null else $object end),
    oldObject: (if $op == "CREATE" then null else $previous end),
    lookupFailure: ({"403":"forbidden","500":"servererror"}[$flag] // ""),
    lookups: (if $flag | IN("403","404","500") then [] else [{apiVersion:"v1",kind:"Namespace",metadata:({name:"arc-runners",uid:"ns-1"} +
      (if $flag == "missing" then {} else {annotations:{"platform.devantler.tech/arc-retirement":$flag}} end))}] end),
    expected: $expected}' "$scratch/base.json" >>"$scratch/controls.jsonl"
  cases=$((cases + 1))
}
run_case recreate-zero CREATE owned '.' fail
run_case recreate-active CREATE owned '.spec.values.maxRunners=1' fail
run_case empty-journal CREATE '' '.' fail
run_case malformed-journal CREATE '{not-json' '.' error
run_case reopen-admission UPDATE owned '.spec.values.maxRunners=1' fail
run_case unchanged-existing-violation UPDATE owned '.spec.values.maxRunners=1' fail fence-pool-retirement '{"spec":{"suspend":false,"values":{"minRunners":0,"maxRunners":1}}}'
run_case omitted-maximum UPDATE owned 'del(.spec.values.maxRunners)' fail
run_case omitted-minimum UPDATE owned 'del(.spec.values.minRunners)' fail
run_case raised-minimum UPDATE owned '.spec.values.minRunners=1' fail
run_case suspend-current UPDATE owned '.spec.suspend=true | .spec.values.maxRunners=1' pass
run_case drain-reconciling UPDATE owned '.' pass
run_case ordinary-source CREATE missing '.spec.values.maxRunners=1' pass
run_case forbidden-lookup CREATE 403 '.' error
run_case missing-namespace CREATE 404 '.' error
run_case failed-lookup CREATE 500 '.' error
run_case other-release CREATE owned '.metadata.name="other-release"' skip
run_case other-namespace CREATE owned '.metadata.namespace="other-namespace"' skip
ars='{apiVersion:"actions.github.com/v1alpha1",kind:"AutoscalingRunnerSet",metadata:{name:"platform-linux",namespace:"arc-runners"},spec:{minRunners:0,maxRunners:0}}'
run_case recreate-scale-set CREATE owned "$ars" fail fence-scale-set-retirement
run_case revert-scale-set UPDATE owned "$ars | .spec.maxRunners=1" fail fence-scale-set-retirement
run_case drain-scale-set UPDATE owned "$ars" pass fence-scale-set-retirement
run_case omitted-scale-bound UPDATE owned "$ars | del(.spec.maxRunners)" fail fence-scale-set-retirement
run_case ordinary-scale-set CREATE missing "$ars | .spec.maxRunners=1" pass fence-scale-set-retirement
listener='{apiVersion:"actions.github.com/v1alpha1",kind:"AutoscalingListener",metadata:{name:"platform-linux-listener",namespace:"arc-systems"},spec:{autoscalingRunnerSetNamespace:"arc-runners",autoscalingRunnerSetName:"platform-linux"}}'
run_case create-zero-listener CREATE owned "$listener" pass fence-listener-retirement
run_case create-active-listener CREATE owned "$listener | .spec.maxRunners=1" fail fence-listener-retirement
run_case reopen-listener UPDATE owned "$listener | .spec.maxRunners=1" fail fence-listener-retirement
run_case neighboring-listener CREATE owned "$listener | .spec.autoscalingRunnerSetName=\"other-pool\" | .spec.maxRunners=1" pass fence-listener-retirement
old_listener='{"apiVersion":"actions.github.com/v1alpha1","kind":"AutoscalingListener","metadata":{"name":"platform-linux-listener","namespace":"arc-systems","deletionTimestamp":"2026-10-07T00:00:00Z"},"spec":{"autoscalingRunnerSetNamespace":"arc-runners","autoscalingRunnerSetName":"platform-linux","maxRunners":1}}'
run_case deleting-listener-cleanup UPDATE owned "$listener | .metadata.deletionTimestamp=\"2026-10-07T00:00:00Z\" | .spec.maxRunners=1" pass fence-listener-retirement "$old_listener"
run_case deleting-listener-reopen UPDATE owned "$listener | .metadata.deletionTimestamp=\"2026-10-07T00:00:00Z\" | .spec.maxRunners=2" fail fence-listener-retirement "$old_listener"
listener_pod='{apiVersion:"v1",kind:"Pod",metadata:{name:"listener",namespace:"arc-systems",labels:{"actions.github.com/scale-set-name":"platform-linux","actions.github.com/scale-set-namespace":"arc-runners","app.kubernetes.io/component":"runner-scale-set-listener"}}}'
for phase in uninstalled credential-removing absent restored; do
  run_case "terminal-listener-$phase" CREATE "{\"phase\":\"$phase\"}" "$listener" fail fence-listener-retirement
  run_case "terminal-listener-pod-$phase" CREATE "{\"phase\":\"$phase\"}" "$listener_pod" fail fence-retired-listener-pod
done
run_case drain-listener-pod CREATE '{"phase":"quiescing"}' "$listener_pod" pass fence-retired-listener-pod
run_case neighbor-pool-listener-pod CREATE '{"phase":"restored"}' "$listener_pod | .metadata.labels[\"actions.github.com/scale-set-name\"]=\"neighbor\"" excluded fence-retired-listener-pod
run_case legacy-listener-pod CREATE '{"phase":"restored"}' "$listener_pod | .metadata.labels[\"actions.github.com/scale-set-namespace\"]=\"arc-ksail-analysis\"" excluded fence-retired-listener-pod
run_case runner-job-pod CREATE '{"phase":"restored"}' "$listener_pod | .metadata.namespace=\"arc-runners\" | .metadata.labels[\"app.kubernetes.io/component\"]=\"runner\"" excluded fence-retired-listener-pod
run_case listener-pod-elsewhere CREATE '{"phase":"restored"}' "$listener_pod | .metadata.namespace=\"other-namespace\"" skip fence-retired-listener-pod
eso='{apiVersion:"external-secrets.io/v1",kind:"ExternalSecret",metadata:{name:"arc-github-app",namespace:"arc-runners"},spec:{}}'
run_case recreate-credential CREATE owned "$eso" fail fence-credential-recreation
run_case ordinary-credential CREATE missing "$eso" pass fence-credential-recreation
run_case update-credential UPDATE owned "$eso" pass fence-credential-recreation '{"spec":{}}'
run_case rewrite-credential UPDATE owned "$eso | .spec.target={name:\"other\"}" fail fence-credential-recreation '{"spec":{"target":{"name":"original"}}}'
run_case other-credential CREATE owned "$eso | .metadata.name=\"other-credential\"" skip fence-credential-recreation
secret='{apiVersion:"v1",kind:"Secret",metadata:{name:"arc-github-app",namespace:"arc-runners"}}'
for phase in fenced drained quiescing quiesced uninstalling uninstalled; do
  run_case "finalizer-credential-$phase" CREATE "{\"phase\":\"$phase\"}" "$secret" pass fence-retired-secret
done
for phase in credential-removing absent restored unknown; do
  run_case "late-credential-$phase" CREATE "{\"phase\":\"$phase\"}" "$secret" fail fence-retired-secret
done
run_case ordinary-secret CREATE missing "$secret" pass fence-retired-secret
run_case empty-secret-journal CREATE '' "$secret" fail fence-retired-secret
run_case incomplete-secret-journal CREATE '{}' "$secret" fail fence-retired-secret
run_case malformed-secret-journal CREATE '{broken' "$secret" error fence-retired-secret
run_case secret-update UPDATE '{"phase":"absent"}' "$secret" excluded fence-retired-secret
run_case neighboring-secret CREATE '{"phase":"absent"}' "$secret | .metadata.name=\"other-secret\"" skip fence-retired-secret
ns='{apiVersion:"v1",kind:"Namespace",metadata:{name:"arc-runners",annotations:{"platform.devantler.tech/arc-retirement":""}}}'
old='{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"arc-runners","annotations":{"platform.devantler.tech/arc-retirement":""}}}'
run_case preserve-empty-journal UPDATE owned "$ns" pass preserve-retirement-journal "$old"
run_case remove-empty-journal UPDATE owned "$ns | .metadata.annotations={}" fail preserve-retirement-journal "$old"
run_case change-journal UPDATE owned "$ns | .metadata.annotations[\"platform.devantler.tech/arc-retirement\"]=\"changed\"" fail preserve-retirement-journal "$old"
run_case plant-journal UPDATE owned "$ns" fail preserve-retirement-journal '{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"arc-runners","annotations":null}}'
run_case admin-clear-journal UPDATE owned "$ns | .metadata.annotations={}" pass preserve-retirement-journal "$old" '["system:masters"]'
run_case neighboring-namespace UPDATE owned "$ns | .metadata.name=\"other-namespace\" | .metadata.annotations={}" skip preserve-retirement-journal "$old"
run_case delete-retiring-namespace DELETE owned "$ns" fail preserve-retiring-namespace "$old"
run_case delete-unfenced-namespace DELETE missing "$ns | .metadata.annotations={}" pass preserve-retiring-namespace '{}'
# The prepared opening gate never allows one-capacity CREATE, and binds every
# active UPDATE to the already proved zero object. Exact noncapacity specs remain
# part of the gate even when the source authorizes one slot.
baseline=$(jq -cn '{phase:"baseline",namespaceUID:"ns-1",baseline:{version:1,maximum:0,sourceSHA:("b"*40),digest:("sha256:"+("c"*64)),hrUID:"",arsUID:"",esoUID:"",hrSpec0:{suspend:false,values:{minRunners:0,maxRunners:0}},arsSpec0:{minRunners:0,maxRunners:0},esoSpec:{}}}')
run_case baseline-zero-release CREATE "$baseline" '.' pass
run_case baseline-active-create CREATE "$baseline" '.spec.values.maxRunners=1' fail
run_case baseline-changed-spec CREATE "$baseline" '.spec.values.image="other"' fail
run_case baseline-zero-set CREATE "$baseline" "$ars" pass fence-scale-set-retirement
run_case baseline-zero-credential CREATE "$baseline" "$eso" pass fence-credential-recreation
run_case baseline-credential-drift CREATE "$baseline" "$eso | .spec.target={name:\"other\"}" fail fence-credential-recreation
run_case baseline-listener-pod CREATE "$baseline" "$listener_pod" pass fence-retired-listener-pod
run_case baseline-secret CREATE "$baseline" "$secret" pass fence-retired-secret
active=$(jq -c '.baseline.maximum=1 | .baseline.hrUID="hr-1" | .baseline.arsUID="ars-1" | .baseline.esoUID="eso-1" | .baseline.zeroSource={sha:("d"*40),digest:("sha256:"+("e"*64))}' <<<"$baseline")
run_case baseline-one-never-create CREATE "$active" '.metadata.uid="hr-1" | .spec.values.maxRunners=1' fail
run_case baseline-one-bound-update UPDATE "$active" '.metadata.uid="hr-1" | .spec.values.maxRunners=1' pass
run_case baseline-one-wrong-uid UPDATE "$active" '.metadata.uid="replacement" | .spec.values.maxRunners=1' fail
run_case baseline-one-changed-image UPDATE "$active" '.metadata.uid="hr-1" | .spec.values.maxRunners=1 | .spec.values.image="other"' fail
run_case baseline-one-without-zero UPDATE "$(jq -c 'del(.baseline.zeroSource)' <<<"$active")" '.metadata.uid="hr-1" | .spec.values.maxRunners=1' fail
run_case baseline-one-set-create CREATE "$active" "$ars | .metadata.uid=\"ars-1\" | .spec.maxRunners=1" fail fence-scale-set-retirement
run_case baseline-one-set-update UPDATE "$active" "$ars | .metadata.uid=\"ars-1\" | .spec.maxRunners=1" pass fence-scale-set-retirement
run_case baseline-one-set-replacement UPDATE "$active" "$ars | .metadata.uid=\"replacement\" | .spec.maxRunners=1" fail fence-scale-set-retirement
run_case baseline-namespace-replacement CREATE "$(jq -c '.namespaceUID="replacement"' <<<"$baseline")" '.' fail
run_case baseline-schema-unknown CREATE "$(jq -c '.baseline.version=2' <<<"$baseline")" '.' fail
run_case baseline-corrupt-zero CREATE "$(jq -c '.baseline.hrSpec0.values.maxRunners=1' <<<"$baseline")" '.spec.values.maxRunners=1' fail
# One slot opens only from a complete record, and only with the recorded values.
run_case baseline-one-listener CREATE "$active" "$listener | .spec.maxRunners=1" pass fence-listener-retirement
run_case baseline-one-dropped-value UPDATE "$(jq -c '.baseline.hrSpec0.values.image="i"' <<<"$active")" '.metadata.uid="hr-1" | .spec.values.maxRunners=1' fail
run_case baseline-one-dropped-set-field UPDATE "$(jq -c '.baseline.arsSpec0.template="t"' <<<"$active")" "$ars | .metadata.uid=\"ars-1\" | .spec.maxRunners=1" fail fence-scale-set-retirement
for field in hrUID arsUID esoUID; do
  run_case "baseline-one-unbound-$field" CREATE "$(jq -c --arg field "$field" '.baseline[$field]=""' <<<"$active")" "$listener | .spec.maxRunners=1" fail fence-listener-retirement
done
# A journal that cannot be read refuses the request even where another condition would allow it.
run_case unreadable-journal-zero-listener UPDATE '{broken' "$listener" error fence-listener-retirement
run_case damaged-source-zero-listener UPDATE "$(jq -c '.baseline.sourceSHA=["x"]' <<<"$active")" "$listener" error fence-listener-retirement
run_case damaged-boolean-zero-listener UPDATE "$(jq -c '.baseline.sourceSHA=true' <<<"$active")" "$listener" error fence-listener-retirement
run_case damaged-proof-zero-listener CREATE "$(jq -c '.baseline.zeroSource.digest={a:1}' <<<"$active")" "$listener" error fence-listener-retirement
run_case failed-lookup-zero-listener UPDATE 500 "$listener" error fence-listener-retirement
run_case failed-lookup-neighboring-listener CREATE 500 "$listener | .spec.autoscalingRunnerSetName=\"other-pool\"" error fence-listener-retirement
run_case failed-lookup-listener-pod CREATE 500 "$listener_pod" error fence-retired-listener-pod
run_case failed-lookup-credential UPDATE 403 "$eso" error fence-credential-recreation
run_case failed-lookup-secret CREATE 404 "$secret" error fence-retired-secret
run_case failed-lookup-scale-set UPDATE 500 "$ars" error fence-scale-set-retirement
# An object without a name is matched on the exact generateName only.
run_case generated-secret CREATE '{"phase":"absent"}' "$secret | del(.metadata.name) | .metadata.generateName=\"arc-github-app\"" fail fence-retired-secret
run_case other-generated-secret CREATE '{"phase":"absent"}' "$secret | del(.metadata.name) | .metadata.generateName=\"arc-github-app-\"" skip fence-retired-secret
(
  cd scripts/tests/tenant-webapp-admission
  go test -mod=readonly -count=1 -timeout 60s ./...
  go build -mod=readonly -o "$scratch/admission" .
)
"$scratch/admission" "${files[@]}" <"$scratch/controls.jsonl"
printf 'ARC retirement admission: %s engine cases submitted.\n' "$cases"
