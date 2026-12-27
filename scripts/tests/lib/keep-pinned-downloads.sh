#!/usr/bin/env bash
# Download every file in pinned-downloads.txt into DIRECTORY, named by its digest, for
# pinned_download to use (#8781). Main runs this and saves the directory in the Actions cache.
# Usage: keep-pinned-downloads.sh DIRECTORY
set -euo pipefail

directory="${1:?usage: keep-pinned-downloads.sh DIRECTORY}"
library_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=/dev/null
source "${library_dir}/pinned-download.shlib"

mkdir -p "${directory}"
while read -r digest address; do
  case "${digest}" in '' | '#'*) continue ;; esac
  pinned_download "${address}" "${digest}" "${directory}/${digest}.part"
  mv -- "${directory}/${digest}.part" "${directory}/${digest}"
done <"${PINNED_DOWNLOADS_LIST:-${library_dir}/../pinned-downloads.txt}"
