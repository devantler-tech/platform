#!/usr/bin/env bash
# Offline controls for scripts/sync-flux-sops-key.sh. A fake kubectl stands in
# for the cluster and a fake age-keygen derives a stand-in public key from each
# identity; the script itself runs unchanged against fixture encrypted files.
set -euo pipefail

root_dir="$(CDPATH='' cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

# Identities are assembled from parts, so the source holds no key-shaped
# literal for the repository's secret scanner to flag.
old_key="$(printf '%s%s' 'AGE-SECRET-KEY-' '1OLDFIXTUREOLDFIXTUREOLDFIXTUREOLDFIXTURE')"
new_key="$(printf '%s%s' 'AGE-SECRET-KEY-' 'PQ-1NEWFIXTURENEWFIXTURENEWFIXTURE')"
recipient_of() { printf 'age1fake%s\n' "$(printf '%s' "$1" | cksum | cut -d' ' -f1)"; }
old_recipient=$(recipient_of "$old_key")
new_recipient=$(recipient_of "$new_key")

bin="$tmp/bin"
mkdir -p "$bin"
cat >"$bin/age-keygen" <<'EOF'
#!/usr/bin/env bash
[[ $# == 2 && $1 == -y ]] || exit 3
while IFS= read -r line; do
  printf 'age1fake%s\n' "$(printf '%s' "$line" | cksum | cut -d' ' -f1)"
done <"$2"
EOF
cat >"$bin/kubectl" <<'EOF'
#!/usr/bin/env bash
# Only the production context and namespace: anything else exits 3.
[[ $1 == --context=admin@prod && $2 == -n && $3 == flux-system && $4 == --request-timeout=25s ]] || exit 3
shift 4
state=$FAKE_DIR
names='apps bootstrap infrastructure-controllers'
case "$*" in
  "replace -f "*)
    printf 'replace\n' >>"$state/calls"
    jq -e '.metadata.name == "sops-age" and .metadata.namespace == "flux-system" and (.data | keys) == ["sops.agekey"]' "$3" >/dev/null || exit 4
    cp "$3" "$state/secret.json"
    ;;
  "get secret sops-age -o json")
    if [[ -n ${FAKE_EXTRA_FIELD:-} ]]; then
      jq '.data["old.agekey"] = "eA=="' "$state/secret.json"
    elif [[ -n ${FAKE_ALTERED:-} ]]; then
      jq '.data["sops.agekey"] = "eA=="' "$state/secret.json"
    else
      cat "$state/secret.json"
    fi
    ;;
  "get kustomizations.kustomize.toolkit.fluxcd.io -o json")
    jq -n --arg names "${FAKE_DECRYPTING-$names}" '{items: (
      [$names | split(" ")[] | select(. != "") | {metadata: {name: .}, spec: {decryption: {provider: "sops", secretRef: {name: "sops-age"}}}}]
      + [{metadata: {name: "infrastructure"}, spec: {}}])}'
    ;;
  "annotate --overwrite --field-manager=sync-flux-sops-key kustomizations.kustomize.toolkit.fluxcd.io/"*" reconcile.fluxcd.io/requestedAt="*)
    name=${4#kustomizations.kustomize.toolkit.fluxcd.io/}
    printf 'annotate %s %s\n' "$name" "${5#reconcile.fluxcd.io/requestedAt=}" >>"$state/calls"
    printf '%s' "${5#reconcile.fluxcd.io/requestedAt=}" >"$state/requested-$name"
    ;;
  "get kustomizations.kustomize.toolkit.fluxcd.io/"*" -o json")
    name=${2#kustomizations.kustomize.toolkit.fluxcd.io/}
    handled=old
    [[ -n ${FAKE_NEVER_HANDLED:-} || ! -f $state/requested-$name ]] || handled=$(<"$state/requested-$name")
    ready=True reason=ReconciliationSucceeded
    [[ $name != "${FAKE_FAILED:-}" ]] || { ready=False; reason=BuildFailed; }
    jq -n --arg h "$handled" --arg s "$ready" --arg r "$reason" \
      '{status: {lastHandledReconcileAt: $h, conditions: [{type: "Ready", status: $s, reason: $r}]}}'
    ;;
  *) exit 3 ;;
esac
EOF
chmod +x "$bin/age-keygen" "$bin/kubectl"

# A repository root holding the script and fixture encrypted files only.
repo="$tmp/repo"
mkdir -p "$repo/scripts"
cp "$root_dir/scripts/sync-flux-sops-key.sh" "$repo/scripts/"
write_file() { # <path> <recipient>...
  local path="$repo/$1"
  shift
  mkdir -p "$(dirname "$path")"
  {
    printf 'apiVersion: v1\nkind: Secret\nstringData:\n  key: ENC[AES256_GCM,data:x,type:str]\nsops:\n  age:\n'
    for r in "$@"; do printf '    - recipient: %s\n      enc: |\n        x\n' "$r"; done
  } >"$path"
}
reset_files() {
  rm -rf "$repo/k8s"
  write_file k8s/clusters/prod/bootstrap/secret.enc.yaml "$old_recipient"
  write_file k8s/providers/hetzner/apps/mail/secret.enc.yaml "$old_recipient" "$new_recipient"
  write_file k8s/clusters/local/bootstrap/secret.enc.yaml age1fakelocalonly
}

run_case() { # <name> <expected exit> <expected output pattern> [env...]
  local name=$1 want=$2 pattern=$3
  shift 3
  local work="$tmp/work-$name" state="$tmp/state-$name" out="$tmp/out-$name" code=0
  mkdir -p "$work" "$state"
  : >"$work/kubeconfig"
  : >"$state/calls"
  env PATH="$bin:$PATH" FAKE_DIR="$state" KUBECONFIG="$work/kubeconfig" \
    SOPS_AGE_KEY="$(printf '# created: fixture\n%s\n\n%s\n' "$old_key" "$new_key")" SYNC_TOKEN=sync-flux-sops-key-1-1 \
    SYNC_WAIT_SECONDS=0 SYNC_POLL_SECONDS=0 "$@" \
    bash "$repo/scripts/sync-flux-sops-key.sh" "$work" >"$out" 2>&1 || code=$?
  [[ $code == "$want" ]] || {
    cat "$out" >&2
    fail "$name: exit $code, want $want"
  }
  grep -qE -- "$pattern" "$out" || {
    cat "$out" >&2
    fail "$name: output does not match $pattern"
  }
  ! grep -q 'SECRET-KEY' "$out" || fail "$name: printed an identity"
  last_state=$state
}

reset_files
run_case synced 0 "^FLUX_SOPS_KEY=SYNCED recipients=$old_recipient,$new_recipient kustomizations=apps,bootstrap,infrastructure-controllers$"
jq -j '.data["sops.agekey"] | @base64d' "$last_state/secret.json" >"$tmp/stored"
printf '%s\n%s\n' "$old_key" "$new_key" | cmp -s - "$tmp/stored" || fail "synced: the Secret holds more or less than the identities"
grep -qx 'annotate bootstrap sync-flux-sops-key-1-1' "$last_state/calls" || fail "synced: bootstrap was not asked to reconcile"
! grep -q 'annotate infrastructure ' "$last_state/calls" || fail "synced: a Kustomization without decryption was annotated"
[[ $(head -1 "$last_state/calls") == replace ]] || fail "synced: annotated before writing the Secret"

# The cluster must open every production file; the local overlay is not checked.
run_case new-only-before-switch 2 'stage=coverage$' SOPS_AGE_KEY="$new_key"
! grep -q replace "$last_state/calls" || fail "new-only-before-switch: wrote the Secret"
run_case old-only 0 "recipients=$old_recipient kustomizations=" SOPS_AGE_KEY="$old_key"
write_file k8s/clusters/prod/bootstrap/secret.enc.yaml "$new_recipient"
run_case new-only-after-switch 0 "recipients=$new_recipient kustomizations=" SOPS_AGE_KEY="$new_key"
run_case old-only-after-switch 2 'stage=coverage$' SOPS_AGE_KEY="$old_key"
write_file k8s/clusters/prod/bootstrap/secret.enc.yaml
run_case file-without-recipients 2 'stage=coverage$'
rm -rf "$repo/k8s/clusters/prod" "$repo/k8s/providers/hetzner"
run_case no-production-files 2 'stage=coverage$'
reset_files

run_case foreign-line 2 'stage=keys$' SOPS_AGE_KEY="$(printf '%s\nnot-a-key\n' "$old_key")"
! grep -q replace "$last_state/calls" || fail "foreign-line: wrote the Secret"
run_case comments-only 2 'stage=keys$' SOPS_AGE_KEY='# nothing here'
run_case duplicate 2 'stage=keys$' SOPS_AGE_KEY="$(printf '%s\n%s\n' "$old_key" "$old_key")"
run_case crlf 0 'FLUX_SOPS_KEY=SYNCED' SOPS_AGE_KEY="$(printf '%s\r\n%s\r\n' "$old_key" "$new_key")"
run_case bad-token 2 'stage=input$' SYNC_TOKEN='Bad Token'
run_case no-key 2 'stage=input$' SOPS_AGE_KEY=

run_case extra-field 2 'stage=write$' FAKE_EXTRA_FIELD=1
grep -q annotate "$last_state/calls" && fail "extra-field: reconciled after a failed read-back"
run_case altered 2 'stage=write$' FAKE_ALTERED=1
run_case nothing-decrypts 2 'stage=reconcile$' FAKE_DECRYPTING=
run_case build-failed 2 'stage=decrypt kustomization=bootstrap reason=BuildFailed$' FAKE_FAILED=bootstrap
run_case never-handled 2 'stage=decrypt timeout$' FAKE_NEVER_HANDLED=1

printf 'PASS: sync-flux-sops-key (%s cases)\n' 18
