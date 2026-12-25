#!/usr/bin/env bash
# Fail if a Flux HelmRelease, Kustomization or OCIRepository lives in a namespace the
# reconciliation Alert does not watch, or if a Crossplane Provider or CloudNativePG
# database is missing from Flux's list of health checks.
#
# notification-controller has NO namespace wildcard: it defaults an omitted
# eventSources[].namespace to the Alert's own namespace and then matches on strict
# equality (internal/server/event_handlers.go):
#
#   if source.Namespace == "" { source.Namespace = alert.Namespace }
#   if event.InvolvedObject.Namespace != source.Namespace || ... { return false }
#
# `name: "*"` wildcards the NAME only. So every namespace holding a watched resource
# has to be listed explicitly in the Alert, and that list drifts the moment someone
# adds one in a new namespace. This applies to BOTH kinds: the cluster Kustomizations
# live in flux-system, but each tenant has its own Kustomization in its own namespace.
#
# An uncovered namespace is invisible: the resource reconciles, fails, rolls back,
# reports Ready — and no alert ever fires. That silent-rollback blindness is exactly
# what the Alert exists to prevent (2026-07-14: ksail-operator sat four releases
# behind for over a day with prod looking green), so drift is a CI failure, not a
# comment.
#
# OCIRepository has the same blindness one step earlier (#5287). A source that refuses
# a release, for example one signed by a publisher the platform does not accept, keeps
# its last verified artifact, so the Kustomization applying it stays Ready and only the
# source itself reports the refusal.

set -euo pipefail

readonly ALERT_FILE="k8s/providers/hetzner/infrastructure/flux-notifications/alert.yaml"
readonly LAYERS=(
  # The cluster overlay: it is where the four Flux Kustomizations that drive every
  # other layer are declared, so leaving it out would make flux-system look like a
  # namespace holding no Kustomization at all.
  "k8s/clusters/prod"
  "k8s/providers/hetzner/bootstrap"
  "k8s/providers/hetzner/infrastructure/controllers"
  "k8s/providers/hetzner/infrastructure"
  "k8s/providers/hetzner/infrastructure/services"
  "k8s/providers/hetzner/infrastructure/operations"
  "k8s/providers/hetzner/infrastructure/tenants"
  "k8s/providers/hetzner/infrastructure/stalwart" "k8s/providers/hetzner/infrastructure/khoist"
  "k8s/providers/hetzner/apps"
)

for tool in kubectl yq; do
  command -v "${tool}" >/dev/null 2>&1 || {
    echo "::error::${tool} is required to validate Alert coverage."
    exit 64
  }
done
[[ -f "${ALERT_FILE}" ]] || {
  echo "::error::${ALERT_FILE} not found (run from the repository root)."
  exit 64
}

work_dir="$(mktemp -d)"
trap 'rm -rf "${work_dir}"' EXIT
rendered="${work_dir}/rendered.yaml"

# Render every layer once; every kind is then read from the same output.
#
# Fail CLOSED on a render error. Swallowing `kubectl kustomize` failures (a bad
# kustomization, an unreachable remote base, a schema/input error) would drop every
# namespace declared only in that layer from `declared-*`, so an uncovered namespace
# would never be compared against the Alert — CI would bless the exact gap this check
# exists to catch, precisely when a layer is broken. A partial render is not a pass.
for layer in "${LAYERS[@]}"; do
  if ! kubectl kustomize "${layer}"; then
    echo "::error::kubectl kustomize failed to render ${layer}; refusing to validate Alert coverage on a partial render." >&2
    exit 1
  fi
  echo '---'
done >"${rendered}"

for kind in HelmRelease Kustomization OCIRepository GitRepository; do
  declared="${work_dir}/declared-${kind}.txt"
  declared_raw="${work_dir}/declared-${kind}-raw.txt"
  missing_namespace="${work_dir}/missing-namespace-${kind}.txt"
  missing_namespace_raw="${work_dir}/missing-namespace-${kind}-raw.txt"
  watched="${work_dir}/watched-${kind}.txt"

  # Only the Flux kinds count. A `kind: Kustomization` in the kustomize.config.k8s.io
  # API group is a build input, not a Flux resource — never alert on it.
  case "${kind}" in
    HelmRelease) group="helm.toolkit.fluxcd.io" ;;
    Kustomization) group="kustomize.toolkit.fluxcd.io" ;;
    OCIRepository | GitRepository) group="source.toolkit.fluxcd.io" ;;
    *)
      echo "::error::Unknown watched kind ${kind}."
      exit 64
      ;;
  esac
  article=a
  [[ "${kind}" == OCIRepository ]] && article=an

  # These Flux APIs are namespaced and this render path has no targetNamespace
  # fallback. Silently dropping an omitted namespace would make the coverage
  # set look complete even though the resource itself is malformed.
  yq ea -r "
    select(.kind == \"${kind}\" and (.apiVersion | test(\"^${group}/\")))
    | select((.metadata.namespace // \"\") == \"\")
    | (.kind + \"/\" + (.metadata.name // \"<unnamed>\"))
  " "${rendered}" >"${missing_namespace_raw}"
  awk 'NF && $0 != "---"' \
    "${missing_namespace_raw}" >"${missing_namespace}"
  if [[ -s "${missing_namespace}" ]]; then
    echo "::error::Rendered ${kind} resources are missing metadata.namespace; Alert coverage cannot be proven."
    while read -r resource; do
      [[ -n "${resource}" ]] && echo "  ${resource}"
    done <"${missing_namespace}"
    exit 1
  fi

  yq ea -r "
    select(.kind == \"${kind}\" and (.apiVersion | test(\"^${group}/\")))
    | .metadata.namespace
    | select(. != null and . != \"\")
  " "${rendered}" >"${declared_raw}"

  # A kro Tenant is not rendered as its children: the tenant ResourceGraphDefinition
  # generates the Tenant's OCIRepository at reconcile time. The graph uses
  # spec.name for the namespace, unless the instance name is spec.name + "-dev".
  # Count that namespace too, and refuse a Tenant without spec.name.
  # The graph also generates a Kustomization, except for a "-dev" instance and
  # while spec.source.reconcileApplication is false (it defaults to true).
  # Read one document at a time (`yq e`): `yq ea` can combine values
  # from different documents.
  if [[ "${kind}" == OCIRepository || "${kind}" == Kustomization ]]; then
    unnamed_tenants="$(yq e -r '
      select(.kind == "Tenant" and (.apiVersion | test("^kro\\.run/")))
      | select((.spec.name // "") == "")
      | (.metadata.name // "<unnamed>")
    ' "${rendered}" | awk 'NF && $0 != "---"')"
    if [[ -n "${unnamed_tenants}" ]]; then
      echo "::error::Rendered kro Tenants have no spec.name, so the namespace of their ${kind} is unknown: $(echo "${unnamed_tenants}" | tr '\n' ' ')"
      exit 1
    fi
  fi
  if [[ "${kind}" == Kustomization ]]; then
    yq e -r '
      select(.kind == "Tenant" and (.apiVersion | test("^kro\\.run/")))
      | select(.metadata.name != (.spec.name + "-dev"))
      | select(.spec.source.reconcileApplication != false)
      | .spec.name
    ' "${rendered}" >>"${declared_raw}"
  elif [[ "${kind}" == OCIRepository ]]; then
    yq e -r '
      select(.kind == "Tenant" and (.apiVersion | test("^kro\\.run/")))
      | (
          (select(.metadata.name == (.spec.name + "-dev")) | .metadata.name),
          (select(.metadata.name != (.spec.name + "-dev")) | .spec.name)
        )
    ' "${rendered}" >>"${declared_raw}"
  fi
  awk 'NF && $0 != "---"' "${declared_raw}" |
    LC_ALL=C sort -u >"${declared}"

  if [[ ! -s "${declared}" ]]; then
    # GitRepository is optional: the only one is the UniFi tenant source, which may move to
    # an OCIRepository. The other kinds always exist, so none rendered means a broken build.
    if [[ "${kind}" == GitRepository ]]; then
      echo "✅ No GitRepository is rendered, so none needs Alert coverage."
      continue
    fi
    echo "::error::Rendered no ${kind}s at all — the overlays failed to build, so coverage cannot be proven. Failing closed."
    exit 1
  fi

  # yq treats `== "*"` as a wildcard comparison, so anchor a regex to require
  # the literal whole-resource wildcard instead of accepting any named source.
  yq e ".spec.eventSources[] | select(.kind == \"${kind}\" and (.name | test(\"^\\\\*$\"))) | .namespace | select(. != null and . != \"\")" "${ALERT_FILE}" |
    LC_ALL=C sort -u >"${watched}"

  uncovered="$(comm -23 "${declared}" "${watched}")"
  if [[ -n "${uncovered}" ]]; then
    echo "::error::The reconciliation Alert does not watch every namespace holding ${article} ${kind}."
    echo "Any ${kind} in an unwatched namespace can fail while everything reports Ready — silently, with no alert."
    echo "Add ${article} ${kind} eventSource for each namespace below to ${ALERT_FILE}:"
    while read -r ns; do
      [[ -n "${ns}" ]] && printf '    - kind: %s\n      name: "*"\n      namespace: %s\n' "${kind}" "${ns}"
    done <<<"${uncovered}"
    exit 1
  fi

  # A listed-but-empty namespace never matches anything: harmless, but it is dead
  # config, so say so without failing the build.
  stale="$(comm -13 "${declared}" "${watched}" || true)"
  if [[ -n "${stale}" ]]; then
    echo "::warning::The Alert watches namespaces that hold no ${kind} (dead entries): $(echo "${stale}" | tr '\n' ' ')"
  fi

  echo "✅ Alert covers all $(wc -l <"${declared}" | tr -d ' ') namespaces holding ${article} ${kind}."
done

# Flux reports the health of Crossplane Providers and CloudNativePG databases from
# a fixed list of names (#6269), so a new one is watched only once it is listed.
# A database that a tenant defines in its own repository is not rendered here and
# has to be added to the list by hand.
# The list is read from the rendered cluster overlay, so patches count.
readonly HEALTH_KUSTOMIZATION="infrastructure-operations"
readonly HEALTH_FILE="k8s/clusters/prod/flux-kustomization-${HEALTH_KUSTOMIZATION}.yaml"
for kind in Provider Cluster; do
  declared="${work_dir}/health-declared-${kind}.txt"
  listed="${work_dir}/health-listed-${kind}.txt"
  case "${kind}" in
    Provider) group="pkg.crossplane.io" ;;
    Cluster) group="postgresql.cnpg.io" ;;
    *)
      echo "::error::Unknown health-checked kind ${kind}."
      exit 64
      ;;
  esac
  # Providers have no namespace; "-" keeps both sides of the comparison alike.
  # `yq e` reads one document at a time, so a name keeps its own namespace.
  yq e -r "
    select(.kind == \"${kind}\" and (.apiVersion | test(\"^${group}/\")))
    | ((.metadata.namespace // \"-\") + \"/\" + .metadata.name)
  " "${rendered}" >"${declared}.raw"
  yq e -r "
    select(.kind == \"Kustomization\" and (.apiVersion | test(\"^kustomize.toolkit.fluxcd.io/\")))
    | select(.metadata.name == \"${HEALTH_KUSTOMIZATION}\" and .metadata.namespace == \"flux-system\")
    | .spec.healthChecks[]
    | select(.kind == \"${kind}\" and (.apiVersion | test(\"^${group}/\")))
    | ((.namespace // \"-\") + \"/\" + .name)
  " "${rendered}" >"${listed}.raw"
  awk 'NF && $0 != "---"' "${declared}.raw" | LC_ALL=C sort -u >"${declared}"
  awk 'NF && $0 != "---"' "${listed}.raw" | LC_ALL=C sort -u >"${listed}"

  if [[ ! -s "${declared}" ]]; then
    echo "::error::Rendered no ${group} ${kind} at all, so its health coverage cannot be proven. Failing closed."
    exit 1
  fi
  unlisted="$(comm -23 "${declared}" "${listed}")"
  if [[ -n "${unlisted}" ]]; then
    echo "::error::Flux does not check the health of every ${group} ${kind}."
    echo "Add a healthChecks entry for each one below (namespace/name) to ${HEALTH_FILE}:"
    while read -r resource; do
      echo "    - ${kind} ${resource}"
    done <<<"${unlisted}"
    exit 1
  fi
  echo "✅ Flux checks the health of all $(wc -l <"${declared}" | tr -d ' ') rendered ${group} ${kind}s."
done
