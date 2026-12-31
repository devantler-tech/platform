# Compares every volume in a backup with the copies that came back. Prints one
# line per volume that needs a mention, as
#   <missing|left-out|note> TAB <namespace/claim> TAB <why>
# Input: the PodVolumeBackups Velero read into this cluster. --slurpfile record:
# the backup's own record of its volumes, which also names those it skipped or
# saved another way. --slurpfile downloads: this cluster's DataDownloads.
# --slurpfile claims: its PersistentVolumeClaims. --argjson left: the list of
# claims to leave out.
def count: type == "number" and . >= 0;
def filled: type == "array" and . != [];
def matches($pattern): test("\\A" + ($pattern | gsub("(?<c>[.])"; "\\\(.c)") | gsub("[*]"; "[a-z0-9.-]+")) + "\\z");
def reason: . as $claim | [ $left[] | select(any(.claims[]; . as $p | $claim | matches($p))) | .reason ] | first;
def decide($claim; $why): ($claim | reason) as $reason
  | if $reason != null then ["left-out", $claim, $reason] else ["missing", $claim, $why] end;

if .items | filled | not then error("the backup lists no volumes") else . end
| if $claims[0].items | filled | not then error("the cluster lists no claims") else . end
| if $record[0] | filled | not then error("the backup has no record of its volumes") else . end
| [ .items[]
    | (.metadata.annotations["velero.io/pvc-name"] // "") as $claim
    | if $claim == "" or (.spec.pod.namespace // "") == "" then error("a volume in the backup names no claim") else . end
    | { claim: "\(.spec.pod.namespace)/\($claim)", snapshot: .status.snapshotID, phase: .status.phase,
        # Velero leaves the size out when the volume held no files.
        bytes: (.status.progress.totalBytes // 0) } ]
| map(.claim) as $listed
| [ $claims[0].items[] | {key: "\(.metadata.namespace)/\(.metadata.name)", value: .} ] as $entries
| ($entries | from_entries) as $claimed
| ( group_by(.claim)[]
    | .[0] as $saved
    | $saved.claim as $claim
    | ($claim | reason) as $reason
    | [ $downloads[0].items[]
        | select("\(.spec.targetVolume.namespace)/\(.spec.targetVolume.pvc)" == $claim) ] as $copies
    # Copies made in the same second count as equally new.
    | ($copies | map(.metadata.creationTimestamp) | max) as $latest
    | [ $copies[] | select(.metadata.creationTimestamp == $latest) ] as $newest
    | (length == 1 and $saved.phase == "Completed" and ($saved.snapshot // "") != "") as $complete
    | if $reason != null then ["left-out", $claim, $reason + (if $complete then "" else " Its backup is not complete." end)]
      elif length != 1 then ["missing", $claim, "the backup holds more than one volume for this claim"]
      elif $complete | not then ["missing", $claim, "the backup of this volume is not complete"]
      # Backups taken before retirement can still hold the fictional database.
      # Never exempt a live claim or an attempted restore.
      elif $claim == "business-site-dev/portal-preview-db-1" and ($claimed | has($claim) | not) and $copies == []
        and any($record[0][]; .pvcNamespace == "business-site-dev" and .pvcName == "portal-preview-db-1"
          and .backupMethod == "PodVolumeBackup" and (.skipped | not))
      then ["left-out", $claim, "Retired practice database. Only the backup contains this claim."]
      elif any($copies[]; .status.phase | IN("Completed", "Failed", "Canceled") | not) then ["missing", $claim, "a copy into it is still running"]
      elif $newest == [] or any($newest[]; .status.phase != "Completed" or .spec.snapshotID != $saved.snapshot)
      then ["missing", $claim, "its newest copy is not a completed copy of the backup"]
      elif any($newest[].status.progress; ((.totalBytes // 0) | count) and (.totalBytes // 0) == (.bytesDone // 0) and (.totalBytes // 0) >= $saved.bytes | not)
      then ["missing", $claim, "the copy holds fewer bytes than the backup"]
      elif $claimed[$claim].status.phase != "Bound" then ["missing", $claim, "the claim is gone or has no volume"]
      elif $claimed[$claim].metadata.creationTimestamp > $latest then ["missing", $claim, "the claim is newer than its copy"]
      elif $saved.bytes == 0 then ["note", $claim, "The backup recorded no size, so only the snapshot was compared."]
      else empty end ),
  # A volume the backup saved this way, whose record did not reach this cluster.
  ( $record[0][]
    | select((.pvcName // "") != "")
    | "\(.pvcNamespace)/\(.pvcName)" as $claim
    | select(any($listed[]; . == $claim) | not)
    | if .skipped then ["note", $claim, "The backup skipped it: \(.skippedReason // "no reason given")"]
      elif .backupMethod == "PodVolumeBackup" then decide($claim; "the backup saved it, but its record is missing here")
      else ["note", $claim, "The backup saved it as \(.backupMethod // "an unknown kind"), which is not restored or compared."] end ),
  # A claim without a volume holds no files. The label keeps a claim out of backups.
  ( $entries[]
    | select((.value.spec.volumeName // "") != "" and .value.metadata.labels["velero.io/exclude-from-backup"] != "true")
    | .key as $claim
    | select(any($listed[]; . == $claim) | not)
    | decide($claim; "the backup holds no files for this claim") )
| map(tostring | gsub("[\\s]+"; " "))
| @tsv
