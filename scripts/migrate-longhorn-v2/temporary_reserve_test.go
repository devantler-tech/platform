package main

import (
	"strings"
	"testing"

	"github.com/devantler-tech/platform/internal/longhorninventory"
)

func TestTemporaryReserveDecodesNativeDiscoveredVolumeIdentity(t *testing.T) {
	const first = `{"metadata":{"namespace":"runtime","type":"DiscoveredVolumes.block.talos.dev","id":"dm-1"},"spec":{"type":"disk"}}`
	const second = `{"metadata":{"namespace":"runtime","type":"DiscoveredVolumes.block.talos.dev","id":"sda1"},"spec":{"type":"partition"}}`
	stream := first + "\n" + second + "\n"
	rows, err := decodeTemporaryReserveDevices([]byte(stream))
	if err != nil || len(rows) != 2 || text(rows[0], "metadata", "id") != "dm-1" || text(rows[1], "metadata", "id") != "sda1" {
		t.Fatalf("valid Talos device stream was refused: %v", err)
	}
	for _, invalid := range []string{
		strings.Replace(stream, `"runtime"`, `"block"`, 1),
		strings.Replace(stream, "DiscoveredVolumes", "VolumeStatuses", 1),
		strings.Replace(stream, "sda1", "dm-1", 1),
		stream + "{",
	} {
		if rows, err := decodeTemporaryReserveDevices([]byte(invalid)); err == nil || rows != nil {
			t.Fatal("an invalid or incomplete device stream was accepted")
		}
	}
}

func TestReservedCapacityMatchesTheUnusedPreparedExtent(t *testing.T) {
	const oldUUID = "12345678-1234-4234-8234-000000000009"
	for _, fault := range []string{"", "changed extent", "filesystem identity differs", "wrong temporary pool", "previously registered",
		"active mapper reused", "prepared UUID reused", "missing encryption", "filesystem signature discovered"} {
		t.Run(fault, func(t *testing.T) {
			node, storage, stage, ephemeral, pool := temporaryRawBindingFixture()
			pool.role, pool.name, pool.count = "v2", "autoscale-longhorn-v2", 1
			name := "autoscale-longhorn-v2-1234567890abcdef"
			valueObject(node, "metadata")["name"] = name
			valueObject(node, "metadata", "labels")[migrationPoolLabel] = "v2"
			valueObject(storage, "metadata")["name"] = name
			valueObject(stage, "metadata")["id"] = "r-longhorn-stage"
			boot := text(node, "status", "nodeInfo", "bootID")
			binding, err := projectTemporaryV2Binding("temporary-v2-1", node, storage, stage, ephemeral, pool, boot, text(ephemeral, "spec", "uuid"))
			if err != nil {
				t.Fatal(err)
			}
			raw, _ := rawFixture()
			valueObject(raw, "spec")["location"] = "/dev/sda7"
			valueObject(raw, "spec")["mountLocation"] = "/dev/dm-7"
			valueObject(raw, "spec")["partitionUUID"] = oldUUID
			record := journal{
				Schema: 3, Phase: "prepared", Target: name, TemporarySelection: binding.Selection, NodeUID: binding.NodeUID,
				ProviderID: binding.ProviderID, MachineUUID: binding.MachineUUID, LonghornUID: binding.LonghornUID,
				PreparedRawUUID: binding.RawPartitionUUID, RetainedRawUUID: oldUUID, RetainedExtentDigest: strings.Repeat("a", 64),
				OriginalDisks: object{}, StagingLayout: true, OriginalBootID: "12345678-1234-4234-8234-000000000010",
			}
			native := longhorninventory.RetainedLayoutIdentity{
				PartitionUUID: oldUUID, ExtentDigest: record.RetainedExtentDigest, EphemeralUUID: binding.EphemeralUUID,
				StageStatusPresent: true, StagePartitionUUID: binding.RawPartitionUUID,
			}
			discovered := []object{{"metadata": object{"type": "DiscoveredVolumes.block.talos.dev"},
				"spec": object{"type": "disk", "dev_path": "/dev/dm-7"}}}
			switch fault {
			case "changed extent":
				native.ExtentDigest = strings.Repeat("b", 64)
			case "filesystem identity differs":
				native.EphemeralUUID = oldUUID
			case "wrong temporary pool":
				binding.Selection = "temporary-v1-1"
			case "previously registered":
				record.OriginalDisks = object{"stray": object{}}
			case "active mapper reused":
				valueObject(raw, "spec")["mountLocation"] = text(stage, "spec", "mountLocation")
			case "prepared UUID reused":
				native.PartitionUUID = binding.RawPartitionUUID
			case "missing encryption":
				valueObject(raw, "spec")["encryptionProvider"] = ""
			case "filesystem signature discovered":
				valueObject(discovered[0], "spec")["name"] = "xfs"
			}
			if err := verifyUnusedTemporaryReserve(binding, record, native, raw, stage, ephemeral, discovered); (err != nil) != (fault != "") {
				t.Fatalf("reserve proof for %q: %v", fault, err)
			}
		})
	}
}
func TestTemporaryReserveObservationUsesOnlyTheReviewedReadScope(t *testing.T) {
	for _, scenario := range []struct {
		program string
		args    []string
		allowed bool
	}{
		{"gh", []string{"api", "repos/devantler-tech/platform/actions/runs/123/attempts/1"}, true},
		{"gh", []string{"api", "repos/devantler-tech/platform/actions/runs/123/attempts/2"}, false},
		{"kubectl", []string{"--context=admin@prod", "--request-timeout=20s", "get", "pods", "--output=json", "--all-namespaces"}, true},
		{"kubectl", []string{"--context=admin@prod", "--request-timeout=20s", "get", "secrets", "--output=json", "--all-namespaces"}, false},
		{"kubectl", []string{"--context=admin@prod", "--request-timeout=20s", "patch", "nodes.longhorn.io", "worker"}, false},
		{"kubectl", []string{"--context=admin@prod", "--request-timeout=20s", "get", "configmap",
			"longhorn-v2-prepare-temporary-v2-1", "--output=json", "--namespace=longhorn-system"}, true},
		{"kubectl", []string{"--context=admin@prod", "--request-timeout=20s", "get", "configmap",
			recordedReplacementFixture().Targets["temporary-v1-1"].PreparationJournal(), "--output=json", "--namespace=longhorn-system"}, true},
		{"kubectl", []string{"--context=admin@prod", "--request-timeout=20s", "get", "configmap",
			"longhorn-v2-prepare-temporary-v1-2-a", "--output=json", "--namespace=longhorn-system"}, true},
		{"kubectl", []string{"--context=admin@prod", "--request-timeout=20s", "get", "configmap",
			"longhorn-v2-prepare-temporary-v1-1-00000000000000000", "--output=json", "--namespace=longhorn-system"}, false},
		{"kubectl", []string{"--context=admin@prod", "--request-timeout=20s", "get", "configmap",
			"longhorn-v2-prepare-temporary-v1-1-latest", "--output=json", "--namespace=longhorn-system"}, false},
		{"kubectl", []string{"--context=admin@prod", "--request-timeout=20s", "get", "configmap",
			"longhorn-v2-prepare-temporary-v2-1-a", "--output=json", "--namespace=longhorn-system"}, false},
		{"kubectl", []string{"--context=admin@prod", "--request-timeout=20s", "get", "configmap",
			"longhorn-v2-prepare-temporary-v1-1-a", "--output=json", "--namespace=default"}, false},
		{"kubectl", []string{"--context=admin@prod", "--request-timeout=20s", "get", "configmap",
			"other", "--output=json", "--namespace=longhorn-system"}, false},
		{"talosctl", []string{"--nodes=10.0.3.1", "get", "discoveredvolume", "--output=json"}, true},
		{"talosctl", []string{"--nodes=192.0.2.12", "get", "discoveredvolume", "--output=json"}, false},
		{"talosctl", []string{"--nodes=10.0.3.1", "get", "machineconfig", "--output=json"}, false},
	} {
		if got := temporaryReserveReadAllowed(scenario.program, scenario.args); got != scenario.allowed {
			t.Fatalf("observer read scope %s %v: allowed=%t", scenario.program, scenario.args, got)
		}
	}
	env := dispatchFixture()
	env["LONGHORN_V2_OPERATION"] = temporaryReserveObservation
	env["LONGHORN_V2_NODE"] = temporaryReserveSelection
	env["LONGHORN_V2_DATABASE"] = ""
	env["LONGHORN_V2_CONFIRM"] = temporaryReserveObservation + ":" + temporaryReserveSelection
	getenv := func(key string) string { return env[key] }
	if err := authorizeTemporaryReserveObservation(getenv); err != nil {
		t.Fatal(err)
	}
	env["LONGHORN_V2_NODE"] = "temporary-v1-1"
	if err := authorizeTemporaryReserveObservation(getenv); err == nil {
		t.Fatal("a different retained extent was admitted")
	}
}
