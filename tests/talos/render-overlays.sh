#!/usr/bin/env bash
set -euo pipefail

# Placeholder key material for env-expanded patch values (ksail
# expands these from environment secrets at deploy time — see
# talos/control-planes/wireguard.yaml).
# Real-format but throwaway, so validation exercises the expansion
# path without any real secret on the PR event.
WG_SERVER_PRIVATE_KEY="$(openssl rand -base64 32)"
export WG_SERVER_PRIVATE_KEY

validate_overlay() {
  local dir="$1" mode="$2" cluster_config="$3"
  echo "::group::${dir} (${mode})"

  # Every ${VAR} referenced by the overlay's patches must be set and
  # non-empty here — an empty expansion is exactly the class of
  # failure that evicted #2462 from the merge queue.
  local vars v fmt=""
  vars=$(grep -rhoE '[$][{][A-Za-z_][A-Za-z0-9_]*[}]' "$dir" | sort -u | tr -d '{}$') || true
  for v in $vars; do
    if [ -z "${!v:-}" ]; then
      echo "::error::${dir}: \${${v}} is referenced by a patch but unset/empty — deploy would render an invalid machine config"
      exit 1
    fi
    fmt="${fmt}\${${v}} "
  done

  local out; out=$(mktemp -d)
  talosctl gen config ci-validate https://192.0.2.1:6443 --output-dir "${out}" >/dev/null

  # Mirror ksail's patch layering: cluster/ applies to every node,
  # control-planes/ and workers/ to their role. Expand env per patch
  # and fail on any token that survives substitution.
  local role base patches f expanded
  for role in control-planes workers; do
    case "${role}" in
      control-planes) base="${out}/controlplane.yaml" ;;
      workers) base="${out}/worker.yaml" ;;
    esac
    patches=()
    for f in "${dir}"/cluster/*.yaml "${dir}/${role}"/*.yaml; do
      [ -f "${f}" ] || continue
      expanded="${out}/$(echo "${f}" | tr '/' '_')"
      # Allowlist-scoped substitution: only the pre-checked vars are
      # expanded, so an unexpected placeholder shape survives for the
      # post-check below instead of being silently cleared.
      if [ -n "${fmt}" ]; then
        envsubst "${fmt}" < "${f}" > "${expanded}"
      else
        cp "${f}" "${expanded}"
      fi
      if grep -qE '[$][{][A-Za-z_][A-Za-z0-9_]*[}]' "${expanded}"; then
        echo "::error::${f}: unexpanded \${VAR} after substitution"
        exit 1
      fi
      patches+=("--patch" "@${expanded}")
    done
    if [ "${#patches[@]}" -gt 0 ]; then
      talosctl machineconfig patch "${base}" "${patches[@]}" -o "${out}/${role}-patched.yaml"
    else
      cp "${base}" "${out}/${role}-patched.yaml"
    fi
  done

  # KSail folds the union of both roles' arguments, only when Image
  # Factory extensions are present. Reconcile both before validating
  # either, matching the reviewed production post-installer fold.
  go run ./scripts/reconcile-talos-kernel-args "${cluster_config}" \
    "${out}/control-planes-patched.yaml" "${out}/workers-patched.yaml"
  for role in control-planes workers; do
    talosctl validate -c "${out}/${role}-patched.yaml" -m "${mode}" >/dev/null
    echo "${dir}/${role}: rendered + validated (${mode})"
  done
  echo "::endgroup::"
}

validate_overlay talos cloud ksail.prod.yaml
validate_overlay talos-local container ksail.yaml
