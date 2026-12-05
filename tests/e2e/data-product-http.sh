#!/usr/bin/env bash
# Shared public HTTP contract used by the rollout gate and Testkube.

# refuse_public records fixed identifiers and optional numeric diagnostics.
# Normalize curl's output before writing the single-line private record: an
# unexpected write-out value must never become response data in a public receipt.
refuse_public() {
  local http_code=${3:--}
  [[ "$http_code" =~ ^(000|[1-5][0-9]{2})$ ]] || http_code=-
  printf '%s %s %s %s\n' "$1" "$2" "$http_code" "${4:--}" >"$scratch/public-failure"
}

# fetch retrieves one bounded HTTPS response without browser credentials.
# Each attempt has its own transfer limit, a tenth of the step budget (at least five
# seconds), so one stalled response cannot spend the whole deadline. A dropped
# connection (refused, empty reply or reset, or an edge 520-524) or a timed-out
# attempt is retried once inside the shared deadline. Its cause is recorded first,
# so a retry the deadline forbids still names it; every other failure refuses on
# its first attempt.
fetch() {
  local url=$1 role=$2 result curl_exit reason retried=0
  while :; do
    remaining
    # Leave one second for curl's refusal to reach the parent before its watchdog fires.
    # An exhausted budget still refuses; it never grants extra transfer time.
    ((left > 1)) || fail deadline_exceeded
    local transfer_seconds=$((left - 1)) connect_seconds=$((left - 1))
    ((transfer_seconds <= fetch_seconds)) || transfer_seconds=$fetch_seconds
    ((connect_seconds <= 5)) || connect_seconds=5
    curl_exit=0
    result=$(curl --disable --silent --show-error --proxy '' --connect-timeout "$connect_seconds" --max-time "$transfer_seconds" \
      --max-filesize 262144 --proto '=https' --header 'Cookie:' --header 'Authorization:' \
      --dump-header "$scratch/headers" --output "$scratch/body" --write-out '%{http_code}' --url "$url" 2>/dev/null) || curl_exit=$?
    case "$curl_exit" in
      6) reason=dns_failed ;;
      35 | 60) reason=tls_failed ;;
      28) reason=request_timeout ;;
      0) reason=http_status ;;
      *) reason=transport_failed ;;
    esac
    # The edge answers 520-524 when its own connection to the cluster failed, which is
    # the same dropped connection seen one hop further away.
    case "$curl_exit:$result" in
      7:* | 28:* | 52:* | 56:* | 0:52[0-4]) ;;
      *) break ;;
    esac
    ((retried == 0)) || break
    retried=1
    refuse_public "$role" "$reason" "$result" "$curl_exit"
    printf '%s\n' "$curl_exit" >>"$scratch/public-retries"
  done
  # A retry that succeeded must not leave its first cause on a later deadline refusal.
  rm -f "$scratch/public-failure"
  if ((curl_exit)); then
    refuse_public "$role" "$reason" "$result" "$curl_exit"
    return 1
  fi
  [[ "$result" == "${3:-200}" ]] || {
    refuse_public "$role" http_status "$result" "$curl_exit"
    return 1
  }
}
# header_is requires exactly one response header with the expected value.
header_is() {
  awk -v name="$1" -v expected="$2" '
    {sub(/\r$/, "")} index(tolower($0),tolower(name) ":")==1 {
      value=substr($0,length(name)+2); sub(/^[ \t]+/,"",value); count++; if(value!=expected) wrong=1
    } END {exit(count!=1 || wrong)}' "$scratch/headers"
}
# public_checks verifies the fixed public contracts, assets and response policies.
public_checks() {
  local sample="https://harbour-data.$domain" publisher="https://publisher-review.$domain" path role
  rm -f "$scratch/public-failure"
  fetch "$sample/healthz" sample_health || return 1
  fetch "$sample/api/observations" sample_observations || return 1
  jq -se 'length==1 and (.[0].items|type=="array" and length==2 and all(.[];
    (.station|type=="string" and length>0) and (.temperatureCelsius|type=="number") and
    (.salinityPsu|type=="number") and (.observedAt|type=="string" and test("^[0-9]{4}-[0-9]{2}-[0-9]{2}T"))))' "$scratch/body" >/dev/null || {
    refuse_public sample_observations body_invalid
    return 1
  }
  fetch "$sample/openapi.json" sample_openapi || return 1
  jq -se 'length==1 and .[0].openapi=="3.1.0" and .[0].info.title=="Harbour observations" and .[0].paths["/api/observations"].get.responses["200"]!=null' "$scratch/body" >/dev/null || {
    refuse_public sample_openapi body_invalid
    return 1
  }
  if [[ "$expected_releases" == true ]]; then
    fetch "$sample/ksail-releases/ui" release_index || return 1
    if ! header_is Content-Security-Policy "default-src 'self'; script-src 'self'; style-src 'self'; connect-src https://api.github.com/repos/devantler-tech/ksail/releases; frame-ancestors https:; object-src 'none'; base-uri 'none'" ||
      ! header_is Referrer-Policy no-referrer || ! header_is X-Content-Type-Options nosniff; then
      refuse_public release_index security_headers
      return 1
    fi
    grep -Fq '<meta name="product-kind" content="ksail-releases"' "$scratch/body" || {
      refuse_public release_index asset_invalid
      return 1
    }
    fetch "$sample/ksail-releases/openapi.json" release_openapi || return 1
    jq -se 'length==1 and .[0].openapi=="3.1.0" and .[0].info.title=="KSail release history" and
      .[0].servers==[{url:"https://api.github.com"}] and (.[0].paths|keys)==["/repos/devantler-tech/ksail/releases"] and
      .[0].paths["/repos/devantler-tech/ksail/releases"].get.responses["200"]!=null' "$scratch/body" >/dev/null || {
      refuse_public release_openapi body_invalid
      return 1
    }
  fi
  fetch "$publisher/healthz" publisher_health || return 1
  [[ $(cat "$scratch/body") == ok && $(wc -c <"$scratch/body") -eq 3 ]] || {
    refuse_public publisher_health body_invalid
    return 1
  }
  local csp="default-src 'self'; connect-src 'none'; frame-src 'none'; frame-ancestors 'none'; object-src 'none'; base-uri 'none'"
  if [[ "$expected_publisher" == true ]]; then
    fetch "$publisher/" publisher_root 307 || return 1
    header_is Location /publisher-review || {
      refuse_public publisher_root asset_invalid
      return 1
    }
  else
    fetch "$publisher/" publisher_root 404 || return 1
  fi
  for path in /publisher-review /publisher.js /publisher.css /preflight-report.js /descriptor.js /metadata.js; do
    case "$path" in
      /publisher-review) role=publisher_index ;;
      /publisher.js) role=publisher_script ;;
      /publisher.css) role=publisher_style ;;
      /preflight-report.js) role=publisher_library ;;
      /descriptor.js) role=descriptor_library ;;
      /metadata.js) role=metadata_library ;;
    esac
    if [[ "$expected_publisher" != true ]]; then
      fetch "$publisher$path" "$role" 404 || return 1
      continue
    fi
    fetch "$publisher$path" "$role" || return 1
    if ! header_is Content-Security-Policy "$csp" || ! header_is Cache-Control no-store ||
      ! header_is Referrer-Policy no-referrer || ! header_is X-Content-Type-Options nosniff; then
      refuse_public "$role" security_headers
      return 1
    fi
    case "$path" in
      /publisher-review)
        if ! { grep -Fq 'id="report-form"' "$scratch/body" && grep -Fq 'id="report-file"' "$scratch/body" &&
          grep -Fq 'id="report-text"' "$scratch/body" && grep -Fq 'id="report-status"' "$scratch/body" &&
          grep -Fq 'src="/metadata.js"' "$scratch/body" && grep -Fq 'src="/descriptor.js"' "$scratch/body" &&
          grep -Fq 'src="/preflight-report.js"' "$scratch/body" && grep -Fq 'src="/publisher.js"' "$scratch/body" &&
          grep -Fq 'href="publisher.css"' "$scratch/body"; }; then
          refuse_public "$role" asset_invalid
          return 1
        fi
        ;;
      /publisher.js) grep -Fq DataProductPreflightReport.parse "$scratch/body" || {
        refuse_public "$role" asset_invalid
        return 1
      } ;;
      /publisher.css) grep -Fq color-scheme: "$scratch/body" || {
        refuse_public "$role" asset_invalid
        return 1
      } ;;
      /preflight-report.js) grep -Fq DataProductPreflightReport "$scratch/body" || {
        refuse_public "$role" asset_invalid
        return 1
      } ;;
      /descriptor.js) grep -Fq DataProductDescriptor "$scratch/body" || {
        refuse_public "$role" asset_invalid
        return 1
      } ;;
      /metadata.js) grep -Fq data-product-ui/v2 "$scratch/body" || {
        refuse_public "$role" asset_invalid
        return 1
      } ;;
    esac
  done
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
  set -euo pipefail
  umask 077

  domain=$1
  expected_releases=$2
  expected_publisher=$3
  [[ "$domain" == platform.devantler.tech ]]
  [[ "$expected_releases" =~ ^(true|false)$ && "$expected_publisher" =~ ^(true|false)$ ]]

  scratch=$(mktemp -d)
  trap 'rm -rf -- "$scratch"' EXIT
  readonly deadline=$((SECONDS + 90)) fetch_seconds=9

  fail() {
    printf 'FAIL: public data product checks ended with %s\n' "$1" >&2
    if [[ -s "$scratch/public-failure" ]]; then
      # The shared probe writes a fixed check name, cause, and numeric statuses.
      cat "$scratch/public-failure" >&2
    fi
    exit 1
  }

  remaining() {
    left=$((deadline - SECONDS))
    ((left > 0)) || fail deadline_exceeded
  }

  public_checks || fail public_contract_incomplete
  printf 'PASS: public Harbour observations, KSail releases (enabled=%s), and Publisher Review (enabled=%s)\n' \
    "$expected_releases" "$expected_publisher"
fi
