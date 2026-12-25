# Compares every volume in a backup with the copies that came back. Prints one
# line per volume that is missing, incomplete or left out, as
#   <missing|left-out> TAB <namespace/claim> TAB <why>
# Input: the backup's PodVolumeBackups. --slurpfile downloads: the DataDownloads
# of this cluster. --argjson left: the list of claims to leave out.
def count: type == "number" and . >= 0;
def matches($pattern): test("\\A" + ($pattern | gsub("(?<c>[.])"; "\\\(.c)") | gsub("[*]"; "[a-z0-9.-]+")) + "\\z");

if (.items | type) != "array" or .items == [] then error("the backup lists no volumes") else . end
| [ .items[]
    | (.metadata.annotations["velero.io/pvc-name"] // "") as $claim
    | if $claim == "" or (.spec.pod.namespace // "") == "" then error("a volume in the backup names no claim") else . end
    | { claim: "\(.spec.pod.namespace)/\($claim)", snapshot: .status.snapshotID, phase: .status.phase,
        # Velero leaves the size out when the volume held no files.
        bytes: (.status.progress.totalBytes // 0) } ]
| group_by(.claim)[]
| .[0].claim as $claim
| ([ $left[] | select(any(.claims[]; . as $p | $claim | matches($p))) | .reason ] | first) as $reason
| [ $downloads[0].items[]
    | select("\(.spec.targetVolume.namespace)/\(.spec.targetVolume.pvc)" == $claim) ] as $copies
| if $reason != null then ["left-out", $claim, $reason]
  elif length != 1 then ["missing", $claim, "the backup holds more than one volume for this claim"]
  elif .[0].phase != "Completed" or (.[0].snapshot // "") == "" then ["missing", $claim, "the backup of this volume is not complete"]
  else .[0] as $saved
  | [ $copies[] | select(.spec.snapshotID == $saved.snapshot and .status.phase == "Completed") | .status.progress ] as $done
  | if $done == [] then ["missing", $claim, "no completed copy"]
    elif any($done[]; ((.totalBytes // 0) | count) and (.totalBytes // 0) == (.bytesDone // 0) and (.totalBytes // 0) >= $saved.bytes)
    then empty
    else ["missing", $claim, "the copy holds fewer bytes than the backup"] end
  end
| @tsv
