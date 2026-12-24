#!/usr/bin/env bash
set -euo pipefail

case "${1:-}" in
  age)
    artifact=age-v1.3.2-linux-amd64.tar.gz
    release=https://github.com/FiloSottile/age/releases/download/v1.3.2
    digest=cbe24006683f8eb669266162894b9a522a1af52f2665fbc63a4bb032ed26ac10
    members=(age/age age/age-keygen)
    ;;
  flux)
    artifact=flux_2.9.6_linux_amd64.tar.gz
    release=https://github.com/fluxcd/flux2/releases/download/v2.9.6
    digest=b4d22673e9246cbd628881f1a9ef3b090085dced291e42d804555cee8e8d42c5
    members=(flux)
    ;;
  *)
    echo 'Usage: setup-stage-rehearsal-tool.sh <age|flux>' >&2
    exit 1
    ;;
esac
tool_dir="${RUNNER_TEMP:?RUNNER_TEMP is required}/stage-$1"
mkdir -p "$tool_dir"
curl --disable --fail --silent --show-error --proto '=https' --proto-redir '=https' \
  --location --max-redirs 3 --connect-timeout 10 --max-time 60 \
  --retry 3 --retry-all-errors --retry-delay 5 --retry-max-time 120 --output "$tool_dir/$artifact" \
  "$release/$artifact"
printf '%s  %s\n' "$digest" "$tool_dir/$artifact" | sha256sum --check --status
tar -xzf "$tool_dir/$artifact" -C "$tool_dir" "${members[@]}"
dirname "$tool_dir/${members[0]}" >>"${GITHUB_PATH:?GITHUB_PATH is required}"
