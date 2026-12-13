#!/usr/bin/env bash

set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly root_dir
readonly controllers_dir="${root_dir}/k8s/providers/hetzner/infrastructure/controllers"
readonly opt_in_fixture="${root_dir}/tests/cilium-bandwidth-manager-bbr"
readonly ci_workflow="${root_dir}/.github/workflows/ci.yaml"

# shellcheck source=scripts/tests/lib/cilium-render.lib.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/cilium-render.lib.sh"

awk '
  /^      - name: 🚦 Validate default-off Cilium bandwidth manager$/ {
    found_step = 1
    next
  }
  found_step && /^        if: needs\.changes\.outputs\.k8s == '\''true'\''$/ {
    found_gate = 1
    exit
  }
  found_step && /^      - name:/ {
    exit
  }
  END {
    exit !(found_step && found_gate)
  }
' "${ci_workflow}" ||
  fail 'the BBR workflow step must be gated to k8s changes'

assert_cilium_extractor_drains_render

readonly controllers_kustomization="${controllers_dir}/kustomization.yaml"
grep -Fxq '  # - cilium/components/bandwidth-manager-bbr/' "${controllers_kustomization}" ||
  fail 'the production controllers overlay must retain the documented opt-in reference'
if grep -Fxq '  - cilium/components/bandwidth-manager-bbr/' "${controllers_kustomization}"; then
  fail 'the production controllers overlay must keep the BBR component disabled by default'
fi

default_release="$(kubectl kustomize "${controllers_dir}" | extract_cilium_release)" ||
  fail 'the default production controllers render has no Cilium HelmRelease'
reject_text \
  "${default_release}" \
  'bandwidthManager:' \
  'the default production render unexpectedly enables the bandwidth manager'

opt_in_release="$(
  kubectl kustomize "${opt_in_fixture}" --load-restrictor LoadRestrictionsNone |
    extract_cilium_release
)" || fail 'the opt-in fixture render has no Cilium HelmRelease'

require_text \
  "${opt_in_release}" \
  $'bandwidthManager:\n      bbr: true\n      bbrHostNamespaceOnly: true\n      enabled: true' \
  'the opt-in render must enable host-namespace-only BBR'
# BPF masquerading is owned by the separately activated ebpf-host-routing/
# component (#4260), so the full render carries it either way. What must hold
# is that THIS component never sets it itself.
bbr_component="$(<"${controllers_dir}/cilium/components/bandwidth-manager-bbr/kustomization.yaml")" ||
  fail 'the BBR component file is unreadable'
reject_text \
  "${bbr_component}" \
  'masquerade:' \
  'the BBR component must not set BPF masquerading itself'
require_text \
  "${opt_in_release}" \
  $'encryption:\n      enabled: true\n      nodeEncryption: false' \
  'the opt-in render must preserve the production encryption settings'
require_text \
  "${opt_in_release}" \
  'type: wireguard' \
  'the opt-in render must preserve WireGuard encryption'

printf 'PASS: Cilium bandwidth manager is default-off and the opt-in render preserves production guards\n'
