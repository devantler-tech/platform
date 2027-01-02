#!/usr/bin/env bash
set -euo pipefail

[[ $# == 3 ]] || {
  echo 'Supply the checked-out source, expected source commit, and a new staging directory.' >&2
  exit 2
}
source_dir=$1
source_sha=$2
stage=$3
[[ "$source_sha" =~ ^[0-9a-f]{40}$ && "$(git -C "$source_dir" rev-parse HEAD)" == "$source_sha" ]]
[[ "$stage" == /* && ! -e "$stage" && ! -L "$stage" ]]
mkdir -- "$stage"
root="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
export LC_ALL=C CGO_ENABLED=0 GOOS=linux GOARCH=amd64 GOWORK=off GOENV=off GOFLAGS='' GOTOOLCHAIN=local
package=./scripts/ses-relay-rotation

go -C "$source_dir" build -mod=readonly -trimpath -ldflags '-s -w' -o "$stage/ses-relay-preflight" "$package"
install -m 0444 "$root/Dockerfile" "$stage/Dockerfile"
mkdir -p "$stage/licenses/go"
install -m 0444 "$(go env GOROOT)/LICENSE" "$(go env GOROOT)/PATENTS" "$stage/licenses/go/"
# Collect notices for the module versions linked into the preflight.
modules=$(go -C "$source_dir" list -mod=readonly -deps -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Dir}}{{end}}{{end}}' "$package" |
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
