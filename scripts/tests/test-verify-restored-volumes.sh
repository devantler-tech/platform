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
  'create -f - -o name')
    jq -e '.kind == "DownloadRequest" and .spec.target == {kind:"BackupVolumeInfos",name:"velero-daily-full-20261220021500"}' >/dev/null
    printf 'downloadrequest.velero.io/restore-files-x\n' ;;
  '-n velero wait downloadrequest.velero.io/restore-files-x '*) ;;
  '-n velero get downloadrequest.velero.io/restore-files-x -o json') printf '{"status":{"downloadURL":"https://storage.invalid/record?signature=made-up"}}' ;;
  *) printf 'Unexpected call: %s\n' "$*" >&2 && exit 1 ;;
esac
STUB
cat >"$work/bin/curl" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
[[ "$*" != *signature* && "$(cat)" == 'url = "https://storage.invalid/record?signature=made-up"' ]]
while [[ "$1" != --output ]]; do shift; done
gzip -c "$WORK/record-source.json" >"$2"
STUB
chmod +x "$work/bin/kubectl" "$work/bin/curl"

good="$(jq -n --arg name "$backup" --arg uid "$uid" '
  def volume($ns; $claim; $snapshot; $progress): {metadata:{annotations:{"velero.io/pvc-name":$claim}},
    spec:{pod:{namespace:$ns}}, status:{phase:"Completed",snapshotID:$snapshot,progress:$progress}};
  def copy($ns; $claim; $snapshot; $progress): {metadata:{creationTimestamp:"2026-12-20T09:00:00Z"},spec:{targetVolume:{namespace:$ns,pvc:$claim},snapshotID:$snapshot},
    status:{phase:"Completed",progress:$progress}};
  def claim($ns; $name): {metadata:{namespace:$ns,name:$name,creationTimestamp:"2026-12-20T08:30:00Z"},spec:{volumeName:"pv-1"},status:{phase:"Bound"}};
  def saved($ns; $name): {pvcNamespace:$ns,pvcName:$name,backupMethod:"PodVolumeBackup",skipped:false};
  { "record-source":[saved("harbour";"files"),saved("harbour";"empty"),saved("umami";"umami-db-3")],
    claims:{items:[claim("harbour";"files"),claim("harbour";"empty"),claim("umami";"umami-db-1")]},
    backup:{metadata:{name:$name,uid:$uid},status:{phase:"Completed"}},
    volumes:{items:[volume("harbour";"files";"aa11";{totalBytes:100,bytesDone:100}),
      volume("harbour";"empty";"bb22";{}),
      volume("umami";"umami-db-3";"cc33";{totalBytes:5,bytesDone:5})]},
    downloads:{items:[copy("harbour";"files";"aa11";{totalBytes:100,bytesDone:100}),
      copy("harbour";"empty";"bb22";{}),
      copy("orchard";"files";"dd44";{totalBytes:1,bytesDone:1})]} }')"

check() { # <jq change to the good state>
  jq "$1" <<<"$good" >"$work/state.json"
  for part in backup volumes downloads claims record-source; do jq --arg part "$part" '.[$part]' "$work/state.json" >"$work/$part.json"; done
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
allowed 'a failed copy before a good one' '.downloads.items |= . + [(.[0] | .status.phase = "Failed" | .metadata.creationTimestamp = "2026-12-20T08:45:00Z")]' 'Every one of the 3'
allowed 'a volume without a size is named' '.' 'Note: harbour/empty. The backup recorded no size'
allowed 'a volume saved as a snapshot is named' '."record-source" += [{pvcNamespace:"harbour",pvcName:"old",backupMethod:"CSISnapshot"}]' 'Note: harbour/old. The backup saved it as CSISnapshot'
allowed 'a volume the backup skipped is named' '."record-source" += [{pvcNamespace:"harbour",pvcName:"old",skipped:true,skippedReason:"a\tpolicy\nsays so"}]' 'Note: harbour/old. The backup skipped it: a policy says so'
allowed 'warnings of the backup' '.backup.status.warnings = 5' 'finished with 5 warnings'
allowed 'a failed backup of a claim that is left out' '.volumes.items[2].status.phase = "Failed"' 'Its backup is not complete.'
allowed 'a claim without a volume' '.claims.items += [{metadata:{namespace:"harbour",name:"unused"},spec:{}}]' 'Every one of the 3'
allowed 'a claim kept out of backups' '.claims.items += [{metadata:{namespace:"harbour",name:"cache",labels:{"velero.io/exclude-from-backup":"true"}},spec:{volumeName:"pv-2"}}]' 'Every one of the 3'

# An old backup can include the retired singleton even though a rebuild has no claim for it.
retired='(.volumes.items[2].spec.pod.namespace, ."record-source"[2].pvcNamespace) = "business-site-dev" |
  (.volumes.items[2].metadata.annotations["velero.io/pvc-name"], ."record-source"[2].pvcName) = "portal-preview-db-2"'
allowed 'retired volume only in the backup' "$retired" 'Left out: business-site-dev/portal-preview-db-2. Retired'
refused 'the retired name in use' "$retired"' |
  .claims.items += [{metadata:{namespace:"business-site-dev",name:"portal-preview-db-2"},spec:{volumeName:"pv-2"}}]' \
  'portal-preview-db-2: its newest copy is not'
refused 'a different sandbox volume' "$retired"' |
  (.volumes.items[2].metadata.annotations["velero.io/pvc-name"], ."record-source"[2].pvcName) = "portal-preview-db-3"' \
  'portal-preview-db-3: its newest copy is not'
refused 'the retired name elsewhere' "$retired"' |
  (.volumes.items[2].spec.pod.namespace, ."record-source"[2].pvcNamespace) = "business-site"' \
  'business-site/portal-preview-db-2: its newest copy is not'
refused 'the retired volume with a failed copy' "$retired"' |
  .downloads.items[2].spec.targetVolume = {namespace:"business-site-dev",pvc:"portal-preview-db-2"} |
  .downloads.items[2].status.phase = "Failed"' 'portal-preview-db-2: its newest copy is not'
refused 'the retired volume with an incomplete backup' "$retired"' | .volumes.items[2].status.phase = "Failed"' \
  'portal-preview-db-2: the backup of this volume is not complete'
refused 'the retired volume without backup evidence' "$retired"' | del(."record-source"[2])' \
  'portal-preview-db-2: its newest copy is not'
refused 'the retired volume marked as skipped' "$retired"' | ."record-source"[2].skipped = true' \
  'portal-preview-db-2: its newest copy is not'
refused 'the retired volume with another backup method' "$retired"' | ."record-source"[2].backupMethod = "CSISnapshot"' \
  'portal-preview-db-2: its newest copy is not'

refused 'a claim that the backup does not list' '.claims.items += [{metadata:{namespace:"harbour",name:"photos"},spec:{volumeName:"pv-2"}}]' 'harbour/photos: the backup holds no files'
refused 'a skipped volume that is in use' '."record-source" += [{pvcNamespace:"harbour",pvcName:"photos",skipped:true}] | .claims.items += [{metadata:{namespace:"harbour",name:"photos"},spec:{volumeName:"pv-2"}}]' 'harbour/photos: the backup holds no files'
refused 'a volume record that was not read' 'del(.volumes.items[0])' 'harbour/files: the backup saved it, but its record is missing here'
refused 'the same without the claim' 'del(.volumes.items[0]) | del(.claims.items[0])' 'harbour/files: the backup saved it, but its record is missing here'
refused 'an empty record' '."record-source" = []' 'could not be compared'
refused 'a later copy that failed' '.downloads.items += [(.downloads.items[0] | .status.phase = "Failed" | .metadata.creationTimestamp = "2026-12-20T10:00:00Z")]' 'harbour/files: its newest copy is not'
refused 'a copy that is still running' '.downloads.items += [(.downloads.items[0] | .status.phase = "InProgress" | .metadata.creationTimestamp = "2026-12-20T10:00:00Z")]' 'harbour/files: a copy into it is still running'
refused 'a later copy of another snapshot' '.downloads.items += [(.downloads.items[0] | .spec.snapshotID = "ee55" | .metadata.creationTimestamp = "2026-12-20T10:00:00Z")]' 'harbour/files: its newest copy is not'
refused 'a failed copy in the same second' '.downloads.items += [(.downloads.items[0] | .status.phase = "Failed")]' 'harbour/files: its newest copy is not'
refused 'a claim that is gone' 'del(.claims.items[0])' 'harbour/files: the claim is gone'
refused 'a claim that lost its volume' '.claims.items[0].status.phase = "Lost"' 'harbour/files: the claim is gone'
refused 'a claim made again after its copy' '.claims.items[0].metadata.creationTimestamp = "2026-12-20T11:00:00Z"' 'harbour/files: the claim is newer than its copy'
refused 'an unreadable list of claims' '.claims = {}' 'could not be compared'
refused 'an empty list of claims' '.claims.items = []' 'could not be compared'

refused 'no copy' 'del(.downloads.items[0])' 'harbour/files: its newest copy is not'
refused 'no copy of an empty volume' 'del(.downloads.items[1])' 'harbour/empty: its newest copy is not'
refused 'no copies at all' '.downloads.items = []' '2 volumes do not have their files back'
refused 'an unfinished copy' '.downloads.items[0].status.phase = "InProgress"' 'harbour/files: a copy into it is still running'
refused 'a copy of another snapshot' '.downloads.items[0].spec.snapshotID = "ee55"' 'harbour/files: its newest copy is not'
refused 'a copy into another namespace' '.downloads.items[0].spec.targetVolume.namespace = "orchard"' 'harbour/files: its newest copy is not'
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
refused 'a longer name' '.volumes.items[2].metadata.annotations["velero.io/pvc-name"] = "old-umami-db-3"' 'umami/old-umami-db-3: its newest copy is not'
refused 'the same name elsewhere' '.volumes.items[2].spec.pod.namespace = "harbour"' 'harbour/umami-db-3: its newest copy is not'

if bash scripts/verify-restored-volumes.sh "$backup" >"$work/out" 2>&1; then fail 'a missing uid went through'; fi
if GITHUB_WORKFLOW_REF=refs/heads/another bash scripts/verify-restored-volumes.sh "$backup" "$uid" >"$work/out" 2>&1; then
  fail 'another workflow could use it'
fi
printf 'All %s cases of the restored volume comparison behave.\n' "$passed"
