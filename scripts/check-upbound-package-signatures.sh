#!/usr/bin/env bash
# Verify the proposed Upbound Crossplane provider packages before merge (#4189).
#
# The first-party check (check-first-party-package-signatures.sh) covers only
# ghcr.io/devantler-tech packages. The Upbound AWS providers hold the platform's
# AWS CI identity, so a swapped or tampered package would run with it. Upbound
# signs every release keylessly from one build workflow, so each rendered
# xpkg.upbound.io/upbound/ package must carry a signature from exactly that
# workflow.
#
# Every run also proves the check is not vacuous. A deliberately wrong identity
# must be refused, and the real identity must still verify afterwards. The
# recheck uses the same pinned package and signature evidence as the refusal.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root"

# Upbound's signing identity, read with `cosign verify` on
# provider-family-aws:v2.6.1 and provider-aws-iam:v2.6.1 (2026-09-25).
UPBOUND_ISSUER='https://token.actions.githubusercontent.com'
UPBOUND_IDENTITY='https://github.com/upbound/upbound-official-build/.github/workflows/supplychain.yml@refs/heads/main'
WRONG_IDENTITY='https://github.com/upbound/NOT-A-REAL-REPO/.github/workflows/supplychain.yml@refs/heads/main'
UPBOUND_PREFIX='xpkg.upbound.io/upbound/'
cosign="${COSIGN:-cosign}"

rendered=""
while [[ $# -gt 0 ]]; do
  [[ $# -ge 2 && "$1" == --rendered ]] || {
    echo 'expected --rendered PATH' >&2
    exit 2
  }
  rendered="$2"
  shift 2
done

scratch="$(mktemp -d)"
trap 'rm -rf "$scratch"' EXIT
if [[ -z "$rendered" ]]; then
  rendered="$scratch/rendered.yaml"
  # The same layers the first-party check renders: Flux reconciles them
  # separately, so building clusters/prod alone yields no Provider objects.
  for layer in k8s/clusters/prod k8s/clusters/prod/bootstrap \
    k8s/providers/hetzner/infrastructure/controllers \
    k8s/providers/hetzner/infrastructure k8s/providers/hetzner/infrastructure/tenants \
    k8s/providers/hetzner/apps; do
    if ! kubectl kustomize "$layer" >>"$rendered"; then
      echo "UNKNOWN: could not render $layer" >&2
      exit 1
    fi
    printf '\n---\n' >>"$rendered"
  done
fi

yq ea -r 'select(.apiVersion == "pkg.crossplane.io/v1" and .kind == "Provider") | .spec.package' \
  "$rendered" >"$scratch/all.txt"

# The providers that run with the platform's AWS CI identity, and the Upbound
# repository each must come from. A prefix filter alone would skip one that was
# repointed to another registry and still pass on the other, so each is checked
# by name: it must be rendered exactly once, from its own repository.
expected_repository() {
  case "$1" in
    provider-aws-iam) echo "${UPBOUND_PREFIX}provider-aws-iam" ;;
    upbound-provider-family-aws) echo "${UPBOUND_PREFIX}provider-family-aws" ;;
    upbound-provider-aws-sesv2) echo "${UPBOUND_PREFIX}provider-aws-sesv2" ;;
    *) return 1 ;;
  esac
}
for name in provider-aws-iam upbound-provider-family-aws upbound-provider-aws-sesv2; do
  repository="$(expected_repository "$name")"
  yq ea -r "select(.apiVersion == \"pkg.crossplane.io/v1\" and .kind == \"Provider\" and .metadata.name == \"$name\") | .spec.package" \
    "$rendered" >"$scratch/named.txt"
  if [[ "$(wc -l <"$scratch/named.txt" | tr -d ' ')" -ne 1 ]]; then
    echo "FAIL: expected exactly one rendered Provider named $name" >&2
    exit 1
  fi
  package="$(cat "$scratch/named.txt")"
  if [[ "$package" != "$repository:"* && "$package" != "$repository@"* ]]; then
    echo "FAIL: Provider $name must use $repository, but renders $package" >&2
    exit 1
  fi
done

# Every Upbound package is verified. A prefix match, so a lookalike registry or
# organisation never qualifies.
{ grep -E "^xpkg\\.upbound\\.io/upbound/" "$scratch/all.txt" || [[ $? -eq 1 ]]; } | sort -u >"$scratch/packages.txt"
count="$(wc -l <"$scratch/packages.txt" | tr -d ' ')"

registry_started=false
before_registry_read() {
  # Keep pacing for the public registry, including fallback checks. The
  # three checks on an already downloaded bundle use local trust material.
  if [[ "$registry_started" == true ]]; then
    sleep 30 || {
      echo 'FAIL: registry pacing wait failed' >&2
      exit 1
    }
  fi
  registry_started=true
}

verify_remote() {
  before_registry_read
  "$cosign" verify --certificate-oidc-issuer "$UPBOUND_ISSUER" --certificate-identity "$1" \
    "$2" >/dev/null 2>"$scratch/cosign.log"
}

verify_bundle() {
  "$cosign" verify-blob --certificate-oidc-issuer "$UPBOUND_ISSUER" --certificate-identity "$1" \
    --trusted-root "$trusted_root" --bundle "$scratch/bundle.json" "$scratch/payload.json" \
    >/dev/null 2>"$scratch/cosign.log"
}

verify_controls() {
  local verifier=$1 package=$2 pinned=$3
  if "$verifier" "$WRONG_IDENTITY" "$pinned"; then
    echo "UNKNOWN: $package verified against a deliberately wrong identity — the check proves nothing" >&2
    exit 1
  fi
  if ! "$verifier" "$UPBOUND_IDENTITY" "$pinned"; then
    echo "UNKNOWN: $package stopped verifying after the negative control, so its refusal is unproven" >&2
    exit 1
  fi
}

verify_online() {
  local package=$1 pinned=$2
  if ! verify_remote "$UPBOUND_IDENTITY" "$pinned"; then
    echo "FAIL: could not verify $package with Upbound's build identity" >&2
    tail -n 5 "$scratch/cosign.log" >&2
    exit 1
  fi
  verify_controls verify_remote "$package" "$pinned"
}

export TUF_ROOT="$scratch/tuf"
trusted_root="$TUF_ROOT/tuf-repo-cdn.sigstore.dev/targets/trusted_root.json"

make_local_bundle() {
  local digest=$1 claimed_digest
  # Import the legacy wire format with Cosign. If this envelope needs a
  # different verification path, use the complete native OCI check below.
  jq -erj '.Payload' "$scratch/signature.json" | base64 -d >"$scratch/payload.json" || return 1
  claimed_digest="$(jq -ser '
    select(length==1)|.[0]|select(.critical.type=="cosign container image signature") |
    .critical.image["docker-manifest-digest"]|select(type=="string" and test("^sha256:[a-f0-9]{64}$"))
  ' "$scratch/payload.json")" || return 1
  if [[ "$claimed_digest" != "$digest" ]]; then
    echo 'FAIL: a downloaded signature describes a different package digest' >&2
    exit 1
  fi
  jq -erj '.Cert.Raw' "$scratch/signature.json" | base64 -d |
    openssl x509 -inform DER -out "$scratch/certificate.pem" || return 1
  jq -e --rawfile cert "$scratch/certificate.pem" '
    select(.RFC3161Timestamp==null and (.Bundle|type)=="object") |
    {base64Signature:.Base64Signature,cert:($cert|@base64),rekorBundle:.Bundle}
  ' "$scratch/signature.json" >"$scratch/legacy.json" || return 1
  "$cosign" bundle create --bundle "$scratch/legacy.json" --artifact "$scratch/payload.json" \
    --out "$scratch/bundle.json" >"$scratch/bundle.log" 2>&1 || return 1
  jq -e 'any(.verificationMaterial.tlogEntries[]?; .inclusionProof!=null)' "$scratch/bundle.json" >/dev/null
}

verify_downloaded() {
  local package=$1 pinned=$2 digest=$3 signature
  before_registry_read
  "$cosign" download signature "$pinned" >"$scratch/signatures.jsonl" 2>"$scratch/cosign.log" || return 1
  jq -sce 'select(length>0 and all(.[];type=="object"))|.[]' \
    "$scratch/signatures.jsonl" >"$scratch/records.jsonl" || return 1
  if [[ ! -s "$trusted_root" ]]; then
    "$cosign" initialize >"$scratch/tuf.log" 2>&1 && [[ -s "$trusted_root" ]] || return 1
  fi
  while IFS= read -r signature; do
    printf '%s\n' "$signature" >"$scratch/signature.json"
    make_local_bundle "$digest" && verify_bundle "$UPBOUND_IDENTITY" || return 1
    verify_controls verify_bundle "$package" "$pinned"
  done <"$scratch/records.jsonl"
}

while IFS= read -r package; do
  before_registry_read
  if ! go tool crane digest "$package" >"$scratch/digest.txt" 2>"$scratch/registry.log"; then
    echo "FAIL: could not resolve the manifest digest of $package" >&2
    tail -n 5 "$scratch/registry.log" >&2
    exit 1
  fi
  digest="$(cat "$scratch/digest.txt")"
  if [[ ! "$digest" =~ ^sha256:[a-f0-9]{64}$ || ( "$package" == *@* && "${package##*@}" != "$digest" ) ]]; then
    echo "FAIL: invalid manifest digest for $package" >&2
    exit 1
  fi
  repository="${package%@*}"
  pinned="${repository%:*}@$digest"
  if verify_downloaded "$package" "$pinned" "$digest"; then
    echo "PASS $package (downloaded signatures)"
  else
    # Keep the native OCI verifier for signature formats this path cannot
    # import. Both paths use the same immutable manifest selection.
    verify_online "$package" "$pinned"
    echo "PASS $package (OCI verification)"
  fi
done <"$scratch/packages.txt"
echo "$count Upbound package signatures verified, and each refused a wrong identity"
