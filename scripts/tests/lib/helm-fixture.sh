#!/usr/bin/env bash
# Package local test charts in place of pulling from a registry.

if [ "${0##*/}" = helm ] && [ "${1:-}" = version ] && [ -n "${HELM_SHIM_VERSION:-}" ]; then
  printf '%s\n' "$HELM_SHIM_VERSION"
  exit 0
fi
if [ "${1:-}" = pull ]; then
  shift
  ref='' repo='' version='' destination=''
  while [ "$#" -gt 0 ]; do
    case $1 in
      --destination)
        destination="$2"
        shift 2
        ;;
      --version)
        version="$2"
        shift 2
        ;;
      --repo)
        repo="$2"
        shift 2
        ;;
      -*) shift ;;
      *)
        ref="$1"
        shift
        ;;
    esac
  done
  printf '%s|%s|%s\n' "$ref" "$repo" "$version" >>"$HELM_SHIM_LOG"
  # A registry that is briefly unreachable: the first HELM_SHIM_FAIL_FIRST pulls of a run fail.
  if [ "${0##*/}" = controller-helm ] && [ "$(grep -c . "$HELM_SHIM_LOG")" -le "${HELM_SHIM_FAIL_FIRST:-0}" ]; then
    printf 'Error: connection reset by peer\n' >&2
    exit 1
  fi
  name="${ref##*/}"
  name="${name%%@*}"
  [ -d "$HELM_SHIM_CHARTS/$name" ] || {
    printf 'Error: chart "%s" not found\n' "$name" >&2
    exit 1
  }
  # A range resolves to its lowest version, because a chart is packaged at one version.
  version="${version#>=}"
  # One fixed archive: packaging a chart again changes its digest.
  if [ -n "${HELM_SHIM_ARCHIVE:-}" ]; then exec cp "$HELM_SHIM_ARCHIVE" "$destination/"; fi
  if [ -n "$version" ]; then
    exec "$HELM_SHIM_REAL" package "$HELM_SHIM_CHARTS/$name" --version "$version" --destination "$destination"
  fi
  exec "$HELM_SHIM_REAL" package "$HELM_SHIM_CHARTS/$name" --destination "$destination"
fi
exec "$HELM_SHIM_REAL" "$@"
