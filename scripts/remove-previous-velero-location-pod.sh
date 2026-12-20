#!/bin/sh
# Remove the earlier Velero location's data and the earlier OpenBao snapshot
# copies from the shared backup bucket, once their retention has passed
# (platform#7762). Everything else in the bucket must keep its data.
#
# Runs in the one pod scripts/remove-previous-velero-location.sh starts beside
# the shared backup credential. It is delivered as a ConfigMap and executed by
# the digest-pinned mc image with a static BusyBox toolbox from an init
# container. It is POSIX sh and uses only the tools checked below.
#
# COMMANDS. The container runs `serve`, which checks the configuration, stores
# the credential and waits. The runner drives the rest with `kubectl exec`:
#   snapshot before|after  list the whole bucket once and split the listing into
#                          the two removal prefixes and everything else, with a
#                          count per prefix
#   remove                 send one removal request for each object `snapshot
#                          before` listed under the two removal prefixes
#   compare                find every object outside the two prefixes that
#                          `snapshot before` listed and `snapshot after` did not
#
# The bucket and the two prefixes are fixed here; the runner cannot choose them.
# No recursive removal exists: every removed object was listed first. What was
# removed is decided by the `after` listing, never by mc's exit status. Listings,
# keys and mc's own output stay in this pod. Only counts, prefix names and
# redacted error lines reach the public workflow log.

set -eu

fail() {
  printf 'previous-location-pod: %s\n' "$1" >&2
  exit 1
}

readonly reviewed_bucket='platform-backups'
readonly reviewed_velero_prefix='velero/prod'
readonly reviewed_snapshot_prefix='openbao-snapshots'
readonly reviewed_confirm='remove-previous-velero-location-data'
# Parallel removal streams. Each stream sends one request per object.
readonly streams=8
# The most objects one run removes. A larger plan is refused unremoved.
readonly max_objects=1000000

for tool in mc awk sed grep tail wc tr cat sleep mkdir rm sort timeout; do
  command -v "${tool}" >/dev/null 2>&1 || fail "required tool missing from the image: ${tool}"
done

: "${ENDPOINT:?ENDPOINT is required}"
: "${BUCKET:?BUCKET is required}"
: "${VELERO_PREFIX:?VELERO_PREFIX is required}"
: "${SNAPSHOT_PREFIX:?SNAPSHOT_PREFIX is required}"

case "${ENDPOINT}" in
  https://*) ;;
  *) fail 'the R2 endpoint must be https' ;;
esac
[ "${BUCKET}" = "${reviewed_bucket}" ] || fail 'the bucket is not the reviewed shared bucket'
[ "${VELERO_PREFIX}" = "${reviewed_velero_prefix}" ] || fail 'the Velero prefix is not the reviewed one'
[ "${SNAPSHOT_PREFIX}" = "${reviewed_snapshot_prefix}" ] || fail 'the snapshot prefix is not the reviewed one'
# Matching is on whole path segments: velero/prod/ never matches velero/prod-x.
readonly velero_prefix="${VELERO_PREFIX}/"
readonly snapshot_prefix="${SNAPSHOT_PREFIX}/"

credentials="${CREDENTIALS_DIR:-/credentials}"
work="${WORK_DIR:-/tmp/removal}"
mkdir -p "${work}"
export MC_CONFIG_DIR="${MC_CONFIG_DIR:-${work}/.mc}"
mc_err="${work}/mc.err"

# redact <file> prints the last lines of an mc error log without the endpoint
# host (with or without its scheme), any IPv4 address, or any long hex token
# such as an access key ID or request ID. These lines reach a public log.
host="${ENDPOINT#https://}"
redact() {
  sed -e 's#https\{0,1\}://[^/ "`]*#<endpoint>#g' -e "s#${host}#<endpoint>#g" \
    -e 's/[0-9a-fA-F]\{32,\}/<hex>/g' \
    -e 's/[0-9]\{1,3\}\(\.[0-9]\{1,3\}\)\{3\}\(:[0-9]\{1,5\}\)\{0,1\}/<ip>/g' "$1" | tail -n 5 >&2
}

command="${1:-}"
case "${command}" in
  serve)
    [ "$#" -eq 1 ] || fail 'serve takes no arguments'
    access_key="$(cat "${credentials}/ACCESS_KEY_ID")"
    [ -n "${access_key}" ] || fail 'the credential is empty'
    if ! mc alias set store "${ENDPOINT}" "${access_key}" \
      "$(cat "${credentials}/SECRET_ACCESS_KEY")" --api S3v4 >/dev/null 2>"${mc_err}"; then
      redact "${mc_err}"
      fail 'could not configure the shared credential'
    fi
    unset access_key
    printf '==== PREVIOUS LOCATION POD READY ====\n'
    waited=0
    while [ "${waited}" -lt "${SERVE_TIMEOUT:-14000}" ]; do
      sleep 5
      waited=$((waited + 5))
    done
    ;;

  snapshot)
    [ "$#" -eq 2 ] || fail 'snapshot takes before or after'
    stage="$2"
    case "${stage}" in
      before | after) ;;
      *) fail 'snapshot takes before or after' ;;
    esac
    rm -f "${work}/${stage}".*
    if ! mc ls --json --recursive "store/${BUCKET}/" >"${work}/${stage}.raw" 2>"${mc_err}" </dev/null; then
      redact "${mc_err}"
      fail 'listing the shared bucket failed'
    fi
    # One pass over the complete listing. A record that is not a plain, complete
    # success refuses the whole snapshot, so a partial listing never passes as
    # an empty prefix. Each kept object is identified by key, size, ETag and
    # modification time.
    if ! awk -v velero="${velero_prefix}" -v snapshots="${snapshot_prefix}" \
      -v targets="${work}/${stage}.targets.partial" -v kept="${work}/${stage}.kept.partial" \
      -v summary="${work}/${stage}.summary.partial" -v problem_file="${work}/${stage}.problem" '
      function text(name,   marker, start, rest, stop) {
        marker = "\"" name "\":\""
        start = index($0, marker)
        if (start == 0) return ""
        rest = substr($0, start + length(marker))
        stop = index(rest, "\"")
        if (stop == 0) return ""
        return substr(rest, 1, stop - 1)
      }
      function number(name,   marker, start, rest) {
        marker = "\"" name "\":"
        start = index($0, marker)
        if (start == 0) return ""
        rest = substr($0, start + length(marker))
        if (!match(rest, /^[0-9]+/)) return ""
        return substr(rest, 1, RLENGTH)
      }
      function group(key,   parts, n) {
        n = split(key, parts, "/")
        if (n >= 3) return parts[1] "/" parts[2]
        if (n == 2) return parts[1]
        return "(bucket root)"
      }
      BEGIN { printf "" > targets; printf "" > kept }
      $0 == "" { next }
      index($0, "\"status\":\"success\"") == 0 { problem = "a listing record is not a success"; exit }
      index($0, "\"type\":\"file\"") == 0 && index($0, "\"type\":\"folder\"") == 0 {
        problem = "a listing record has an unexpected type"
        exit
      }
      {
        key = text("key")
        if (key == "" || index(key, "\\") > 0) { problem = "an object key is not plain"; exit }
        # A folder entry is a marker object. It is compared like any other;
        # under a removal prefix its trailing slash refuses the removal plan.
        if (index($0, "\"type\":\"folder\"") > 0 && substr(key, length(key)) != "/") key = key "/"
        size = number("size")
        modified = text("lastModified")
        if (size == "" || modified == "") { problem = "an object record is incomplete"; exit }
        record = key "\t" size "\t" text("etag") "\t" modified
        if (substr(key, 1, length(velero)) == velero) {
          print record > targets
          velero_count++
        } else if (substr(key, 1, length(snapshots)) == snapshots) {
          print record > targets
          snapshot_count++
        } else {
          print record > kept
          kept_count++
          groups[group(key)]++
        }
      }
      END {
        if (problem != "") {
          print problem > problem_file
          exit 2
        }
        print "target\t" velero "\t" (velero_count + 0) > summary
        print "target\t" snapshots "\t" (snapshot_count + 0) > summary
        print "kept-total\tall\t" (kept_count + 0) > summary
        for (name in groups) print "kept\t" name "\t" groups[name] > summary
      }
    ' "${work}/${stage}.raw"; then
      if [ -s "${work}/${stage}.problem" ]; then
        fail "the ${stage} listing was refused: $(cat "${work}/${stage}.problem")"
      fi
      fail "the ${stage} listing could not be read"
    fi
    sort "${work}/${stage}.summary.partial" >"${work}/${stage}.summary"
    cat "${work}/${stage}.targets.partial" >"${work}/${stage}.targets"
    cat "${work}/${stage}.kept.partial" >"${work}/${stage}.kept"
    rm -f "${work}/${stage}.raw" "${work}/${stage}".*.partial
    printf 'previous-location-pod: listed the shared bucket (%s)\n' "${stage}"
    ;;

  remove)
    [ "$#" -eq 1 ] || fail 'remove takes no arguments'
    [ "${REMOVAL_CONFIRM:-}" = "${reviewed_confirm}" ] ||
      fail 'the removal confirmation is missing; nothing was removed'
    plan="${work}/before.targets"
    { [ -f "${plan}" ] && [ -s "${work}/before.summary" ]; } ||
      fail 'remove needs the before snapshot; nothing was removed'
    removal="${work}/removal"
    rm -rf "${removal}" "${work}/removal.summary"
    mkdir -p "${removal}"
    planned="$(wc -l <"${plan}" | tr -d ' ')"
    [ "${planned}" -le "${max_objects}" ] ||
      fail "the removal plan holds more than ${max_objects} objects; nothing was removed"
    # Validate the complete plan before the first request, and split it into
    # one input per stream. Each line names exactly one object.
    if ! awk -F '\t' -v bucket="${BUCKET}" -v velero="${velero_prefix}" \
      -v snapshots="${snapshot_prefix}" -v dir="${removal}" -v n="${streams}" '
      {
        key = $1
        if (NF != 4 || key !~ /^[A-Za-z0-9._-][A-Za-z0-9._\/-]*$/) exit 1
        if (substr(key, 1, length(velero)) != velero && substr(key, 1, length(snapshots)) != snapshots) exit 1
        if (index(key, "//") > 0 || index("/" key "/", "/./") > 0 || index("/" key "/", "/../") > 0) exit 1
        if (substr(key, length(key)) == "/" || (key in seen)) exit 1
        seen[key] = 1
        print "store/" bucket "/" key > (dir "/plan-" (NR % n))
      }' "${plan}"; then
      rm -rf "${removal}"
      fail 'the removal plan holds an unsafe key or one outside the two reviewed prefixes; nothing was removed'
    fi

    # Every stream sends one request per listed object and carries on past a
    # refusal, so one locked object never stops the rest. The verdict is the
    # listing taken afterwards, never mc's exit status: mc can exit 0 for an
    # object it did not remove.
    pids=''
    for chunk in "${removal}"/plan-*; do
      [ -e "${chunk}" ] || continue
      answer="${removal}/answer-${chunk##*-}"
      timeout "${REMOVAL_TIMEOUT:-9000}" mc rm --json --force --stdin <"${chunk}" >"${answer}.out" 2>"${answer}.err" &
      pids="${pids} $!"
    done
    # A line every minute keeps the exec stream from idling out.
    (
      while sleep "${HEARTBEAT_SECONDS:-60}" >/dev/null 2>&1; do
        printf 'previous-location-pod: removal in progress, %s of %s requests answered with success\n' \
          "$(cat "${removal}"/answer-*.out 2>/dev/null | grep -c '"status":"success"' || true)" "${planned}"
      done
    ) &
    heartbeat=$!
    failed_streams=0
    for pid in ${pids}; do
      wait "${pid}" || failed_streams=$((failed_streams + 1))
    done
    kill "${heartbeat}" 2>/dev/null || true
    wait "${heartbeat}" 2>/dev/null || true

    : >"${removal}/answers"
    for answer in "${removal}"/answer-*; do
      [ -e "${answer}" ] || continue
      cat "${answer}" >>"${removal}/answers"
    done
    # R2 answers a delete that a bucket lock blocks with ObjectLockedByBucketPolicy.
    locked="$(grep -c 'ObjectLockedByBucketPolicy' "${removal}/answers" || true)"
    printf 'removal\trequested\t%s\nremoval\tfailed-streams\t%s\nremoval\tlock-answers\t%s\n' \
      "${planned}" "${failed_streams}" "${locked}" >"${work}/removal.summary"
    printf 'previous-location-pod: sent %s removal requests in %s streams; %s streams reported a failure; %s answers named a bucket lock\n' \
      "${planned}" "${streams}" "${failed_streams}" "${locked}"
    if [ "${failed_streams}" -gt 0 ]; then
      grep -v 'ObjectLockedByBucketPolicy' "${removal}/answers" | grep -v '"status":"success"' >"${mc_err}" || true
      redact "${mc_err}"
    fi
    ;;

  compare)
    [ "$#" -eq 1 ] || fail 'compare takes no arguments'
    { [ -s "${work}/before.summary" ] && [ -s "${work}/after.summary" ] &&
      [ -r "${work}/before.kept" ] && [ -r "${work}/after.kept" ]; } ||
      fail 'compare needs both snapshots'
    # The after listing is read in BEGIN, so an empty after listing cannot be
    # mistaken for the before listing (the NR == FNR idiom would do that).
    if ! awk -F '\t' -v after_file="${work}/after.kept" -v out="${work}/compare.summary.partial" '
      function group(key,   parts, n) {
        n = split(key, parts, "/")
        if (n >= 3) return parts[1] "/" parts[2]
        if (n == 2) return parts[1]
        return "(bucket root)"
      }
      BEGIN {
        while ((status = (getline line < after_file)) > 0) after[line] = 1
        if (status < 0) {
          unreadable = 1
          exit 2
        }
        close(after_file)
      }
      {
        if (!($0 in after)) {
          missing++
          groups[group($1)]++
        }
      }
      END {
        if (unreadable) exit 2
        print "missing\tall\t" (missing + 0) > out
        for (name in groups) print "missing-in\t" name "\t" groups[name] > out
      }
    ' "${work}/before.kept"; then
      fail 'the kept objects could not be compared'
    fi
    sort "${work}/compare.summary.partial" >"${work}/compare.summary"
    rm -f "${work}/compare.summary.partial"
    printf 'previous-location-pod: compared the objects outside the two prefixes\n'
    ;;

  *) fail 'unknown command' ;;
esac
