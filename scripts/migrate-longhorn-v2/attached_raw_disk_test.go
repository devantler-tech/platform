package main

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
)

func TestAttachedRawDiskUsesTheExactProviderAliasAndRejectsDiscoveredData(t *testing.T) {
	const uid = "b286e4f7-51db-4bc1-aa4d-65dd9cf592cb"
	const boot = "b4a63013-08ed-4bbf-9954-760fd678ed3f"
	const source = "acef1536f21e1b8cf32d62c6045fc989fa8e55d6"
	const path = "/dev/disk/by-id/scsi-0HC_Volume_121"
	plan := attachedRawDiskPlan{VolumeID: 121, ServerID: 321, SizeGB: 160, Run: "123", Source: source}
	for _, fault := range []string{
		"", "temporary target", "unregistered autoscale", "changed temporary boot", "wrong temporary pool",
		"wrong host", "missing native assignee", "wrong assignee type", "conflicting legacy projection",
		"old allocation", "mismatched alias", "duplicate alias", "missing native read",
		"filesystem signature", "partition", "read-only device", "undersized backend", "boot identity missing",
	} {
		t.Run(fault, func(t *testing.T) {
			plan := plan
			node := object{
				"apiVersion": "v1", "kind": "Node",
				"metadata": object{"name": "prod-worker-1", "uid": uid, "resourceVersion": "10"},
				"spec":     object{"providerID": "hcloud://321"},
				"status":   object{"nodeInfo": object{"bootID": boot}, "conditions": []any{object{"type": "Ready", "status": "True"}}},
			}
			provider := object{"id": float64(121), "assignee": object{"id": float64(321), "type": "server"},
				"size": float64(160), "status": "available",
				"linux_device": path, "labels": object{attachedStorageOwnerLabel: "123", attachedStorageSourceLabel: source}}
			disk := object{"metadata": object{"type": "Disks.block.talos.dev"},
				"spec": object{"model": "Volume", "transport": "virtio", "dev_path": "/dev/vdf", "size": float64(160_000_000_000),
					"symlinks": []any{path}}}
			blank := object{"metadata": object{"type": "DiscoveredVolumes.block.talos.dev"},
				"spec": object{"type": "disk", "dev_path": "/dev/vdf"}}
			disks, discovered := []object{disk}, []object{blank}
			switch fault {
			case "temporary target", "unregistered autoscale", "changed temporary boot", "wrong temporary pool":
				const name = "autoscale-longhorn-v1-048dc1527c4fba90"
				const machine = "f1b3a5cc-85f6-4f2c-9e90-0c8b3ab3d2c1"
				valueObject(node, "metadata")["name"] = name
				valueObject(node, "metadata")["labels"] = object{migrationPoolLabel: "v1"}
				valueObject(node, "status", "nodeInfo")["systemUUID"] = machine
				if fault != "unregistered autoscale" {
					plan.Temporary = &temporaryV2Binding{
						Selection: "temporary-v1-2", Name: name, NodeUID: uid, ProviderID: "hcloud://321",
						BootID: boot, MachineUUID: machine, RawPartitionUUID: "2f44d4f5-c55c-43f8-94a9-4fd4411717ca",
						PreparationUID: "62136f91-2439-4c20-99e9-c91ece6cd9de",
						EphemeralUUID:  "fa6169df-f8e1-4e31-bdb6-1c3fb7c3d973", LonghornUID: "cdd6b902-67bb-4026-bd5c-17dab3f08182",
					}
				}
				if fault == "changed temporary boot" {
					valueObject(node, "status", "nodeInfo")["bootID"] = "303f5144-509c-4caf-bb76-7f6d63ade82a"
				}
				if fault == "wrong temporary pool" {
					plan.Temporary.Selection = "temporary-v2-1"
				}
			case "wrong host":
				valueObject(provider, "assignee")["id"] = float64(123)
			case "missing native assignee":
				delete(provider, "assignee")
				provider["server"] = float64(321)
			case "wrong assignee type":
				valueObject(provider, "assignee")["type"] = "other"
			case "conflicting legacy projection":
				provider["server"] = float64(123)
			case "old allocation":
				valueObject(provider, "labels")[attachedStorageOwnerLabel] = "122"
			case "mismatched alias":
				valueObject(disk, "spec")["symlinks"] = []any{"/dev/disk/by-id/scsi-0HC_Volume_120"}
			case "duplicate alias":
				disks = append(disks, disk)
			case "missing native read":
				discovered = nil
			case "filesystem signature":
				// The Cloud API need not expose a format for a disk containing a filesystem.
				valueObject(blank, "spec")["filesystem_block_size"] = float64(4096)
			case "partition":
				discovered = append(discovered, object{"spec": object{"parent_dev_path": "/dev/vdf"}})
			case "read-only device":
				valueObject(disk, "spec")["readonly"] = true
			case "undersized backend":
				valueObject(disk, "spec")["size"] = float64(100_000_000_000)
			case "boot identity missing":
				valueObject(node, "status", "nodeInfo")["bootID"] = ""
			}
			proof, err := qualifyAttachedRawDisk(plan, node, provider, disks, discovered)
			if fault != "" && fault != "temporary target" {
				if err == nil {
					t.Fatal("an ambiguous, existing, or differently attached device was accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			config, err := attachedRawVolumeConfig(proof)
			if err != nil || text(config, "kind") != "RawVolumeConfig" || text(config, "name") != "lh-attached-121" ||
				text(config, "provisioning", "diskSelector", "match") != "!system_disk && \""+path+"\" in disk.symlinks" ||
				text(config, "provisioning", "minSize") != "147GiB" || text(config, "provisioning", "maxSize") != "147GiB" ||
				text(config, "encryption", "provider") != "luks2" {
				t.Fatalf("the independent encrypted target configuration was not proven: %v", err)
			}
		})
	}
}

func TestAttachedDiskSourceCensusRequiresACompleteNativeInventory(t *testing.T) {
	for _, scenario := range []string{"complete", "wrong type", "continued", "alias", "duplicate", "malformed handle"} {
		t.Run(scenario, func(t *testing.T) {
			pv := func(name, uid, driver, source string) object {
				return object{
					"metadata": object{"name": name, "uid": uid, "resourceVersion": "3"},
					"spec":     object{"csi": object{"driver": driver, "volumeHandle": source}},
				}
			}
			const driver = "csi.hetzner.cloud"
			source := "120"
			kind := "PersistentVolumeList"
			metadata := object{"resourceVersion": "456"}
			switch scenario {
			case "wrong type":
				kind = "List"
			case "continued":
				metadata["continue"] = "more"
			case "alias":
				source = "121"
			case "duplicate":
				source = "100"
			case "malformed handle":
				source = "0120"
			}
			items := []object{
				pv("previous", "7bce200b-9413-41bb-9baa-15e3331ed094", driver, source),
				pv("previous-two", "3754379d-4803-493e-8ea4-67f882a161dd", driver, "100"),
				pv("independent", "408bfd8f-4123-4245-b4a2-b9742225ad11", "driver.longhorn.io", "121"),
			}
			c := client{context: "admin@prod", run: func(_ context.Context, input []byte, program string, args ...string) ([]byte, error) {
				if input != nil || program != "kubectl" || !slices.Equal(args, []string{"--context=admin@prod", "--request-timeout=20s", "get", "--raw=/api/v1/persistentvolumes"}) {
					t.Fatal("expected an unfiltered native persistent volume GET")
				}
				return json.Marshal(object{"apiVersion": "v1", "kind": kind, "metadata": metadata, "items": items})
			}}
			sources, err := c.readAttachedProviderSources(t.Context(), "121")
			if scenario == "complete" {
				if err != nil || !slices.Equal(sources, []string{"100", "120"}) {
					t.Fatalf("complete native inventory not accepted: %v", err)
				}
			} else if err == nil || sources != nil {
				t.Fatal("an unsafe source inventory returned a usable result")
			}
		})
	}
}
