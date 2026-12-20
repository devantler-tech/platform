package main

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
)

func TestAttachedWithdrawalRetainsMediaAndRefusesLiveReplicas(t *testing.T) {
	const selection, name, ns = "temporary-v1-1", "autoscale-longhorn-v1-abc", "longhorn-system"
	const registrationRun = "42"
	source, prior := strings.Repeat("a", 40), strings.Repeat("b", 40)
	artifact := "sha256:" + strings.Repeat("c", 64)
	for _, occupied := range []bool{false, true} {
		t.Run(strconv.FormatBool(occupied), func(t *testing.T) {
			disks := blockDisksFor(temporaryRawID(selection))
			disks[temporaryAttachedDiskName] = attachedRegistrationDiskSpec(true)
			status := object{"diskUUID": rustFSFixtureUID(9), "diskType": "block", "conditions": readyConditions(),
				"diskPath":         text(disks, temporaryAttachedDiskName, "path"),
				"storageScheduled": float64(0), "scheduledReplica": object{}, "scheduledBackingImage": object{}}
			diskStatus := object{temporaryAttachedDiskName: status}
			node := rustFSObject("longhorn.io/v1beta2", "Node", ns, name, 5,
				object{"disks": disks, "allowScheduling": true, "evictionRequested": false}, object{"diskStatus": diskStatus})
			registration := rustFSObject("v1", "ConfigMap", ns, attachedRegistrationName(selection), 6, nil, nil)
			record := attachedRegistration{
				Version: 1, Run: registrationRun, Source: prior, ActivationUID: rustFSFixtureUID(7),
				PreparationUID: rustFSFixtureUID(8), PreparationDigest: strings.Repeat("d", 64), PartitionUUID: rustFSFixtureUID(10),
				Disk: cnpgRecoveryDiskBinding{Selection: selection, Node: name, NodeUID: benchmarkIdentity(node).UID,
					DiskName: temporaryAttachedDiskName, DiskUUID: rustFSFixtureUID(9), InstanceManager: "old-manager"},
			}
			data, err := json.Marshal(record)
			if err != nil {
				t.Fatal(err)
			}
			registration["immutable"] = true
			registration["data"] = object{"record": string(data)}
			annotations := object{temporaryActivationOwner: record.ActivationUID, attachedRegistrationOwner: benchmarkIdentity(registration).UID}
			valueObject(node, "metadata")["annotations"] = annotations
			valueObject(node, "metadata")["labels"] = object{migrationEnabledLabel: "true"}
			release := rustFSObject("source.toolkit.fluxcd.io/v1", "OCIRepository", "flux-system", "flux-system", 11,
				object{"verify": object{"provider": "cosign"}}, object{
					"observedGeneration": 1, "artifact": object{"revision": "latest@" + artifact},
					"conditions": append(readyConditions(), object{"type": "SourceVerified", "status": "True"})})
			replicas := []object{}
			if occupied {
				replicas = append(replicas, rustFSObject("longhorn.io/v1beta2", "Replica", ns, "retained-replica", 12,
					object{"nodeID": name, "diskID": record.Disk.DiskUUID}, nil))
			}
			writes := 0
			c := client{context: "admin@prod", run: func(_ context.Context, payload []byte, program string, args ...string) ([]byte, error) {
				switch program {
				case "gh":
					if strings.Join(args, " ") != "api repos/devantler-tech/platform/actions/runs/42/attempts/1" {
						t.Fatalf("unexpected workflow read: %v", args)
					}
					return json.Marshal(object{"status": "completed", "head_sha": prior, "head_branch": "main",
						"event": "workflow_dispatch", "run_attempt": 1, "path": ".github/workflows/prepare-longhorn-v2-node.yaml"})
				case "git":
					return []byte(source + "\trefs/heads/main\n"), nil
				case "kubectl":
					switch args[2] + " " + args[3] + " " + args[4] {
					case "get configmap " + attachedRegistrationName(selection):
						return json.Marshal(registration)
					case "get " + attachedV2SourceKind + " flux-system":
						return json.Marshal(release)
					case "get nodes.longhorn.io " + name:
						return json.Marshal(node)
					case "get nodes.longhorn.io --output=json":
						return json.Marshal(object{"items": []object{node}})
					case "get replicas.longhorn.io --output=json":
						return json.Marshal(object{"items": replicas})
					case "get backingimages.longhorn.io --output=json", "get backingimagedatasources.longhorn.io --output=json",
						"get shards.longhorn.io --output=json", "get shardgroups.longhorn.io --output=json", "get orphans.longhorn.io --output=json":
						return []byte(`{"items":[]}`), nil
					case "patch nodes.longhorn.io " + name:
						var patch []object
						if json.Unmarshal(payload, &patch) != nil || len(patch) < 5 ||
							!recoveryJSONEqual(patch[:2], identityTests(node)) || text(patch[2], "path") != attachedRegistrationPath {
							t.Fatalf("patch lacks ownership tests: %s", payload)
						}
						writes++
						switch text(patch[4], "path") {
						case attachedSchedulingFlag:
							if writes != 1 || value(patch[4], "value") != false {
								t.Fatal("withdrawal must first close scheduling")
							}
							disks[temporaryAttachedDiskName] = attachedRegistrationDiskSpec(false)
						case attachedDiskPath:
							if writes != 2 || occupied || text(patch[4], "op") != "remove" {
								t.Fatal("withdrawal removed an occupied or unsafely scoped disk")
							}
							delete(disks, temporaryAttachedDiskName)
							delete(diskStatus, temporaryAttachedDiskName)
							delete(annotations, attachedRegistrationOwner)
						default:
							t.Fatalf("unexpected mutation: %s", payload)
						}
						valueObject(node, "metadata")["resourceVersion"] = strconv.Itoa(23 + writes)
						return nil, nil
					}
				}
				t.Fatalf("unexpected withdrawal command: %s %v", program, args)
				return nil, nil
			}}
			a := temporaryV2Activation{c: c, owner: "43", source: source}
			err = a.withdrawAttachedCapacity(t.Context(), selection, artifact, registrationRun, prior)
			if occupied {
				if err == nil || writes != 1 || value(disks, temporaryAttachedDiskName, "allowScheduling") != false {
					t.Fatalf("occupied disk must stay registered and held: writes=%d error=%v", writes, err)
				}
			} else {
				if err != nil || writes != 2 {
					t.Fatalf("empty disk must be withdrawn: writes=%d error=%v", writes, err)
				}
				if err := a.withdrawAttachedCapacity(t.Context(), selection, artifact, registrationRun, prior); err != nil || writes != 2 {
					t.Fatalf("withdrawal readback retry performed another mutation: writes=%d error=%v", writes, err)
				}
			}
		})
	}
}
