#!/usr/bin/env bash
# Prove with the real production manifests that no hosted project's data can leave Git before
# the customer's 30 days are over, and that ending a project keeps its data (#7926).
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
repo="$work/repo"
tenants="$repo/k8s/bases/apps/tenants"
passed=0

fail() {
  printf 'FAIL %s\n' "$1" >&2
  exit 1
}
days_ago() { # <days>: that day in Denmark
  local at=$(($(date +%s) - $1 * 86400))
  TZ=Europe/Copenhagen date -d "@$at" +%F 2>/dev/null || TZ=Europe/Copenhagen date -r "$at" +%F
}
save() { git -C "$repo" add -A . && git -C "$repo" -c user.name=t -c user.email=t@example.com -c commit.gpgsign=false commit -qm "$1"; }
back() { git -C "$repo" checkout -q -f "$1" && git -C "$repo" clean -qfd; }
guard() { bash "$repo/scripts/guard-hosted-project-removal.sh" "$1" >"$work/out" 2>&1; }
allowed() {
  guard "$1" || {
    cat "$work/out" >&2
    fail "$2"
  }
  passed=$((passed + 1))
  printf 'PASS %s\n' "$2"
}
refused() { # <base> <what> <text>
  ! guard "$1" || fail "$2: went through"
  grep -qF -- "$3" "$work/out" || {
    cat "$work/out" >&2
    fail "$2: refused for another reason"
  }
  passed=$((passed + 1))
  printf 'PASS %s\n' "$2"
}
drop() { # <project>: its directory and its line
  rm -r "${tenants:?}/$1"
  grep -vE "^ *- (\./)?$1/?\$" "$tenants/kustomization.yaml" >"$work/k" && cp "$work/k" "$tenants/kustomization.yaml"
}

mkdir -p "$repo/scripts"
cp -R "$root/k8s" "$root/go.mod" "$root/go.sum" "$repo/"
cp -R "$root/scripts/offboard-hosted-project" "$root/scripts/guard-hosted-project-removal.sh" "$root/scripts/render-hosted-apps.sh" "$repo/scripts/"
printf 'projects: []\n' >"$repo/scripts/offboard-hosted-project/ended.yaml"
git -C "$repo" init -q

# Two made-up projects of the kind a new customer gets, each with a database.
for project in harbour orchard; do
  mkdir "$tenants/$project"
  cat >"$tenants/$project/kustomization.yaml" <<YAML
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - tenant.yaml
  - cluster.yaml
  - object-store.yaml
YAML
  printf 'apiVersion: kro.run/v1alpha1\nkind: Tenant\nmetadata:\n  name: %s\n  namespace: flux-system\nspec:\n  name: %s\n' "$project" "$project" >"$tenants/$project/tenant.yaml"
  bash "$root/scripts/new-hosted-backup.sh" "$project" "$repo" >/dev/null
  mv "$repo/k8s/providers/hetzner/apps/tenants/$project"/*.yaml "$tenants/$project/"
  printf 'apiVersion: postgresql.cnpg.io/v1\nkind: Cluster\nmetadata:\n  name: %s-db\n  namespace: %s\nspec:\n  instances: 1\n' "$project" "$project" >"$tenants/$project/cluster.yaml"
  printf '  - %s/\n' "$project" >>"$tenants/kustomization.yaml"
done
save start
start="$(git -C "$repo" rev-parse HEAD)"
allowed "$start" 'a change that removes nothing'

drop harbour
refused "$start" 'removal without ending the hosting first' 'harbour: this removes its Tenant'
back "$start"
grep -vE '^ *- harbour/$' "$tenants/kustomization.yaml" >"$work/k" && cp "$work/k" "$tenants/kustomization.yaml"
refused "$start" 'dropping only the line that names it' 'harbour: this removes its Cluster'
back "$start"

# Every hosted project that production has today is covered as well.
real=0
for directory in "$root"/k8s/bases/apps/tenants/*/; do
  name="$(basename "$directory")"
  [[ -f "$directory/namespace.yaml" || -f "$directory/tenant.yaml" ]] || continue
  # shellcheck disable=SC2016 # $patch is a key that Kustomize reads, not a variable.
  kubectl kustomize "$repo/k8s/providers/hetzner/apps" |
    PROJECT="$name" yq -N 'select((.kind == "Namespace" and .metadata.name == strenv(PROJECT)) or (.kind == "Tenant" and .spec.name == strenv(PROJECT))) | {"apiVersion": .apiVersion, "kind": .kind, "metadata": {"name": .metadata.name, "namespace": .metadata.namespace}, "$patch": "delete"}' >"$work/patch"
  [[ -s "$work/patch" ]] || fail "$name is not in the rendered apps"
  cp "$work/patch" "$repo/k8s/providers/hetzner/apps/remove.yaml"
  yq -i '.patches += [{"path": "remove.yaml"}]' "$repo/k8s/providers/hetzner/apps/kustomization.yaml"
  refused "$start" "removal of $name" "$name: this removes its"
  back "$start"
  real=$((real + 1))
done
((real >= 4)) || fail "only $real real projects were found"

# Flux fills in the name of the shared bucket. The record holds the real one.
bash "$root/scripts/end-hosted-project.sh" business-site "$(days_ago 5)" "$repo" >/dev/null
yq -i '.resources += ["cilium-network-policy-hosting-ended.yaml"]' "$tenants/business-site/kustomization.yaml"
allowed "$start" 'ending a project with backups in the shared bucket'
grep -qxF "      - s3://platform-backups/cnpg/business-site-portal-db" "$repo/scripts/offboard-hosted-project/ended.yaml" || fail "the record lacks the real name of the shared bucket"
back "$start"

# Ending the hosting keeps every object and adds one policy.
end() { # <days ago>
  bash "$root/scripts/end-hosted-project.sh" harbour "$(days_ago "$1")" "$repo" >/dev/null
  yq -i '.resources += ["cilium-network-policy-hosting-ended.yaml"]' "$tenants/harbour/kustomization.yaml"
}
kubectl kustomize "$repo/k8s/providers/hetzner/apps" >"$work/before"
end 5
allowed "$start" 'ending the hosting'
[[ "$(kubectl kustomize "$repo/k8s/providers/hetzner/apps" | yq -N 'select(.metadata.name == "hosting-ended") | .metadata.annotations["kustomize.toolkit.fluxcd.io/prune"] + " " + .metadata.namespace')" == 'disabled harbour' ]] || fail 'the project comes back online when it leaves Git'
grep -qxF "      - s3://harbour-db-backups/harbour-db" "$repo/scripts/offboard-hosted-project/ended.yaml" || fail "the record lacks the place of the backups"
kubectl kustomize "$repo/k8s/providers/hetzner/apps" | yq -N 'select(.kind != "CiliumNetworkPolicy" or .metadata.name != "hosting-ended")' >"$work/after"
diff <(yq -N '.' "$work/before") "$work/after" >"$work/out" || {
  cat "$work/out" >&2
  fail 'ending the hosting changed something else'
}
! bash "$root/scripts/end-hosted-project.sh" harbour "$(days_ago 5)" "$repo" >/dev/null 2>&1 || fail 'the hosting was ended twice'
save ended
ended="$(git -C "$repo" rev-parse HEAD)"

drop harbour
refused "$ended" 'removal while the customer can still ask for a copy' 'the customer can ask for a copy until'
back "$start"
end 40
drop harbour
refused "$start" 'ending and removing in one change' 'no entry for it'
back "$start"
end 40
save 'ended long ago'
long="$(git -C "$repo" rev-parse HEAD)"
drop harbour
allowed "$long" 'removal after the days are over'
drop orchard
refused "$long" 'taking the other project along' 'orchard: this removes its Tenant'

printf 'All %s cases passed.\n' "$passed"
