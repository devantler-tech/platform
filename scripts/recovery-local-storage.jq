def uid: type=="string" and test("\\A[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}\\z");
def dns_label: type=="string" and test("\\A[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\\z");
def image: type=="string" and test("\\A[a-z0-9]+([.-][a-z0-9]+)*(:[0-9]{1,5})?(/[a-z0-9]+([._-][a-z0-9]+)*)+@sha256:[a-f0-9]{64}\\z");
def recovery_ip:
  type=="string" and test("\\A10(\\.(0|[1-9][0-9]{0,2})){3}\\z") and
  (split(".") | all(.[]; tonumber<=255) and (.[3]|tonumber|.>0 and .<255));
def gib: type=="number" and .>0 and .<=1048576 and floor==.;
def valid_plan:
  .target_id as $target |
  keys==["disk_by_id","mail_gib","mail_image","node_ip","node_name","node_uid","openbao_gib","openbao_image","schema","target_id"] and
  .schema==1 and ($target|dns_label and startswith("dr-") and length<=45) and
  (.node_name|dns_label and startswith($target+"-")) and (.node_uid|uid) and (.node_ip|recovery_ip) and
  (.disk_by_id|type=="string" and test("\\A/dev/disk/by-id/[A-Za-z0-9][A-Za-z0-9._:-]{1,188}\\z") and
     (test("-part[0-9]+$")|not)) and
  (.openbao_gib|gib) and (.mail_gib|gib) and (.openbao_image|image) and (.mail_image|image);

def names: ["openbao","mail"];
def volume_name($app): "dr-"+$app+"-recovery";
def namespace($app): $app+"-recovery";
def claim($app): $app+"-data";
def target_path($app): "/var/mnt/"+namespace($app);
def storage_class: "platform-recovery-local";
def capacity($plan;$app): ($plan[$app+"_gib"]|tostring)+"Gi";
def affinity($plan):
  {required:{nodeSelectorTerms:[{matchExpressions:[
    {key:"kubernetes.io/hostname",operator:"In",values:[$plan.node_name]}
  ]}]}};
def binding_keys($required_fields):
  if .storage_class==storage_class then
    .target_id as $target |
    keys==($required_fields+["node"]|sort) and (.node|dns_label and startswith($target+"-"))
  else keys==$required_fields end;
def live_source($binding;$app):
  if $binding.storage_class==storage_class then
    .spec.local=={path:target_path($app)} and .spec.nodeAffinity==affinity({node_name:$binding.node})
  else true end;
def render:
  . as $plan |
  {schema:1,talos:[names[] as $app |
    {apiVersion:"v1alpha1",kind:"UserVolumeConfig",name:namespace($app),
     provisioning:{diskSelector:{match:("!system_disk && '"+$plan.disk_by_id+"' in disk.symlinks")},
                   minSize:capacity($plan;$app),maxSize:capacity($plan;$app),grow:false},
     filesystem:{type:"xfs"},encryption:{provider:"luks2",keys:[{slot:0,nodeID:{},lockToState:true}]}}],
   kubernetes:{apiVersion:"v1",kind:"List",items:(
    [{apiVersion:"storage.k8s.io/v1",kind:"StorageClass",metadata:{name:storage_class},
      provisioner:"kubernetes.io/no-provisioner",reclaimPolicy:"Retain",volumeBindingMode:"Immediate"}] +
    [names[] as $app |
      {apiVersion:"v1",kind:"Namespace",metadata:{name:namespace($app),
        labels:{"pod-security.kubernetes.io/enforce":"restricted"}}},
      {apiVersion:"v1",kind:"PersistentVolume",metadata:{name:volume_name($app)},
       spec:{capacity:{storage:capacity($plan;$app)},accessModes:["ReadWriteOnce"],volumeMode:"Filesystem",
         persistentVolumeReclaimPolicy:"Retain",storageClassName:storage_class,local:{path:target_path($app)},
         claimRef:{apiVersion:"v1",kind:"PersistentVolumeClaim",name:claim($app),namespace:namespace($app)},
         nodeAffinity:affinity($plan)}},
      {apiVersion:"v1",kind:"PersistentVolumeClaim",metadata:{name:claim($app),namespace:namespace($app)},
       spec:{accessModes:["ReadWriteOnce"],volumeMode:"Filesystem",storageClassName:storage_class,
         resources:{requests:{storage:capacity($plan;$app)}},volumeName:volume_name($app)}}])}};

def active: .metadata.deletionTimestamp==null;
def check_target($ns;$node;$plan;$target):
  ($ns | .kind=="Namespace" and .metadata.name=="kube-system" and active and
    .metadata.uid==$target.kube_system_uid and .status.phase=="Active") and
  ($node | .kind=="Node" and active and .metadata.name==$plan.node_name and .metadata.uid==$plan.node_uid and
    .metadata.labels["kubernetes.io/hostname"]==$plan.node_name and
    (.metadata.labels | has("node-role.kubernetes.io/control-plane")|not) and
    (.metadata.labels | has("node-role.kubernetes.io/master")|not) and
    ([.status.addresses[]|select(.type=="InternalIP")|.address]==[$plan.node_ip]) and
    ([.status.conditions[]|select(.type=="Ready")|.status]==["True"]) and
    .status.nodeInfo.operatingSystem=="linux" and (.status.nodeInfo.architecture|IN("amd64","arm64")));

def talos($type): .metadata.namespace=="runtime" and .metadata.phase=="running" and .metadata.type==$type;
def valid_node_identity:
  .metadata.namespace=="hardware" and .metadata.phase=="running" and
  .metadata.type=="SystemInformations.hardware.talos.dev" and .metadata.id=="systeminformation" and
  (.spec.uuid | (ascii_downcase | uid) and
    ((length / 2) as $limit | explode | group_by(.) | all(.[]; length <= $limit)));
def device: type=="string" and test("\\A/dev/[a-z][a-z0-9-]{1,63}\\z");
def encrypted_source: type=="string" and test("\\A/dev/(dm-[0-9]+|mapper/luks2-[a-zA-Z0-9-]+)\\z");
def check_disk($disk;$system):
  ($system|talos("SystemDisks.block.talos.dev") and .metadata.id=="system-disk" and (.spec.devPath|device)) and
  ($disk|talos("Disks.block.talos.dev") and (.spec.dev_path|device) and .spec.readonly==false and
    .spec.dev_path!=$system.spec.devPath and .metadata.id!=$system.spec.diskID);
def empty_disk($plan;$disk;$system;$discovered):
  ($disk.spec.dev_path) as $path |
  check_disk($disk;$system) and
  ($disk.spec.cdrom==false and $disk.spec.size>=((($plan.openbao_gib+$plan.mail_gib)*1073741824)+16777216)) and
  ([$discovered[]|select(.spec.dev_path==$path)] |
    length==1 and (.[0] | talos("DiscoveredVolumes.block.talos.dev") and
      .metadata.id==$disk.metadata.id and .spec.type=="disk" and .spec.name=="" and
      (.spec.parent_dev_path // "")=="" and (.spec.label // "")=="")) and
  ([$discovered[]|select(.spec.parent_dev_path==$path or .spec.parent==$disk.metadata.id)]==[]);
def bytes:
  if type=="string" then capture("\\A(?<n>[1-9][0-9]*)(?<unit>Ki|Mi|Gi|Ti|Pi)?\\z") |
    (.n|tonumber) * ({Ki:1024,Mi:1048576,Gi:1073741824,Ti:1099511627776,Pi:1125899906842624}[.unit // ""] // 1)
  else error("invalid storage quantity") end;
def check_pair($app;$plan;$resource):
  $resource.pvc as $claim | $resource.pv as $volume | ($plan[$app+"_gib"]*1073741824) as $bytes |
  ($claim|.kind=="PersistentVolumeClaim" and .apiVersion=="v1" and active and
    .metadata.name==claim($app) and .metadata.namespace==namespace($app) and (.metadata.uid|uid) and
    .spec.volumeName==volume_name($app) and .spec.storageClassName==storage_class and
    .spec.volumeMode=="Filesystem" and .spec.accessModes==["ReadWriteOnce"] and
    (.spec.resources.requests.storage|bytes)==$bytes and .status.phase=="Bound") and
  ($volume|.kind=="PersistentVolume" and .apiVersion=="v1" and active and
    .metadata.name==volume_name($app) and (.metadata.uid|uid) and
    .spec.storageClassName==storage_class and .spec.volumeMode=="Filesystem" and
    .spec.accessModes==["ReadWriteOnce"] and .spec.persistentVolumeReclaimPolicy=="Retain" and
    .spec.local=={path:target_path($app)} and .spec.nodeAffinity==affinity($plan) and
    .spec.claimRef.name==$claim.metadata.name and .spec.claimRef.namespace==$claim.metadata.namespace and
    .spec.claimRef.uid==$claim.metadata.uid and (.spec.capacity.storage|bytes)==$bytes and .status.phase=="Bound");
def check_volume($app;$plan;$status;$disk;$mounts):
  ($status | talos("VolumeStatuses.block.talos.dev") and .metadata.id==("u-"+namespace($app)) and
    (.spec.phase=="ready" and .spec.type=="partition" and .spec.filesystem=="xfs" and
     .spec.encryptionProvider=="luks2" and .spec.encryptionLockedToState==true and
     .spec.configuredEncryptionKeys==["nodeID"] and ((.spec.encryptionFailedSyncs // [])==[]) and
     (.spec.mountLocation|encrypted_source) and (.spec.location|device) and
     .spec.location!=.spec.parentLocation and .spec.parentLocation==$disk.spec.dev_path and
     (.spec.partitionUUID|uid) and .spec.size>=($plan[$app+"_gib"]*1073741824))) and
  ([$mounts[] | select(.spec.target==target_path($app))] | length==1 and
    (.[0] | talos("MountStatuses.block.talos.dev") and .spec.spec.volumeID==$status.metadata.id and
      .spec.source==$status.spec.mountLocation and .spec.filesystem=="xfs" and
      .spec.encryptionProvider=="luks2" and .spec.readOnly==false and .spec.detached==false));
def bindings($plan;$disk;$system;$mounts;$class;$node;$resources):
  if check_disk($disk;$system) and
     ($class | .kind=="StorageClass" and .apiVersion=="storage.k8s.io/v1" and active and
       .metadata.name==storage_class and
       (.metadata.annotations["storageclass.kubernetes.io/is-default-class"] // "false")=="false" and
       (.metadata.annotations["storageclass.beta.kubernetes.io/is-default-class"] // "false")=="false" and
       .provisioner=="kubernetes.io/no-provisioner" and .reclaimPolicy=="Retain" and .volumeBindingMode=="Immediate") and
     $resources.openbao.status.spec.partitionUUID!=$resources.mail.status.spec.partitionUUID and
     $resources.openbao.status.spec.mountLocation!=$resources.mail.status.spec.mountLocation and
     $resources.openbao.pv.metadata.uid!=$resources.mail.pv.metadata.uid and
     $resources.openbao.pvc.metadata.uid!=$resources.mail.pvc.metadata.uid and
     all(names[]; . as $app | check_pair($app;$plan;$resources[$app]) and
       check_volume($app;$plan;$resources[$app].status;$disk;$mounts))
  then
    [names[] as $app | $resources[$app] |
      {key:$app,value:({schema:(if $app=="mail" then 2 else 1 end),target_id:$plan.target_id,
         claim_uid:.pvc.metadata.uid,volume:.pv.metadata.name,volume_uid:.pv.metadata.uid,
         storage_class:storage_class,node:$plan.node_name,image:$plan[$app+"_image"]} +
        (if $app=="mail" then {architecture:$node.status.nodeInfo.architecture} else {} end))}
    ] | from_entries
  else error("recovery storage does not match the approved plan") end;
