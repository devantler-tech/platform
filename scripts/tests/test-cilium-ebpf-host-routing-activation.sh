#!/usr/bin/env bash
# Pins the production activation of the eBPF host-routing + BPF masquerade
# component (#4260): it is referenced, it is listed after the homogeneous
# device selection its masquerade program depends on, and the production
# Cilium render carries both values without enabling the bandwidth manager.

set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly root_dir
readonly controllers_dir="${root_dir}/k8s/providers/hetzner/infrastructure/controllers"
readonly controllers_kustomization="${controllers_dir}/kustomization.yaml"
readonly ci_workflow="${root_dir}/.github/workflows/ci.yaml"

# shellcheck source=scripts/tests/lib/cilium-render.lib.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/cilium-render.lib.sh"

grep -Fq 'bash scripts/tests/test-cilium-ebpf-host-routing-activation.sh' "${ci_workflow}" ||
  fail 'CI must run the eBPF host-routing activation test'

ebpf_line="$(grep -nFx '  - cilium/components/ebpf-host-routing/' "${controllers_kustomization}" | cut -d: -f1 || true)"
devices_line="$(grep -nFx '  - cilium/components/homogeneous-devices/' "${controllers_kustomization}" | cut -d: -f1 || true)"
[ -n "${ebpf_line}" ] ||
  fail 'the production controllers overlay must activate eBPF host routing'
[ -n "${devices_line}" ] ||
  fail 'eBPF host routing needs the homogeneous device selection to be active'
[ "${ebpf_line}" -gt "${devices_line}" ] ||
  fail 'eBPF host routing must be listed after the homogeneous device selection'

production_release="$(kubectl kustomize "${controllers_dir}" | extract_cilium_release)" ||
  fail 'the production controllers render has no Cilium HelmRelease'

require_text \
  "${production_release}" \
  $'bpf:\n      hostLegacyRouting: false\n      masquerade: true' \
  'the production render must enable BPF masquerading and eBPF host routing'
require_text \
  "${production_release}" \
  'devices: en+ eth+' \
  'the production render must keep the wildcard device selection masquerade attaches to'
require_text \
  "${production_release}" \
  'kubeProxyReplacement: true' \
  'BPF masquerading requires kube-proxy replacement'
require_text \
  "${production_release}" \
  'type: wireguard' \
  'the production render must preserve WireGuard encryption'
reject_text \
  "${production_release}" \
  'bandwidthManager:' \
  'the bandwidth manager must stay a separate, later activation'

printf 'PASS: eBPF host routing and BPF masquerade are active after the homogeneous device selection\n'
