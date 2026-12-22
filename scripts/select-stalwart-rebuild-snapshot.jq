def uid: type == "string" and test("^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$");
def timestamp: sub("\\.[0-9]+Z$"; "Z") | fromdateiso8601;

($backup[0]) as $b
| select(($b.metadata.uid | uid) and ($claim | uid) and
    $b.metadata.name == $name)
| .items
| map(select(.spec.volume == "data-1x" and .spec.pod.name == "private-mail-0" and
    .spec.pod.namespace == "private-mail"))
| select(length == 1)
| .[0]
| select(.apiVersion == "velero.io/v1" and .kind == "PodVolumeBackup" and
    .metadata.namespace == "velero" and .metadata.deletionTimestamp == null and
    (.metadata.uid | uid) and
    .metadata.labels["velero.io/backup-uid"] == $b.metadata.uid and
    (.metadata.labels["velero.io/pvc-uid"] | uid and . != $claim) and
    (.metadata.ownerReferences | length == 1 and any(.[];
      .apiVersion == "velero.io/v1" and .kind == "Backup" and
      .uid == $b.metadata.uid and .name == $b.metadata.name and .controller == true)) and
    (.spec.pod.uid | uid) and .spec.backupStorageLocation == "default" and .spec.uploaderType == "kopia" and
    .status.phase == "Completed" and
    (.status.progress.totalBytes | type == "number" and . > 0) and
    .status.progress.totalBytes == .status.progress.bytesDone and
    (.status.completionTimestamp | timestamp) >= ($b.status.startTimestamp | timestamp) and
    (.status.completionTimestamp | timestamp) <= ($b.status.completionTimestamp | timestamp))
| .status.snapshotID
| select(type == "string" and test("^[0-9a-f]{32,64}$"))
