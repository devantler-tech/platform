# Judges whether the next server may restart. Reads one object that holds the lists named
# below, and $servers, $old, $new and $left_out, the backup's rules for claims it skips. Prints:
#   left     the servers still on the old image, in the order in which KSail takes them
#   finish   true when a server already runs the new image but is still closed
#   wrong    reasons that waiting does not change
#   sick     reasons that should pass while copies are rebuilt and programs start
#   busy     reasons that end with a backup or a restore
#   progress changes whenever the state behind `sick` changes
# The log is public, so a reason holds counts, never the name of a volume or a database.

def cpu: if . == null then 0 elif endswith("m") then (rtrimstr("m") | tonumber / 1000) else tonumber end;
def bytes:
  if . == null then 0
  else (tostring | capture("^(?<n>[0-9.]+)(?<u>[A-Za-z]*)$")) as $q
    | ($q.n | tonumber) * ({"": 1, m: 0.001, k: 1e3, M: 1e6, G: 1e9, T: 1e12,
        Ki: 1024, Mi: 1048576, Gi: 1073741824, Ti: 1099511627776}[$q.u] // error("unknown unit")) end;
def ready: any(.status.conditions[]?; .type == "Ready" and .status == "True");
def image: .metadata.annotations["extensions.talos.dev/schematic"] // "";
def closed: .spec.unschedulable == true;
def closed_by_ksail: closed and .metadata.annotations["ksail.devantler.tech/image-upgrade-cordon"] == "true";
def control_plane: .metadata.labels | has("node-role.kubernetes.io/control-plane");
def address: [.status.addresses[]? | select(.type == "ExternalIP" and (.address | test("^[0-9.]+$"))) | .address][0] // "";
def owned_by($kinds): any(.metadata.ownerReferences[]?; .kind | IN($kinds[]));
# What a program asks for: its containers together, or one start step if that needs more.
def asks(f): (.resources.requests // {} | f);
def request(f):
  .spec as $s
  | ([$s.containers[] | asks(f)] | add // 0) as $main
  | ([$s.initContainers[]? | select(.restartPolicy == "Always") | asks(f)] | add // 0) as $beside
  | ([$s.initContainers[]? | select(.restartPolicy != "Always") | asks(f)] | max // 0) as $before
  | ([$main + $beside, $before + $beside] | max) + ($s.overhead // {} | f);
def size: {pods: 1, cpu: request(.cpu | cpu), memory: request(.memory | bytes)};
def total: {pods: (map(.pods) | add // 0), cpu: (map(.cpu) | add // 0), memory: (map(.memory) | add // 0)};
def some($n; $text): if $n > 0 then "\($n) \($text)" else empty end;
def must_be_list: if type == "array" then . else error("a list is missing") end;

(.nodes | must_be_list) as $nodes | (.pods | must_be_list) as $pods | (.claims | must_be_list) as $claims
| (.engines | must_be_list) as $engines | (.snapshots | must_be_list) as $snapshots | (.volumes | must_be_list) as $volumes | (.replicas | must_be_list) as $replicas
| (.storageNodes | must_be_list) as $storage_nodes | (.managers | must_be_list) as $managers
| (.databases | must_be_list) as $databases | (.streaming | must_be_list) as $streaming
| (.databaseBackups | must_be_list) as $database_backups | (.backups | must_be_list) as $backups
| (.fileCopies | must_be_list) as $file_copies | (.dataUploads | must_be_list) as $uploads
| (.restores + .fileRestores + .dataDownloads | must_be_list) as $restores
| [$nodes[] | select(.metadata.name | startswith("autoscale-") | not)] as $permanent
| ([$permanent[] | select(image == $old)]
    | sort_by(control_plane, address) | map(.metadata.name)) as $left
| [$permanent[] | select(closed_by_ksail)] as $held
| ($left[0] // "") as $next
| [$pods[] | select(.status.phase | IN("Succeeded", "Failed") | not)] as $running
| ([$running[] | {key: .metadata.uid, value: .spec.nodeName}] | from_entries) as $place

# Every volume needs a healthy copy on each of the three workers, on a disk that works. Autoscaler
# servers hold no copies. A detached
# volume reports no health at all, and KSail does not wait for it, so the copies are counted.
# A copy of an earlier engine can still look healthy, so only the current engine's count.
| ([$engines[] | select(.spec.active != false and .metadata.deletionTimestamp == null)
    | {key: "\(.spec.volumeName) \(.metadata.name)", value: true}] | from_entries) as $current
| ([$storage_nodes[] | {key: .metadata.name, value: ready}] | from_entries) as $storage_up
| [$permanent[] | select(control_plane | not) | .metadata.name] as $keepers
| ([$storage_nodes[] | select(ready and (.metadata.name | IN($keepers[]))) | .metadata.name as $n
    | .status.diskStatus // {} | .[] | select((.diskUUID // "") != "" and any(.conditions[]?; .type == "Ready" and .status == "True"))
    | {key: "\($n) \(.diskUUID)", value: true}] | from_entries) as $disks
| ([$replicas[]
    | select($disks["\(.spec.nodeID) \(.spec.diskID)"] and .metadata.deletionTimestamp == null and
        .spec.active == true and $current["\(.spec.volumeName) \(.spec.engineName)"] and
        (.spec.healthyAt // "") != "" and (.spec.failedAt // "") == "")
    | {volume: .spec.volumeName, node: .spec.nodeID}]
    | group_by(.volume) | map({key: .[0].volume, value: (map(.node) | unique)}) | from_entries) as $copies
# A server that KSail holds closed has lost its copies when it was emptied, and Longhorn builds
# none there before it opens. Only KSail opens it, so then the copies on the other workers are enough.
| [$held[] | select(control_plane | not) | .metadata.name] as $held_workers
| ($keepers - $held_workers) as $others
| def complete: ($copies[.metadata.name] // []) as $c
    | ($c | length) >= 3 or (($held_workers | length) == 1 and ($others - $c) == []);
  .
# A backup reads from a temporary volume with one copy.
| [$volumes[] | select(.status.kubernetesStatus.namespace != "velero")] as $kept
| [$kept[] | select(.status.state != "detached" and (.status.state != "attached" or
    (.status.robustness != "healthy" and (.status.robustness == "degraded" and ($held_workers | length) == 1 | not))))] as $ill
| [$kept[] | select(complete | not)] as $thin

# A database is complete when all its servers are ready and every standby receives from the
# main one. While KSail holds a worker closed, one member may wait for it, but only when no
# working member of that database is left there: that one would go away as well.
| [$streaming[] | select(.value[1] == "1") | .metric.address] as $receiving
| [$databases[]
    | .metadata.namespace as $ns | .metadata.name as $name
    | [$running[] | select(.metadata.namespace == $ns and .metadata.labels["cnpg.io/cluster"] == $name and
        .metadata.labels["cnpg.io/podRole"] == "instance" and ready)] as $up
    | [$up[] | select(.metadata.labels["cnpg.io/instanceRole"] == "primary")] as $main
    | [$up[] | select(.metadata.labels["cnpg.io/instanceRole"] == "replica")
        | select((.status.podIP + ":5432") as $a | $receiving | index($a))] as $following
    | (if ($held_workers | length) > 0 and
        ([$main[], $following[] | select(.spec.nodeName as $n | $held_workers | index($n))] | length) == 0
        then 1 else 0 end) as $spare
    | select(($main | length) != 1 or .status.currentPrimary != .status.targetPrimary or
        ($main | length) + ($following | length) < .spec.instances - ([$spare, .spec.instances - 1] | min) or
        ($spare == 0 and .status.phase != "Cluster in healthy state"))] as $incomplete

# OpenBao, mail and sign-in come back before the next server closes. One that waits for a
# server KSail holds closed cannot.
| [$running[]
    | select(.metadata.namespace | IN("openbao", "private-mail", "customer-identity"))
    | select(owned_by(["StatefulSet", "ReplicaSet"]) and (ready | not))
    | select((($held | length) > 0 and ((.spec.nodeName // "") as $n
        | $n == "" or any($held[]; .metadata.name == $n))) | not)] as $away

# Velero copies the files of a volume on the server where its program runs. So a program on
# the next server must be copied before it moves. When a main database is there, its role
# moves too, and that disturbs the copy of every member.
| ["Completed", "PartiallyFailed", "Failed", "FailedValidation", "Deleting"] as $ended
| [$backups[] | select(.status.phase | IN($ended[]) | not) | .metadata.uid] as $active
| (["Completed", "Failed", "Canceled"]) as $settled
| [$file_copies[] | select(.status.phase | IN($settled[]) | not) | .spec.pod.uid] as $copying
| ([$file_copies[] | select(.status.phase == "Completed")
    | .metadata.labels["velero.io/backup-uid"] as $b
    # The claim too: a program that has moved since then has a new identity, its claim has not.
    | "\($b) \(.spec.pod.uid) \(.spec.volume)", (.spec.tags["pvc-uid"] // empty | "\($b) \(.)")
    | {key: ., value: true}] | from_entries) as $saved
| ([$claims[] | {key: "\(.metadata.namespace)/\(.metadata.name)", value: .metadata.uid}] | from_entries) as $claim_uid
| [$running[] | select(.spec.nodeName == $next and .metadata.labels["cnpg.io/instanceRole"] == "primary")
    | "\(.metadata.namespace)/\(.metadata.labels["cnpg.io/cluster"])"] as $switching
# The backup skips some volumes on purpose, named by the claim's labels or by the program.
| ([$claims[] | . as $claim
    | select(any($left_out[];
        ((.storageClass // []) as $c | ($c | length) == 0 or ($c | index($claim.spec.storageClassName // ""))) and
        all(.pvcLabels | to_entries[]; $claim.metadata.labels[.key] == .value)))
    | {key: "\(.metadata.namespace)/\(.metadata.name)", value: true}] | from_entries) as $skipped
| [$running[]
    | select(.spec.nodeName == $next or
        ("\(.metadata.namespace)/\(.metadata.labels["cnpg.io/cluster"] // "")" as $d | $switching | index($d)))
    | .metadata.uid as $uid | .metadata.namespace as $ns
    | (.metadata.annotations["backup.velero.io/backup-volumes-excludes"] // "" | split(",")) as $excluded
    | select(($copying | index($uid)) or
        any(.spec.volumes[]? | select(.persistentVolumeClaim or .ephemeral)
            | select(.name | IN($excluded[]) | not)
            | "\($ns)/\(.persistentVolumeClaim.claimName // "")" as $claim
            | select($skipped[$claim] | not) | [.name, $claim_uid[$claim] // "unknown"]; . as [$v, $c]
          | any($active[]; $saved["\(.) \($uid) \($v)"] or $saved["\(.) \($c)"] | not)))] as $uncopied
| [$uploads[] | select(.status.phase | IN($settled[]) | not) | select((.status.node // $next) == $next)] as $uploading
| [$database_backups[] | select(.status.phase | IN("pending", "started", "running", "finalizing"))
    | "\(.metadata.namespace)/\(.spec.cluster.name)" as $d
    | select(any($running[]; .spec.nodeName == $next and
        "\(.metadata.namespace)/\(.metadata.labels["cnpg.io/cluster"] // "")" == $d))] as $database_copying
| [$restores[] | select(.status.phase | IN($ended[], "Canceled") | not)] as $restoring

# The programs of every worker that still has to restart must fit on the other workers. A
# worker that KSail holds closed counts, because it opens again before another one closes.
| [$permanent[] | select(control_plane | not) | .metadata.name as $n
    | [$running[] | select(.spec.nodeName == $n)] as $here
    | {name: $n, open: (ready and ((closed | not) or closed_by_ksail)), room: (.status.allocatable | {pods: (.pods | tonumber), cpu: (.cpu | cpu), memory: (.memory | bytes)}),
       used: ($here | map(size) | total),
       moves: [$here[] | select(owned_by(["DaemonSet", "Node", "InstanceManager"]) | not) | size]}] as $workers
| [$left[] as $n | $workers[] | select(.name == $n) | .moves as $moves
    | [$workers[] | select(.name != $n and .open)
        | {pods: (.room.pods - .used.pods), cpu: (.room.cpu - .used.cpu), memory: (.room.memory - .used.memory)}] as $free
    # The largest first, each to the server with the most free memory that can take it.
    | reduce ($moves | sort_by(-.memory, -.cpu))[] as $one ({free: $free, without: 0};
        ([.free | to_entries[] | select(.value.pods >= 1 and .value.cpu >= $one.cpu and .value.memory >= $one.memory)]
          | max_by(.value.memory)) as $to
        | if $to == null then .without += 1
          else .free[$to.key] |= {pods: (.pods - 1), cpu: (.cpu - $one.cpu), memory: (.memory - $one.memory)} end)
    | select(.without > 0) | .without] as $crowded

| {
    left: $left,
    finish: any($held[]; image == $new),
    wrong: [
      (if ($permanent | map(.metadata.name) | sort) != ($servers | sort) then "the permanent servers are not the approved ones" else empty end),
      some([$permanent[] | select(image | IN($old, $new) | not)] | length; "server(s) run an image that is neither the old nor the new one"),
      some([$permanent[] | select(address == "")] | length; "server(s) have no public address, so the order is unknown"),
      some([$permanent[] | select(closed and (closed_by_ksail | not))] | length; "server(s) are closed for new programs, and not by KSail"),
      (if ($held | length) > 1 then "KSail holds more than one server closed" else empty end),
      (if ($volumes | length) == 0 or ($databases | length) == 0 or ($backups | length) == 0
        then "the list of volumes, databases or backups is empty" else empty end),
      some([$volumes[] | select(.spec.dataEngine != "v2")] | length; "volume(s) do not run on Longhorn's V2 engine"),
      some([$volumes[] | select(.spec.engineNodeID as $n | $left | index($n))] | length; "volume(s) have their engine fixed to a server that would restart, see clear-engine-server.yaml"),
      (if ($managers | length) == 1 and
          any($managers[0].spec.template.spec.containers[]; (.command // []) + (.args // []) | . as $a | index("--data-engine-mode") as $i | $i != null and $a[$i + 1] == "v2-only")
        then empty else "Longhorn does not run in its V2-only mode, so it still needs iSCSI" end)
    ],
    sick: [
      some([$permanent[] | select(ready | not)] | length; "server(s) are not ready"),
      some([$permanent[] | select(control_plane | not) | select($storage_up[.metadata.name] | not)] | length; "server(s) have no working storage"),
      (if ($managers[0].status | .updatedNumberScheduled == .desiredNumberScheduled and .numberAvailable == .desiredNumberScheduled)
        then empty else "Longhorn is still starting on a server" end),
      some($ill | length; "volume(s) in use are not healthy"),
      some($thin | length; "volume(s) have fewer than three healthy copies"),
      # A restart must not interrupt the removal of a snapshot.
      some(([$snapshots[] | select(.status.markRemoved == true or .metadata.deletionTimestamp != null) | .spec.volume] +
          [$engines[] | select(any(.status.purgeStatus // {} | .[]; .isPurging == true)) | .spec.volumeName]) | unique | length;
        "volume(s) still have a snapshot removed"),
      some($incomplete | length; "database(s) are not complete, or a standby does not follow"),
      some($away | length; "program(s) of OpenBao, mail or sign-in are not ready"),
      some($crowded | add // 0; "program(s) would find no room on the other workers")
    ],
    busy: [
      some($uncopied | length; "program(s) still have to be copied by the running backup"),
      some($uploading | length; "volume(s) are being uploaded by a backup"),
      some($database_copying | length; "database backup(s) are running"),
      some($restoring | length; "restore(s) are running")
    ],
    progress: {ill: ($ill | map(.metadata.name) | sort), copies: ($copies | map_values(length)), away: ($away | map(.metadata.name) | sort),
      incomplete: ($incomplete | map([.metadata.namespace, .metadata.name, .status.readyInstances])),
      rebuilt: [$engines[] | .status.rebuildStatus // {} | to_entries[] | [.key, .value.progress]] | sort,
      ready: [$permanent[] | select(ready) | .metadata.name], saved: ($saved | length), crowded: $crowded}
  }
