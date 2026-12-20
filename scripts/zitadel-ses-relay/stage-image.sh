#!/usr/bin/env bash
set -euo pipefail

[[ $# == 1 && -n "$1" ]] || {
  echo 'Supply an absolute image staging directory.' >&2
  exit 2
}
root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)
stage=$1
[[ "$stage" == /* && ! -e "$stage" && ! -L "$stage" ]] ||
  {
    echo 'Use a new absolute image staging directory.' >&2
    exit 2
  }
mkdir -- "$stage"
export LC_ALL=C CGO_ENABLED=0 GOOS=linux GOARCH=amd64
package=./scripts/zitadel-ses-relay

go -C "$root" build -mod=readonly -trimpath -ldflags '-s -w' -o "$stage/zitadel-ses-relay" "$package"
install -m 0444 "$root/scripts/zitadel-ses-relay/Dockerfile" "$stage/Dockerfile"
mkdir -p "$stage/licenses/go"
install -m 0444 "$(go env GOROOT)/LICENSE" "$(go env GOROOT)/PATENTS" "$stage/licenses/go/"
# Collect notices for the packages that are compiled into the relay.
modules=$(go -C "$root" list -mod=readonly -deps -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Dir}}{{end}}{{end}}' "$package" |
  sed '/^$/d' | sort -u)
[[ -n "$modules" ]]
while IFS=' ' read -r module directory; do
  destination="$stage/licenses/$module"
  mkdir -p "$destination"
  if [[ -s "$directory/LICENSE" ]]; then
    install -m 0444 "$directory/LICENSE" "$destination/"
  else
    install -m 0444 "$directory/LICENSE.txt" "$destination/"
  fi
  for notice in NOTICE NOTICE.txt; do
    if [[ -s "$directory/$notice" ]]; then
      install -m 0444 "$directory/$notice" "$destination/"
    fi
  done
done <<<"$modules"
