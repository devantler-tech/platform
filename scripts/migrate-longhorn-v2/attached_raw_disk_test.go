package main

import "testing"

func TestAttachedRawDiskUsesTheExactProviderAliasAndRejectsDiscoveredData(t *testing.T) {
	const uid = "b286e4f7-51db-4bc1-aa4d-65dd9cf592cb"
	const boot = "b4a63013-08ed-4bbf-9954-760fd678ed3f"
	const source = "acef1536f21e1b8cf32d62c6045fc989fa8e55d6"
	const path = "/dev/disk/by-id/scsi-0HC_Volume_121"
	plan := attachedRawDiskPlan{VolumeID: 121, ServerID: 321, SizeGB: 160, Run: "123", Source: source}
	for _, fault := range []string{
		"", "wrong host", "missing native assignee", "wrong assignee type", "conflicting legacy projection",
		"old allocation", "mismatched alias", "duplicate alias", "missing native read",
		"filesystem signature", "partition", "read-only device", "undersized backend", "boot identity missing",
	} {
		t.Run(fault, func(t *testing.T) {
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
			if fault != "" {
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
