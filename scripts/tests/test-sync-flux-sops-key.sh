#!/usr/bin/env bash
# Offline controls for scripts/sync-flux-sops-key.sh. A fake kubectl stands in
# for the cluster, a fake age-keygen derives a stand-in public key from each
# identity, and a fake age opens a fixture envelope only for the identity whose
# key it was written for; the script itself runs unchanged against fixture
# encrypted files.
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
  if [[ $line == *MALFORMED-FIXTURE ]]; then
    printf 'age-keygen: rejected identity %s\n' "$line" >&2
    exit 1
  fi
  printf 'age1fake%s\n' "$(printf '%s' "$line" | cksum | cut -d' ' -f1)"
done <"$2"
EOF
# An envelope is the line "wrapped-for: <recipient>"; it opens when an identity
# in the file derives that recipient, and its data key goes to stdout.
cat >"$bin/age" <<'EOF'
#!/usr/bin/env bash
[[ $# == 3 && $1 == --decrypt && $2 == --identity ]] || exit 3
want=$(sed -n 's/^wrapped-for: //p')
[[ -n $want ]] || exit 1
while IFS= read -r line; do
  if [[ age1fake$(printf '%s' "$line" | cksum | cut -d' ' -f1) == "$want" ]]; then
    printf 'data-key\n'
    exit 0
  fi
done <"$3"
exit 1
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
    jq -n --arg names "${FAKE_DECRYPTING-$names}" --arg suspended "${FAKE_SUSPENDED:-}" '{items: (
      [$names | split(" ")[] | select(. != "") | {metadata: {name: .}, spec: ({decryption: {provider: "sops",
        secretRef: {name: "sops-age"}}} + (if . == $suspended then {suspend: true} else {} end))}]
      + [{metadata: {name: "infrastructure"}, spec: {suspend: true}}])}'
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
    # The layer named in FAKE_WAITING waits for a dependency, the one in
    # FAKE_RECONCILING is still at work, and the one in FAKE_RESUMED was
    # suspended and resumed between polls, so it shows the request handled with
    # a Ready=True from an older generation; each for its first FAKE_POLLS reads.
    polls=$(($(cat "$state/polls-$name" 2>/dev/null || echo 0) + 1))
    echo "$polls" >"$state/polls-$name"
    generation=4 ready_generation=4
    if ((polls <= ${FAKE_POLLS:-2})); then
      [[ $name != "${FAKE_WAITING:-}" ]] || { ready=False; reason=DependencyNotReady; }
      [[ $name != "${FAKE_RECONCILING:-}" ]] || { ready=Unknown; reason=Progressing; }
      [[ $name != "${FAKE_RESUMED:-}" ]] || ready_generation=2
    fi
    # FAKE_SUSPENDED_LATER is suspended after the listing, yet still reports
    # the request handled and its old Ready=True.
    suspend=false
    [[ $name != "${FAKE_SUSPENDED_LATER:-}" ]] || suspend=true
    jq -n --arg h "$handled" --arg s "$ready" --arg r "$reason" --argjson suspend "$suspend" \
      --argjson g "$generation" --argjson rg "$ready_generation" \
      '{metadata: {generation: $g}, spec: {suspend: $suspend}, status: {lastHandledReconcileAt: $h,
        conditions: [{type: "Ready", status: $s, reason: $r, observedGeneration: $rg}]}}'
    ;;
  *) exit 3 ;;
esac
EOF
chmod +x "$bin/age" "$bin/age-keygen" "$bin/kubectl"

# A repository root holding the script and fixture encrypted files only.
repo="$tmp/repo"
mkdir -p "$repo/scripts"
cp "$root_dir/scripts/sync-flux-sops-key.sh" "$repo/scripts/"
write_file() { # <path> <recipient>[/<recipient its envelope was written for>]...
  local path="$repo/$1" r
  shift
  mkdir -p "$(dirname "$path")"
  {
    printf 'apiVersion: v1\nkind: Secret\nstringData:\n  key: ENC[AES256_GCM,data:x,type:str]\nsops:\n  age:\n'
    for r in "$@"; do
      printf '    - recipient: %s\n      enc: |\n        wrapped-for: %s\n' "${r%%/*}" "${r#*/}"
    done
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
  if [[ $want == 2 ]]; then
    [[ $(grep -c '^FLUX_SOPS_KEY=UNVERIFIED ' "$out") == 1 ]] || fail "$name: expected one failure summary"
  fi
  last_state=$state
}

reset_files
run_case synced 0 "^FLUX_SOPS_KEY=SYNCED recipients=$old_recipient,$new_recipient kustomizations=apps,bootstrap,infrastructure-controllers$"
jq -j '.data["sops.agekey"] | @base64d' "$last_state/secret.json" >"$tmp/stored"
printf '%s\n%s\n' "$old_key" "$new_key" | cmp -s - "$tmp/stored" || fail "synced: the Secret holds more or less than the identities"
grep -qx 'annotate bootstrap sync-flux-sops-key-1-1' "$last_state/calls" || fail "synced: bootstrap was not asked to reconcile"
! grep -q 'annotate infrastructure ' "$last_state/calls" || fail "synced: a Kustomization without decryption was annotated"
[[ $(head -1 "$last_state/calls") == replace ]] || fail "synced: annotated before writing the Secret"

# The cluster must open every encrypted file outside the local cluster's
# directory, which alone is not encrypted to the production key.
bootstrap='stage=coverage file=k8s/clusters/prod/bootstrap/secret.enc.yaml$'
run_case new-only-before-switch 2 "$bootstrap" SOPS_AGE_KEY="$new_key"
! grep -q replace "$last_state/calls" || fail "new-only-before-switch: wrote the Secret"
run_case old-only 0 "recipients=$old_recipient kustomizations=" SOPS_AGE_KEY="$old_key"
write_file k8s/clusters/prod/bootstrap/secret.enc.yaml "$new_recipient"
run_case new-only-after-switch 0 "recipients=$new_recipient kustomizations=" SOPS_AGE_KEY="$new_key"
run_case old-only-after-switch 2 "$bootstrap" SOPS_AGE_KEY="$old_key"
# A recipient edited by hand: listed as the new key, still wrapped for the old.
write_file k8s/clusters/prod/bootstrap/secret.enc.yaml "$new_recipient/$old_recipient"
run_case recipient-without-envelope 2 "$bootstrap" SOPS_AGE_KEY="$new_key"
! grep -q replace "$last_state/calls" || fail "recipient-without-envelope: wrote the Secret"
write_file k8s/clusters/prod/bootstrap/secret.enc.yaml
run_case file-without-recipients 2 "$bootstrap"
# A file after the first one that does not open stops the run too.
reset_files
write_file k8s/clusters/prod/bootstrap/secret.enc.yaml "$new_recipient"
write_file k8s/providers/hetzner/apps/mail/secret.enc.yaml "$old_recipient"
run_case later-file 2 'stage=coverage file=k8s/providers/hetzner/apps/mail/secret.enc.yaml$' SOPS_AGE_KEY="$new_key"
! grep -q replace "$last_state/calls" || fail "later-file: wrote the Secret"
# A base, which production builds, encrypted by the catch-all rule as .enc.yml.
reset_files
write_file k8s/bases/apps/example/secret.enc.yml age1fakeother
run_case base-file 2 'stage=coverage file=k8s/bases/apps/example/secret.enc.yml$'
! grep -q replace "$last_state/calls" || fail "base-file: wrote the Secret"
reset_files
rm -rf "$repo/k8s/clusters/prod" "$repo/k8s/providers/hetzner"
run_case no-production-files 2 'stage=coverage$'
! grep -q replace "$last_state/calls" || fail "no-production-files: wrote the Secret"
reset_files

# The refused line holds an identity, so printing it would fail the leak check.
run_case foreign-line 2 'stage=keys$' SOPS_AGE_KEY="$(printf '%s\n  %s\n' "$old_key" "$new_key")"
! grep -q replace "$last_state/calls" || fail "foreign-line: wrote the Secret"
run_case malformed-identity 2 'stage=keys$' SOPS_AGE_KEY="$(printf '%s%s' 'AGE-SECRET-KEY-' 'MALFORMED-FIXTURE')"
! grep -q replace "$last_state/calls" || fail "malformed-identity: wrote the Secret"
run_case comments-only 2 'stage=keys$' SOPS_AGE_KEY='# nothing here'
run_case duplicate 2 'stage=keys$' SOPS_AGE_KEY="$(printf '%s\n%s\n' "$old_key" "$old_key")"
run_case crlf 0 'FLUX_SOPS_KEY=SYNCED' SOPS_AGE_KEY="$(printf '%s\r\n%s\r\n' "$old_key" "$new_key")"
run_case bad-token 2 'stage=input$' SYNC_TOKEN='Bad Token'
run_case no-key 2 'stage=input$' SOPS_AGE_KEY=

run_case extra-field 2 'stage=write$' FAKE_EXTRA_FIELD=1
grep -q annotate "$last_state/calls" && fail "extra-field: reconciled after a failed read-back"
run_case altered 2 'stage=write$' FAKE_ALTERED=1
run_case nothing-decrypts 2 'stage=consumers$' FAKE_DECRYPTING=
! grep -q replace "$last_state/calls" || fail "nothing-decrypts: wrote the Secret"
# A suspended layer keeps its old Ready condition, so it could prove nothing.
run_case suspended 2 'stage=consumers suspended=apps$' FAKE_SUSPENDED=apps
! grep -q replace "$last_state/calls" || fail "suspended: wrote the Secret"
run_case suspended-later 2 'stage=decrypt kustomization=apps reason=Suspended$' FAKE_SUSPENDED_LATER=apps
# Suspended and resumed between polls: an older generation's Ready is no proof.
run_case resumed-then-reconciled 0 'FLUX_SOPS_KEY=SYNCED' FAKE_RESUMED=apps SYNC_WAIT_SECONDS=60
run_case resumed-never-reconciled 2 'stage=decrypt timeout$' FAKE_RESUMED=apps FAKE_POLLS=1000
run_case build-failed 2 'stage=decrypt kustomization=bootstrap reason=BuildFailed$' FAKE_FAILED=bootstrap
run_case never-handled 2 'stage=decrypt timeout$' FAKE_NEVER_HANDLED=1
# Waiting for a dependency, or still reconciling, is not a result yet.
run_case dependency-waits 0 'FLUX_SOPS_KEY=SYNCED' FAKE_WAITING=infrastructure-controllers SYNC_WAIT_SECONDS=60
run_case still-reconciling 0 'FLUX_SOPS_KEY=SYNCED' FAKE_RECONCILING=apps SYNC_WAIT_SECONDS=60
run_case dependency-never-ready 2 'stage=decrypt timeout$' FAKE_WAITING=infrastructure-controllers FAKE_POLLS=1000

printf 'PASS: sync-flux-sops-key (%s cases)\n' 29
