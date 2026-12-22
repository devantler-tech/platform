package main

import (
	"fmt"
	"testing"
)

func TestClickHouseCopyNeedsFreshSpaceOnEveryStagedReplicaDisk(t *testing.T) {
	target := benchmarkResource{Namespace: "longhorn-system", Name: "stage", UID: "12345678-4321-4321-8432-012345678900"}
	const size = 35 * recoveryGiB
	const maximum = 100 * recoveryGiB
	const available = size + maximum/4 + 6*recoveryGiB + 1
	sizeText := fmt.Sprint(size)
	for _, fault := range []string{"", "full disk", "missing replica reservation", "replacement disk", "same domain", "wrong volume owner"} {
		t.Run(fault, func(t *testing.T) {
			volume := clickHouseHeadroomResource("Volume", target.Name, target.UID)
			volume["spec"] = object{"dataEngine": "v2", "numberOfReplicas": float64(3), "size": sizeText}
			var nodes, replicas []object
			var bindings []cnpgRecoveryDiskBinding
			for i := 0; i < 3; i++ {
				nodeName, diskID, replicaName := fmt.Sprintf("node-%d", i), fmt.Sprintf("disk-%d", i), fmt.Sprintf("replica-%d", i)
				nodeUID := fmt.Sprintf("12345678-4321-4321-8432-01234567891%d", i)
				replicaUID := fmt.Sprintf("12345678-4321-4321-8432-01234567892%d", i)
				node := clickHouseHeadroomResource("Node", nodeName, nodeUID)
				replica := clickHouseHeadroomResource("Replica", replicaName, replicaUID)
				path := "/dev/mapper/luks2-r-longhorn"
				disk := object{"diskUUID": diskID, "diskType": "block", "diskDriver": "aio", "diskPath": path,
					"instanceManagerName": "manager-" + nodeName, "storageMaximum": float64(maximum), "storageAvailable": float64(available),
					"scheduledReplica": object{replicaName: float64(size)}, "conditions": []any{object{"type": "Ready", "status": "True"}}}
				node["spec"] = object{"evictionRequested": false, "disks": object{"longhorn-v2": object{
					"diskType": "block", "path": path, "storageReserved": float64(4 * recoveryGiB), "evictionRequested": false}}}
				node["status"] = object{"diskStatus": object{"longhorn-v2": disk}}
				valueObject(replica, "metadata")["ownerReferences"] = []any{object{
					"kind": "Volume", "apiVersion": "longhorn.io/v1beta2", "name": target.Name, "uid": target.UID}}
				replica["spec"] = object{"volumeName": target.Name, "nodeID": nodeName, "diskID": diskID,
					"dataEngine": "v2", "active": true, "volumeSize": sizeText}
				if i == 2 {
					switch fault {
					case "full disk":
						disk["storageAvailable"] = float64(available - 1)
					case "missing replica reservation":
						delete(valueObject(disk, "scheduledReplica"), replicaName)
					case "replacement disk":
						disk["diskUUID"] = "replacement"
					case "same domain":
						valueObject(replica, "spec")["nodeID"] = "node-0"
						valueObject(replica, "spec")["diskID"] = "disk-0"
					case "wrong volume owner":
						valueObject(replica, "metadata")["ownerReferences"] = nil
					}
				}
				nodes, replicas = append(nodes, node), append(replicas, replica)
				bindings = append(bindings, cnpgRecoveryDiskBinding{
					Node: nodeName, NodeUID: nodeUID, DiskUUID: diskID, InstanceManager: "manager-" + nodeName,
				})
			}
			err := verifyCorootClickHouseReplicaHeadroom(target, volume, replicas, nodes, bindings)
			if (err != nil) != (fault != "") {
				t.Fatalf("replica headroom guard returned %v", err)
			}
		})
	}
}

func clickHouseHeadroomResource(kind, name, uid string) object {
	return object{"apiVersion": "longhorn.io/v1beta2", "kind": kind, "metadata": object{
		"name": name, "uid": uid, "namespace": "longhorn-system", "resourceVersion": "1",
	}}
}
