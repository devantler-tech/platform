#!/usr/bin/env bash
# Proves that the comparison of restored volumes only passes when every volume in
# the backup has its files back, or is left out for a reason.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root"
fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

# The workflow leaves pods and claims out of the general restore, compares right
# after it, and never lets the comparison pass quietly.
yq -o=json '.jobs.rebuild.steps' .github/workflows/dr-rebuild.yaml |
  jq -e '
    (map(.id) | index("restore_velero")) as $restore |
    .[$restore + 1] as $check |
    (.[$restore].run | contains("excludedResources:\n    - pods\n    - persistentvolumeclaims\n    - persistentvolumes\n")) and
    $check.id == "verify_restored_volumes" and $check.if == "${{ inputs.restore }}" and
    ($check | has("continue-on-error") | not) and
    $check.env == .[$restore].env and
    $check.run == "bash scripts/verify-restored-volumes.sh \"$BACKUP\" \"$BACKUP_UID\""' >/dev/null ||
  fail 'the workflow does not compare the volumes after the general restore'

yq -o=json '.' scripts/restored-volumes-left-out.yaml |
  jq -e 'length > 0 and all(.[]; (keys == ["claims", "reason"]) and (.reason | length > 20) and
    (.claims | length > 0 and all(.[]; test("\\A[a-z0-9-]+/[a-z0-9*.-]*[a-z0-9][a-z0-9*.-]*\\z"))))' >/dev/null ||
  fail 'every claim that is left out needs its namespace, its name and a reason'

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
export WORK="$work" PATH="$work/bin:$PATH" RUNNER_TEMP="$work" GITHUB_ACTIONS=true GITHUB_REPOSITORY=devantler-tech/platform \
  GITHUB_WORKFLOW_REF=devantler-tech/platform/.github/workflows/dr-rebuild.yaml@refs/heads/main \
  GITHUB_RUN_ID=12345678 GITHUB_RUN_ATTEMPT=2 DR_RECOVERY_CUTOFF=2026-12-20T07:00:00Z
backup=velero-daily-full-20261220021500
uid=1a1a1a1a-1234-1234-1234-123456789012
mkdir "$work/bin"
cat >"$work/bin/kubectl" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
[[ "$1" == --context && "$2" == admin@prod ]]
shift 2
case "$*" in
  'get namespace kube-system '*) printf '2026-12-20T08:00:00Z' ;;
  '-n velero get backups.velero.io/velero-daily-full-20261220021500 -o json') cat "$WORK/backup.json" ;;
  '-n velero get podvolumebackups.velero.io -l velero.io/backup-uid=1a1a1a1a-1234-1234-1234-123456789012 -o json') cat "$WORK/volumes.json" ;;
  '-n velero get datadownloads.velero.io -o json') cat "$WORK/downloads.json" ;;
  'get persistentvolumeclaims -A -o json') cat "$WORK/claims.json" ;;
  *) printf 'Unexpected call: %s\n' "$*" >&2 && exit 1 ;;
esac
STUB
chmod +x "$work/bin/kubectl"

good="$(jq -n --arg name "$backup" --arg uid "$uid" '
  def volume($ns; $claim; $snapshot; $progress): {metadata:{annotations:{"velero.io/pvc-name":$claim}},
    spec:{pod:{namespace:$ns}}, status:{phase:"Completed",snapshotID:$snapshot,progress:$progress}};
  def copy($ns; $claim; $snapshot; $progress): {spec:{targetVolume:{namespace:$ns,pvc:$claim},snapshotID:$snapshot},
    status:{phase:"Completed",progress:$progress}};
  def claim($ns; $name): {metadata:{namespace:$ns,name:$name},spec:{volumeName:"pv-1"}};
  { claims:{items:[claim("harbour";"files"),claim("harbour";"empty"),claim("umami";"umami-db-1")]},
    backup:{metadata:{name:$name,uid:$uid},status:{phase:"Completed"}},
    volumes:{items:[volume("harbour";"files";"aa11";{totalBytes:100,bytesDone:100}),
      volume("harbour";"empty";"bb22";{}),
      volume("umami";"umami-db-3";"cc33";{totalBytes:5,bytesDone:5})]},
    downloads:{items:[copy("harbour";"files";"aa11";{totalBytes:100,bytesDone:100}),
      copy("harbour";"empty";"bb22";{}),
      copy("orchard";"files";"dd44";{totalBytes:1,bytesDone:1})]} }')"

check() { # <jq change to the good state>
  jq "$1" <<<"$good" >"$work/state.json"
  for part in backup volumes downloads claims; do jq ".$part" "$work/state.json" >"$work/$part.json"; done
  bash scripts/verify-restored-volumes.sh "$backup" "$uid" >"$work/out" 2>&1
}
passed=0
allowed() { # <what> <change> <text>
  check "$2" || {
    cat "$work/out" >&2
    fail "$1"
  }
  grep -qF -- "$3" "$work/out" || fail "$1: the text is missing"
  passed=$((passed + 1))
}
refused() { # <what> <change> <text>
  ! check "$2" || fail "$1: went through"
  grep -qF -- "$3" "$work/out" || {
    cat "$work/out" >&2
    fail "$1: refused for another reason"
  }
  passed=$((passed + 1))
}

allowed 'everything came back' '.' 'Every one of the 3 volumes'
allowed 'a claim that is left out is named' '.' 'Left out: umami/umami-db-3. '
allowed 'more bytes than the backup recorded' '.downloads.items[0].status.progress = {totalBytes:120,bytesDone:120}' 'Every one of the 3'
allowed 'a failed copy before a good one' '.downloads.items |= [(.[0] | .status.phase = "Failed")] + .' 'Every one of the 3'
allowed 'volumes that no application used' '.backup.status.backupItemOperationsAttempted = 4' '::warning title=Volumes not compared::4 volumes'
allowed 'warnings of the backup' '.backup.status.warnings = 5' 'finished with 5 warnings'
allowed 'a failed backup of a claim that is left out' '.volumes.items[2].status.phase = "Failed"' 'Its backup is not complete.'
allowed 'a claim without a volume' '.claims.items += [{metadata:{namespace:"harbour",name:"unused"},spec:{}}]' 'Every one of the 3'
allowed 'a claim kept out of backups' '.claims.items += [{metadata:{namespace:"harbour",name:"cache",labels:{"velero.io/exclude-from-backup":"true"}},spec:{volumeName:"pv-2"}}]' 'Every one of the 3'

refused 'a claim that the backup does not list' '.claims.items += [{metadata:{namespace:"harbour",name:"photos"},spec:{volumeName:"pv-2"}}]' 'harbour/photos: the backup lists no volume'
refused 'a volume record that was not read' 'del(.volumes.items[0])' 'harbour/files: the backup lists no volume'
refused 'an unreadable list of claims' '.claims = {}' 'could not be compared'
refused 'an empty list of claims' '.claims.items = []' 'could not be compared'

refused 'no copy' 'del(.downloads.items[0])' 'harbour/files: no completed copy'
refused 'no copy of an empty volume' 'del(.downloads.items[1])' 'harbour/empty: no completed copy'
refused 'no copies at all' '.downloads.items = []' '2 volumes do not have their files back'
refused 'an unfinished copy' '.downloads.items[0].status.phase = "InProgress"' 'harbour/files: no completed copy'
refused 'a copy of another snapshot' '.downloads.items[0].spec.snapshotID = "ee55"' 'harbour/files: no completed copy'
refused 'a copy into another namespace' '.downloads.items[0].spec.targetVolume.namespace = "orchard"' 'harbour/files: no completed copy'
refused 'too few bytes' '.downloads.items[0].status.progress = {totalBytes:99,bytesDone:99}' 'fewer bytes'
refused 'a copy that stopped halfway' '.downloads.items[0].status.progress.bytesDone = 50' 'fewer bytes'
refused 'a copy without a size' '.downloads.items[0].status.progress = null' 'fewer bytes'
refused 'an unfinished backup of a volume' '.volumes.items[0].status.phase = "Failed"' 'the backup of this volume is not complete'
refused 'a volume without a snapshot' '.volumes.items[0].status.snapshotID = ""' 'the backup of this volume is not complete'
refused 'two volumes for one claim' '.volumes.items += [.volumes.items[0]]' 'more than one volume'
refused 'a volume without a claim' '.volumes.items[0].metadata.annotations = null' 'could not be compared'
refused 'an empty list of volumes' '.volumes.items = []' 'could not be compared'
refused 'an unreadable list of copies' '.downloads = {}' 'could not be compared'
refused 'another backup with the same name' '.backup.metadata.uid = "2b2b2b2b-1234-1234-1234-123456789012"' 'The backup changed'
refused 'an unfinished backup' '.backup.status.phase = "InProgress"' 'not complete'
# A pattern covers whole names only, in its own namespace.
refused 'a longer name' '.volumes.items[2].metadata.annotations["velero.io/pvc-name"] = "old-umami-db-3"' 'umami/old-umami-db-3: no completed copy'
refused 'the same name elsewhere' '.volumes.items[2].spec.pod.namespace = "harbour"' 'harbour/umami-db-3: no completed copy'

if bash scripts/verify-restored-volumes.sh "$backup" >"$work/out" 2>&1; then fail 'a missing uid went through'; fi
if GITHUB_WORKFLOW_REF=refs/heads/another bash scripts/verify-restored-volumes.sh "$backup" "$uid" >"$work/out" 2>&1; then
  fail 'another workflow could use it'
fi
printf 'All %s cases of the restored volume comparison behave.\n' "$passed"
