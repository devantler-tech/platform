def recovery_select_lock($stamp):
  if length==1 and (.[0] | (.IsTruncated // false)==false and .NextToken==null and .NextContinuationToken==null and
    (.Contents|type=="array") and all(.Contents[]; .Key|type=="string")) then
    ("openbao-unseal/"+$stamp+".age") as $cutoff |
    [.[0].Contents[].Key | select(test("\\Aopenbao-unseal/[0-9]{8}-[0-9]{6}\\.age\\z") and .<=$cutoff)] | max // empty
  else error("incomplete lock inventory") end;

def recovery_backup($b):
  $b | .apiVersion=="velero.io/v1" and .kind=="Backup" and .metadata.namespace=="velero" and
    (.metadata.uid|type=="string" and length>0) and (.metadata.name|type=="string" and length>0) and
    .status.phase=="Completed" and .spec.storageLocation=="default";

def recovery_volume_identity($backup;$claim):
  .apiVersion=="velero.io/v1" and .kind=="PodVolumeBackup" and .metadata.namespace=="velero" and
  .metadata.labels["velero.io/pvc-uid"]==$claim and
  ((.metadata.ownerReferences // []) | any(.[]; .apiVersion=="velero.io/v1" and .kind=="Backup" and
    .uid==$backup.metadata.uid and .name==$backup.metadata.name and .controller==true)) and
  .spec.pod.namespace=="private-mail" and .spec.pod.name=="private-mail-0" and
  .spec.backupStorageLocation=="default" and .spec.uploaderType=="kopia" and .spec.volume=="data";

def recovery_volume_complete:
  .status.phase=="Completed" and
  (.status.progress | (.totalBytes|type=="number" and .>0) and .bytesDone==.totalBytes);

# Velero's typed JSON exports can omit TypeMeta. The object path and native
# archive determine the kind. Explicit conflicting TypeMeta is rejected.
def recovery_type($kind):
  select(type=="object") |
  if has("apiVersion") then . else .apiVersion="velero.io/v1" end |
  if has("kind") then . else .kind=$kind end;

def recovery_backup_receipt($name):
  recovery_type("Backup") |
  select(recovery_backup(.) and .metadata.name==$name and
    (.metadata.uid | test("\\A[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}\\z"))) |
  {apiVersion,kind,metadata:(.metadata|{name,namespace,uid}),spec:(.spec|{storageLocation}),
    status:(.status|{phase,completionTimestamp})};

def recovery_volume_receipt($backup;$claim):
  select(type=="array") |
  map(recovery_type("PodVolumeBackup") | select(recovery_volume_identity($backup;$claim))) |
  select(length==1) | .[0] |
  select(recovery_volume_complete and (.status.snapshotID|type=="string" and test("\\A[a-f0-9]{32}\\z"))) |
  {apiVersion,kind,metadata:(.metadata|
    {namespace,labels:{"velero.io/pvc-uid":.labels["velero.io/pvc-uid"]},ownerReferences:[
      .ownerReferences[] | select(.uid==$backup.metadata.uid and .kind=="Backup" and .name==$backup.metadata.name and
        .apiVersion=="velero.io/v1" and .controller==true) | {apiVersion,kind,name,uid,controller}]}),
    spec:(.spec|{pod:(.pod|{name,namespace}),volume,backupStorageLocation,uploaderType}),
    status:(.status|{phase,snapshotID,completionTimestamp,progress:(.progress|{totalBytes,bytesDone})})};

def recovery_kopia_snapshot_root($id):
  select(type=="array") | map(select(.id==$id)) | select(length==1) | .[0] |
  select((.incomplete // "")=="" and .rootEntry.type=="d") |
  .rootEntry.obj | select(type=="string" and test("\\A(I{1,255}|Z)?[g-z]?([a-f0-9]{2}){16,32}\\z"));
