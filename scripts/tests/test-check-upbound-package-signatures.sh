#!/usr/bin/env bash
# Hermetic tests for scripts/check-upbound-package-signatures.sh (#4189).
# cosign is substituted; CI runs the real check against the real registry.
set -euo pipefail
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root"
scratch="$(mktemp -d)"
trap 'rm -rf "$scratch"' EXIT

good_identity='https://github.com/upbound/upbound-official-build/.github/workflows/supplychain.yml@refs/heads/main'

cat >"$scratch/rendered.yaml" <<'YAML'
apiVersion: pkg.crossplane.io/v1
kind: Provider
metadata:
  name: upbound-provider-family-aws
spec:
  package: xpkg.upbound.io/upbound/provider-family-aws:v2.6.1
---
apiVersion: pkg.crossplane.io/v1
kind: Provider
metadata:
  name: provider-aws-iam
spec:
  package: xpkg.upbound.io/upbound/provider-aws-iam:v2.6.1
---
apiVersion: pkg.crossplane.io/v1
kind: Provider
metadata:
  name: upbound-provider-aws-sesv2
spec:
  package: xpkg.upbound.io/upbound/provider-aws-sesv2:v2.6.1
---
apiVersion: pkg.crossplane.io/v1
kind: Provider
metadata:
  name: provider-upjet-github
spec:
  package: ghcr.io/crossplane-contrib/provider-upjet-github:v0.20.0
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: not-a-provider
data:
  package: xpkg.upbound.io/upbound/not-a-provider:v1.0.0
YAML

cat >"$scratch/lookalikes.yaml" <<'YAML'
apiVersion: pkg.crossplane.io/v1
kind: Provider
metadata:
  name: upbound-provider-family-aws
spec:
  package: xpkg.upbound.io/upbound-evil/provider-family-aws:v2.6.1
---
apiVersion: pkg.crossplane.io/v1
kind: Provider
metadata:
  name: provider-aws-iam
spec:
  package: evil.example/xpkg.upbound.io/upbound/provider-family-aws:v2.6.1
YAML

# A privileged provider repointed to another registry, beside one that still
# verifies: the prefix filter alone would skip it and pass on the other.
sed "s|package: xpkg.upbound.io\/upbound\/provider-aws-iam:v2.6.1|package: ghcr.io\/evil\/provider-aws-iam:v2.6.1|" \
  "$scratch/rendered.yaml" >"$scratch/repointed.yaml"
# A privileged provider that is no longer rendered at all.
yq ea 'select(.metadata.name != "provider-aws-iam")' "$scratch/rendered.yaml" >"$scratch/missing.yaml"
# The SES provider holds the same AWS credential, so it is guarded by name too.
sed "s|package: xpkg.upbound.io\/upbound\/provider-aws-sesv2:v2.6.1|package: ghcr.io\/evil\/provider-aws-sesv2:v2.6.1|" \
  "$scratch/rendered.yaml" >"$scratch/repointed-sesv2.yaml"
yq ea 'select(.metadata.name != "upbound-provider-aws-sesv2")' "$scratch/rendered.yaml" >"$scratch/missing-sesv2.yaml"
sed 's|provider-aws-iam:v2.6.1|provider-aws-iam@sha256:ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff|' \
  "$scratch/rendered.yaml" >"$scratch/bad-pin.yaml"

digest=sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
export TEST_ROOT="$scratch" TEST_DIGEST="$digest" TEST_GOOD_IDENTITY="$good_identity"

cat >"$scratch/go" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
[[ "$#" == 4 && "$1 $2 $3" == 'tool crane digest' && "$4" == xpkg.upbound.io/upbound/* ]]
echo resolve >>"$TEST_ROOT/events.log"
case "${COSIGN_MODE:-normal}" in
  bad-resolution) echo 'not a digest' ;;
  *) echo "$TEST_DIGEST" ;;
esac
SH

cat >"$scratch/openssl" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
[[ "$1 $2 $3 $4" == 'x509 -inform DER -out' ]]
[[ "$(cat)" == x ]]
printf '%s\n' 'test certificate' >"$5"
SH

# Substitute transport and Cosign, keeping the real gate's package and digest
# binding, sequencing, and refusal decisions in the test path.
cat >"$scratch/cosign" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
mode=${COSIGN_MODE:-normal}
case "$1" in
  download)
    [[ "$#" == 3 && "$2" == signature && "$3" == xpkg.upbound.io/upbound/*@"$TEST_DIGEST" ]]
    [[ "$(tail -n 1 "$TEST_ROOT/events.log")" == sleep:30 ]]
    printf '%s\n' download >>"$TEST_ROOT/events.log"
    printf '%s\n' "$3" >>"$TEST_ROOT/calls.log"
    case "$mode" in
      traditional|burst|wait-fails|control-wait-fails|outage-after-first|unsigned-iam) exit 1 ;;
      registry-rate-limit) echo 'unexpected status code 429 Too Many Requests' >&2; exit 1 ;;
      empty|no-evidence) exit 0 ;;
      malformed) printf '{'; exit 0 ;;
    esac
    digest=$TEST_DIGEST
    [[ "$mode" != wrong-digest ]] || digest=sha256:ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff
    payload=$(jq -nc --arg digest "$digest" '{critical:{type:"cosign container image signature",image:{"docker-manifest-digest":$digest}}}')
    record=$(jq -nc --arg payload "$payload" '{Payload:($payload|@base64),Cert:{Raw:"eA=="},Base64Signature:"eA==",Bundle:{}}')
    if [[ "$mode" == multiple ]]; then
      printf '%s\n%s\n' "$record" "$record"
    else
      # A complete JSON value needs verification even without the final LF.
      printf '%s' "$record"
    fi
    ;;
  initialize)
    mkdir -p "$TUF_ROOT/tuf-repo-cdn.sigstore.dev/targets"
    printf '{}\n' >"$TUF_ROOT/tuf-repo-cdn.sigstore.dev/targets/trusted_root.json"
    ;;
  bundle)
    [[ "$2 $3 $5 $7" == 'create --bundle --artifact --out' && -s "$4" && -s "$6" ]]
    printf '{"verificationMaterial":{"tlogEntries":[{"inclusionProof":{}}]}}\n' >"$8"
    ;;
  verify-blob)
    [[ "$2 $4 $6 $8" == '--certificate-oidc-issuer --certificate-identity --trusted-root --bundle' ]]
    [[ "$3" == https://token.actions.githubusercontent.com && -s "$7" && -s "$9" && -s "${10}" ]]
    echo verify-blob >>"$TEST_ROOT/events.log"
    [[ "$5" == "$TEST_GOOD_IDENTITY" || "$mode" == accepts-anything ]]
    ;;
  verify)
    [[ "$2 $4" == '--certificate-oidc-issuer --certificate-identity' ]]
    [[ "$3" == https://token.actions.githubusercontent.com && "$6" == xpkg.upbound.io/upbound/*@"$TEST_DIGEST" ]]
    [[ "$(tail -n 1 "$TEST_ROOT/events.log")" == sleep:30 ]]
    echo verify >>"$TEST_ROOT/events.log"
    calls=$(grep -c '^verify$' "$TEST_ROOT/events.log")
    if [[ "$mode" == registry-rate-limit ]]; then
      echo 'unexpected status code 429 Too Many Requests' >&2
      exit 1
    fi
    [[ "$mode" != no-evidence ]] || exit 1
    if [[ "$mode" == unsigned-iam && "$6" == *provider-aws-iam* ]]; then
      echo 'none of the expected identities matched what was in the certificate' >&2
      exit 1
    fi
    [[ "$5" == "$TEST_GOOD_IDENTITY" && ( "$mode" != outage-after-first || "$calls" -eq 1 ) ]]
    ;;
  *) exit 99 ;;
esac
SH
chmod +x "$scratch/cosign" "$scratch/go" "$scratch/openssl"
export COSIGN="$scratch/cosign"

# Exercise the real pacing boundary without waiting in an offline test. No
# production environment variable may reduce the fixed interval.
cat >"$scratch/sleep" <<SH
#!/usr/bin/env bash
set -euo pipefail
[[ "\$#" -eq 1 && "\$1" == 30 ]] || exit 99
echo sleep:30 >>"$scratch/events.log"
if [[ "\${COSIGN_MODE:-normal}" == control-wait-fails ]]; then
  waits=\$(grep -c '^sleep:30$' "$scratch/events.log")
  [[ "\$waits" -ne 3 ]] || exit 1
fi
[[ "\${COSIGN_MODE:-normal}" != wait-fails ]]
SH
chmod +x "$scratch/sleep"
export PATH="$scratch:$PATH"

failures=0
# expect NAME WANT_STATUS WANT_TEXT FIXTURE [MODE]
expect() {
  local name="$1" want="$2" text="$3" fixture="$4" mode="${5:-normal}" status=0
  : >"$scratch/calls.log"
  : >"$scratch/events.log"
  COSIGN_MODE="$mode" bash scripts/check-upbound-package-signatures.sh --rendered "$fixture" \
    >"$scratch/out.log" 2>&1 || status=$?
  if [[ "$status" -ne "$want" ]] || ! grep -qF -- "$text" "$scratch/out.log"; then
    echo "FAIL: $name — exit $status (want $want), output:" >&2
    sed 's/^/  /' "$scratch/out.log" >&2
    failures=$((failures + 1))
    return
  fi
  echo "ok: $name"
}

expect 'every signed Upbound package verifies' 0 \
  '3 Upbound package signatures verified' "$scratch/rendered.yaml"
if [[ "$(cat "$scratch/events.log")" != $'resolve\nsleep:30\ndownload\nverify-blob\nverify-blob\nverify-blob\nsleep:30\nresolve\nsleep:30\ndownload\nverify-blob\nverify-blob\nverify-blob\nsleep:30\nresolve\nsleep:30\ndownload\nverify-blob\nverify-blob\nverify-blob' ]]; then
  echo 'FAIL: every registry read must be paced, with all controls using the downloaded bundle' >&2
  failures=$((failures + 1))
fi
if grep -qv '^xpkg\.upbound\.io/upbound/provider-\(family-aws\|aws-iam\|aws-sesv2\)@sha256:[a-f0-9]\{64\}$' "$scratch/calls.log"; then
  echo 'FAIL: a non-Upbound or non-Provider reference was sent to cosign:' >&2
  sed 's/^/  /' "$scratch/calls.log" >&2
  failures=$((failures + 1))
fi
expect 'a package not signed by Upbound is refused' 1 \
  'FAIL: could not verify xpkg.upbound.io/upbound/provider-aws-iam:v2.6.1' "$scratch/rendered.yaml" unsigned-iam
expect 'a verifier that accepts any identity is caught' 1 \
  'verified against a deliberately wrong identity' "$scratch/rendered.yaml" accepts-anything
expect 'multiple signature envelopes are each verified' 0 \
  '3 Upbound package signatures verified' "$scratch/rendered.yaml" multiple
if [[ "$(grep -c '^verify-blob$' "$scratch/events.log")" -ne 18 ]]; then
  echo 'FAIL: a signature was not exercised through all three local checks' >&2
  failures=$((failures + 1))
fi
expect 'an invalid manifest resolution is refused' 1 \
  'invalid manifest digest' "$scratch/rendered.yaml" bad-resolution
expect 'an explicitly pinned digest must match the resolved manifest' 1 \
  'invalid manifest digest' "$scratch/bad-pin.yaml"
expect 'a signed envelope for a different digest is refused' 1 \
  'a downloaded signature describes a different package digest' "$scratch/rendered.yaml" wrong-digest
if grep -q '^verify$' "$scratch/events.log"; then
  echo 'FAIL: a different digest was retried through the OCI verifier' >&2
  failures=$((failures + 1))
fi
expect 'an outage during the negative control is not read as a refusal' 1 \
  'stopped verifying after the negative control' "$scratch/rendered.yaml" outage-after-first
expect 'the original strict verifier still works when signatures cannot be read as bundles' 0 \
  '3 Upbound package signatures verified' "$scratch/rendered.yaml" burst
expect 'an empty signature response requires full OCI verification' 0 \
  '3 Upbound package signatures verified' "$scratch/rendered.yaml" empty
expect 'a malformed signature response requires full OCI verification' 0 \
  '3 Upbound package signatures verified' "$scratch/rendered.yaml" malformed
expect 'missing signature evidence and a failed OCI verification block the gate' 1 \
  'FAIL: could not verify' "$scratch/rendered.yaml" no-evidence
expect 'an HTTP 429 is not reported as an unsigned package' 1 \
  'FAIL: could not verify' "$scratch/rendered.yaml" registry-rate-limit
if grep -qF 'is not signed' "$scratch/out.log"; then
  echo 'FAIL: transport failure was reported as an unsigned package' >&2
  failures=$((failures + 1))
fi
expect 'a failed pacing wait does not permit another verifier call' 1 \
  'registry pacing wait failed' "$scratch/rendered.yaml" wait-fails
if [[ -s "$scratch/calls.log" ]]; then
  echo 'FAIL: verifier ran after the pacing wait failed' >&2
  failures=$((failures + 1))
fi
expect 'a failed wait before the negative control stops the whole gate' 1 \
  'registry pacing wait failed' "$scratch/rendered.yaml" control-wait-fails
if [[ "$(grep -c '^verify$' "$scratch/events.log")" -ne 1 ]] ||
  grep -qF '3 Upbound package signatures verified' "$scratch/out.log"; then
  echo 'FAIL: a missing negative control was accepted after a failed wait' >&2
  failures=$((failures + 1))
fi
expect 'a privileged provider repointed to another registry is refused' 1 \
  'Provider provider-aws-iam must use xpkg.upbound.io/upbound/provider-aws-iam' "$scratch/repointed.yaml"
expect 'a privileged provider that is not rendered is refused' 1 \
  'expected exactly one rendered Provider named provider-aws-iam' "$scratch/missing.yaml"
expect 'the SES provider repointed to another registry is refused' 1 \
  'Provider upbound-provider-aws-sesv2 must use xpkg.upbound.io/upbound/provider-aws-sesv2' "$scratch/repointed-sesv2.yaml"
expect 'the SES provider that is not rendered is refused' 1 \
  'expected exactly one rendered Provider named upbound-provider-aws-sesv2' "$scratch/missing-sesv2.yaml"
expect 'a lookalike registry or organisation is not Upbound' 1 \
  'must use xpkg.upbound.io/upbound/provider-' "$scratch/lookalikes.yaml"

if [[ "$failures" -ne 0 ]]; then
  echo "$failures case(s) failed" >&2
  exit 1
fi
echo 'all Upbound package signature check cases passed'
