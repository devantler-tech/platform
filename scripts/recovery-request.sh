#!/usr/bin/env bash
# The runner supplies all paths. The caller supplies only a digest on stdin.
set +x
set -euo pipefail
export LC_ALL=C

if (($# != 4 && $# != 5 && $# != 6)) ||
  [[ $# == 6 && "$6" != --run && "$6" != --activate-private && "$6" != --rollback-private ]]; then
  printf '%s\n' '{"status":"refused","reason":"runner_configuration"}'
  exit 2
fi

# Read at most one byte more than the protocol permits. EOF is required. A
# delimiter NUL, more data, or a peer that holds the connection open is refused.
request=
read_status=0
IFS= read -r -d '' -n 66 -t 5 request || read_status=$?
request_pattern=$'^[a-f0-9]{64}\n$'
if [[ "$read_status" != 1 || ! "$request" =~ $request_pattern ]]; then
  printf '%s\n' '{"status":"refused","reason":"invalid_request"}'
  exit 2
fi
generation=${request%$'\n'}

runner_script_dir=${BASH_SOURCE[0]%/*}
if (($# == 6)); then
  if [[ "$6" == --run ]]; then
    exec bash "$runner_script_dir/dispatch-recovery.sh" "$1" "$2" "$3" "$4" "$5" "$generation"
  fi
  exec bash "$runner_script_dir/run-private-recovery-workloads.sh" "$1" "$2" "$3" "$4" "$5" "$generation" "$6"
fi
if (($# == 5)); then
  exec bash "$runner_script_dir/recovery-execute.sh" "$1" "$2" "$3" "$4" "$5" "$generation"
fi
if ! bash "$runner_script_dir/recovery-capsule.sh" preflight "$1" "$2" "$3" "$generation" "$4" \
  </dev/null >/dev/null 2>&1; then
  printf '%s\n' '{"status":"refused","reason":"generation_unavailable_or_unverified"}'
  exit 1
fi

printf '{"status":"bootstrap_verified","generation_sha256":"%s"}\n' "$generation"
