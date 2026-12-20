package main

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func TestAttachedPreparationReadbackAfterInterruptedApply(t *testing.T) {
	f := newReserveFlow(t)
	a := f.a
	const selection, originalRun = "temporary-v1-1", "6001"
	const prepUID = "12345678-2222-4234-8234-000000000033"
	const acquisitionUID = "12345678-2222-4234-8234-000000000034"
	source, artifact := a.source, "sha256:"+strings.Repeat("b", 64)
	storage, err := a.observeRecoveryStorage(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	target := storage.Targets[selection]
	node := f.inventory.s.nodes[slices.IndexFunc(f.inventory.s.nodes, func(o object) bool {
		return text(o, "metadata", "name") == target.Name
	})]
	node["apiVersion"], node["kind"] = "v1", "Node"
	longhornNode := f.inventory.s.storageNodes[slices.IndexFunc(f.inventory.s.storageNodes, func(o object) bool {
		return text(o, "metadata", "name") == target.Name
	})]
	address, err := workerPrivateAddress(node)
	if err != nil {
		t.Fatal(err)
	}
	provider, _ := attachedVolumeProviderID(target.ProviderID)
	selector, err := attachedDiskSelector(121)
	if err != nil {
		t.Fatal(err)
	}
	configRaw, configEphemeral := desiredConfigFixture()
	configAttached, _ := desiredConfigFixture()
	valueObject(configAttached, "metadata")["id"] = temporaryAttachedRawID
	provisioning := valueObject(configAttached, "spec", "provisioning")
	provisioning["diskSelector"] = object{"match": selector}
	provisioning["partitionSpec"] = object{"grow": false, "minSize": float64(56 * recoveryGiB)}
	for _, config := range []object{configRaw, configEphemeral, configAttached} {
		metadata := valueObject(config, "metadata")
		metadata["type"], metadata["namespace"], metadata["phase"] = "VolumeConfigs.block.talos.dev", "runtime", "running"
	}
	volumeRaw, err := a.c.talosVolume(t.Context(), address, "r-longhorn")
	if err != nil {
		t.Fatal(err)
	}
	volumeEphemeral, err := a.c.talosVolume(t.Context(), address, "EPHEMERAL")
	if err != nil {
		t.Fatal(err)
	}
	volumeState, _ := rawFixture()
	valueObject(volumeState, "metadata")["id"] = "STATE"
	const ephemeralID = "12345678-2222-4234-8234-000000000037"
	// Provider custody requires UUIDs where the shared activation fixture
	// uses synthetic aliases. Change each identity in all its native owners.
	nativeIDs := strings.NewReplacer(
		target.MachineUUID, "12345678-2222-4234-8234-000000000038",
		target.LonghornUID, "12345678-2222-4234-8234-000000000039",
		target.PreparationUID, "12345678-2222-4234-8234-000000000040",
		target.EphemeralUUID, ephemeralID,
	)
	for _, row := range []object{f.inventory.record, node, longhornNode, f.inventory.preparations[selection]} {
		raw, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		var native object
		if err := json.Unmarshal([]byte(nativeIDs.Replace(string(raw))), &native); err != nil {
			t.Fatal(err)
		}
		maps.Copy(row, native)
	}
	valueObject(volumeEphemeral, "spec")["uuid"] = ephemeralID
	valueObject(volumeEphemeral, "spec")["partitionUUID"] = "12345678-2222-4234-8234-000000000035"
	volumeAttached, _ := rawFixture()
	volumeAttached["metadata"] = object{"id": temporaryAttachedRawID, "type": "VolumeStatuses.block.talos.dev", "namespace": "runtime", "phase": "running"}
	spec := valueObject(volumeAttached, "spec")
	spec["size"], spec["location"], spec["parentLocation"] = float64(56*recoveryGiB), "/dev/sdc1", "/dev/sdc"
	spec["mountLocation"] = "/dev/dm-8"
	layout, err := attachedPreparationLayoutDigest(map[string]object{"EPHEMERAL": configEphemeral, "r-longhorn": configRaw},
		map[string]object{"STATE": valueObject(volumeState, "spec"), "EPHEMERAL": valueObject(volumeEphemeral, "spec"), "r-longhorn": valueObject(volumeRaw, "spec")})
	if err != nil {
		t.Fatal(err)
	}
	intent := func(name, uid string, data object) object {
		return object{"apiVersion": "v1", "kind": "ConfigMap", "immutable": true,
			"metadata": object{"name": name, "namespace": "longhorn-system", "uid": uid, "resourceVersion": "2"}, "data": data}
	}
	acquired := intent(attachedCapacityIntentName(selection), acquisitionUID, object{
		"run": "6000", "source": source, "artifact": artifact, "activation": storage.Activation.UID,
		"selection": selection, "nodeUID": target.NodeUID, "providerID": target.ProviderID, "bootID": target.BootID, "providerGB": "57",
	})
	prepared := intent(attachedPreparationIntentName(selection), prepUID, object{
		"run": originalRun, "source": source, "artifact": artifact, "observation": strings.Repeat("c", 64),
		"acquisitionUID": acquisitionUID, "acquisitionRun": "6000", "acquisitionSource": source, "nodeUID": target.NodeUID,
		"bootID": target.BootID, "volume": "121", "device": "/dev/sdc", "selection": selection, "layout": layout,
	})
	release := object{"apiVersion": "source.toolkit.fluxcd.io/v1", "kind": "OCIRepository",
		"metadata": object{"name": "flux-system", "namespace": "flux-system", "uid": prepUID, "resourceVersion": "2", "generation": 1},
		"spec":     object{"verify": object{"provider": "cosign"}},
		"status": object{"artifact": object{"revision": "latest@" + artifact}, "observedGeneration": 1,
			"conditions": []object{{"type": "Ready", "status": "True"}, {"type": "SourceVerified", "status": "True"}}},
	}
	reads := 0
	transport := openBaoProviderTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/volumes/121" {
			t.Fatalf("readback escaped the owned provider GET: %s %s", r.Method, r.URL.Path)
		}
		reads++
		body, err := json.Marshal(object{"volume": object{"id": 121, "size": 57, "status": "available",
			"assignee": object{"type": "server", "id": provider}, "linux_device": providerDeviceLink + "121",
			"labels": object{attachedStorageOwnerLabel: "6000", attachedStorageSourceLabel: source}}})
		if err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
	})
	delegate := a.c.run
	var lastCommands []string
	a.c.run = func(ctx context.Context, input []byte, program string, args ...string) ([]byte, error) {
		lastCommands = append(lastCommands, program+" "+strings.Join(args, " "))
		if input != nil || !attachedV2CapacityReadAllowed(program, args) {
			t.Fatalf("readback escaped its read-only command scope: %s %v", program, args)
		}
		switch {
		case program == "gh" && args[1] == "repos/devantler-tech/platform/actions/runs/6001/attempts/1":
			return json.Marshal(object{"id": 6001, "status": "completed", "conclusion": "failure", "head_sha": source,
				"head_branch": "main", "event": "workflow_dispatch", "run_attempt": 1, "path": ".github/workflows/prepare-longhorn-v2-node.yaml"})
		case program == "kubectl" && args[3] == attachedV2SourceKind:
			return json.Marshal(release)
		case program == "kubectl" && args[3] == "--raw=/api/v1/persistentvolumes":
			return []byte(`{"apiVersion":"v1","kind":"PersistentVolumeList","metadata":{"resourceVersion":"456"},"items":[]}`), nil
		case program == "kubectl" && args[3] == "configmap" && args[4] == attachedPreparationIntentName(selection):
			return json.Marshal(prepared)
		case program == "kubectl" && args[3] == "configmap" && args[4] == attachedCapacityIntentName(selection):
			return json.Marshal(acquired)
		case program == "talosctl" && args[0] == "--nodes="+address:
			switch {
			case args[2] == "disks":
				return json.Marshal(object{"metadata": object{"id": "sdc", "type": "Disks.block.talos.dev", "namespace": "runtime", "phase": "running"},
					"spec": object{"dev_path": "/dev/sdc", "symlinks": []string{providerDeviceLink + "121"}}})
			case args[2] == "volumeconfig" && len(args) == 4:
				var output strings.Builder
				writer := json.NewEncoder(&output)
				for _, config := range []object{configRaw, configEphemeral, configAttached} {
					if err := writer.Encode(config); err != nil {
						return nil, err
					}
				}
				return []byte(output.String()), nil
			case args[2] == "volumeconfig" && args[3] == temporaryAttachedRawID:
				return json.Marshal(configAttached)
			case args[2] == "volumestatus" && args[3] == temporaryAttachedRawID:
				return json.Marshal(volumeAttached)
			case args[2] == "volumestatus" && args[3] == "STATE":
				return json.Marshal(volumeState)
			case args[2] == "volumestatus" && args[3] == "EPHEMERAL":
				return json.Marshal(volumeEphemeral)
			}
		}
		return delegate(ctx, input, program, args...)
	}
	digest, err := a.observeAttachedPreparation(t.Context(), transport, "fixture", selection, artifact, originalRun, source)
	if err != nil || !retentionDigest.MatchString(digest) || reads != 2 || len(f.writes) != 0 {
		t.Fatalf("prepared disk failed read-only recovery: %v, provider reads: %d, writes: %v, last reads: %v",
			err, reads, f.writes, lastCommands[max(0, len(lastCommands)-6):])
	}
	valueObject(volumeState, "spec")["partitionUUID"] = "12345678-2222-4234-8234-000000000036"
	if digest, err = a.observeAttachedPreparation(t.Context(), transport, "fixture", selection, artifact, originalRun, source); err == nil || digest != "" {
		t.Fatal("readback accepted a replaced STATE partition")
	}
	delete(valueObject(prepared, "data"), "layout")
	if digest, err = a.observeAttachedPreparation(t.Context(), transport, "fixture", selection, artifact, originalRun, source); err == nil || digest != "" {
		t.Fatal("an interrupted original without a layout seal issued a digest")
	}
}
