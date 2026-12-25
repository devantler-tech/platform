# Compares every volume in a backup with the copies that came back, and finds
# claims the backup does not list. Prints one line per volume that is missing,
# incomplete or left out, as
#   <missing|left-out> TAB <namespace/claim> TAB <why>
# Input: the backup's PodVolumeBackups. --slurpfile downloads: the DataDownloads
# of this cluster. --slurpfile claims: its PersistentVolumeClaims. --argjson left:
# the list of claims to leave out.
def count: type == "number" and . >= 0;
def matches($pattern): test("\\A" + ($pattern | gsub("(?<c>[.])"; "\\\(.c)") | gsub("[*]"; "[a-z0-9.-]+")) + "\\z");
def reason: . as $claim | [ $left[] | select(any(.claims[]; . as $p | $claim | matches($p))) | .reason ] | first;

if (.items | type) != "array" or .items == [] then error("the backup lists no volumes") else . end
| if ($claims[0].items | type) != "array" or $claims[0].items == [] then error("the cluster lists no claims") else . end
| [ .items[]
    | (.metadata.annotations["velero.io/pvc-name"] // "") as $claim
    | if $claim == "" or (.spec.pod.namespace // "") == "" then error("a volume in the backup names no claim") else . end
    | { claim: "\(.spec.pod.namespace)/\($claim)", snapshot: .status.snapshotID, phase: .status.phase,
        # Velero leaves the size out when the volume held no files.
        bytes: (.status.progress.totalBytes // 0) } ]
| map(.claim) as $listed
| ( group_by(.claim)[]
    | .[0].claim as $claim
    | ($claim | reason) as $reason
    | [ $downloads[0].items[]
        | select("\(.spec.targetVolume.namespace)/\(.spec.targetVolume.pvc)" == $claim) ] as $copies
    | (length == 1 and .[0].phase == "Completed" and (.[0].snapshot // "") != "") as $complete
    | if $reason != null then ["left-out", $claim, $reason + (if $complete then "" else " Its backup is not complete." end)]
      elif length != 1 then ["missing", $claim, "the backup holds more than one volume for this claim"]
      elif $complete | not then ["missing", $claim, "the backup of this volume is not complete"]
      else .[0] as $saved
      | [ $copies[] | select(.spec.snapshotID == $saved.snapshot and .status.phase == "Completed") | .status.progress ] as $done
      | if $done == [] then ["missing", $claim, "no completed copy"]
        elif any($done[]; ((.totalBytes // 0) | count) and (.totalBytes // 0) == (.bytesDone // 0) and (.totalBytes // 0) >= $saved.bytes)
        then empty
        else ["missing", $claim, "the copy holds fewer bytes than the backup"] end
      end ),
  # A claim without a volume holds no files. The label keeps a claim out of backups.
  ( $claims[0].items[]
    | select((.spec.volumeName // "") != "" and .metadata.labels["velero.io/exclude-from-backup"] != "true")
    | "\(.metadata.namespace)/\(.metadata.name)" as $claim
    | select(any($listed[]; . == $claim) | not)
    | ($claim | reason) as $reason
    | if $reason != null then ["left-out", $claim, $reason]
      else ["missing", $claim, "the backup lists no volume for this claim"] end )
| @tsv
