package main

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/devantler-tech/platform/internal/longhorninventory"
	"sigs.k8s.io/yaml"
)

func TestAttachedPreparationConfigTargetsOnlyTheAcquiredDevice(t *testing.T) {
	const id = 121
	selector, err := attachedDiskSelector(id)
	if err != nil {
		t.Fatal(err)
	}
	var doc object
	if err := yaml.UnmarshalStrict([]byte(attachedEncryptedVolumePatch(selector)), &doc); err != nil ||
		text(doc, "apiVersion") != "v1alpha1" || text(doc, "kind") != "RawVolumeConfig" || text(doc, "name") != attachedRawConfigName ||
		text(doc, "provisioning", "diskSelector", "match") != selector || text(doc, "provisioning", "minSize") != "56GiB" {
		t.Fatalf("the patch did not preserve the exact single-volume selection: %v", err)
	}
	keys, _ := value(doc, "encryption", "keys").([]any)
	if text(doc, "encryption", "provider") != "luks2" || len(keys) != 1 ||
		!recoveryJSONEqual(keys[0], object{"nodeID": object{}, "slot": float64(0), "lockToState": true}) {
		t.Fatal("the patch did not bind encryption to the existing node and STATE")
	}
	if !strings.Contains(selector, "!system_disk") || !strings.Contains(selector, providerDeviceLink+"121") ||
		!strings.Contains(selector, "disk.size == 57u * GiB") {
		t.Fatal("the selector lost the device or boot-disk boundary")
	}
	if _, err := attachedDiskSelector(0); err == nil {
		t.Fatal("a missing provider ID generated a patch")
	}
}

func TestAttachedPreparationRequiresTheExactBlankObservation(t *testing.T) {
	source, digest := strings.Repeat("a", 40), strings.Repeat("b", 64)
	env := map[string]string{
		"GITHUB_ACTIONS": "true", "GITHUB_EVENT_NAME": "workflow_dispatch", "GITHUB_REF": "refs/heads/main",
		"GITHUB_REPOSITORY": "devantler-tech/platform", "GITHUB_RUN_ATTEMPT": "1", "RUNNER_ENVIRONMENT": "github-hosted",
		"GITHUB_WORKFLOW_REF": "devantler-tech/platform/.github/workflows/prepare-longhorn-v2-node.yaml@refs/heads/main",
		"GITHUB_SHA":          strings.Repeat("c", 40), "GITHUB_RUN_ID": "500", "GITHUB_ACTOR": "devantler",
		"LONGHORN_V2_OPERATION": prepareAttachedV2Capacity, "LONGHORN_V2_NODE": "temporary-v1-1",
		"LONGHORN_V2_CONFIRM": "prepare-attached-v2-capacity:temporary-v1-1:123:" + source + ":" + digest,
	}
	getenv := func(k string) string { return env[k] }
	plan, observed, err := authorizeAttachedCapacityPreparation(getenv)
	if err != nil || plan.Run != "123" || plan.Source != source || plan.SizeGB != 57 || observed != digest {
		t.Fatalf("the exact preparation request did not qualify: %v", err)
	}
	env["LONGHORN_V2_CONFIRM"] = "prepare-attached-v2-capacity:temporary-v1-1:500:" + source + ":" + digest
	if _, _, err := authorizeAttachedCapacityPreparation(getenv); err == nil {
		t.Fatal("preparation claimed its own run as acquisition evidence")
	}
}

func TestPreparedAttachedVolumeRejectsAnotherDiskOrEncryptionPolicy(t *testing.T) {
	observation := attachedRawDiskObservation{
		AttachedDiskReport: longhorninventory.AttachedDiskReport{SizeBytes: 57 * recoveryGiB},
		DevicePath:         "/dev/sdc",
	}
	for _, fault := range []string{"", "different provider disk", "different child", "unencrypted", "unlocked", "wrong key", "wrong size"} {
		t.Run(fault, func(t *testing.T) {
			spec := object{
				"phase": "ready", "type": "partition", "parentLocation": "/dev/sdc", "location": "/dev/sdc1",
				"mountLocation": "/dev/dm-3", "encryptionProvider": "luks2", "encryptionLockedToState": true,
				"configuredEncryptionKeys": []any{"nodeID"}, "partitionUUID": "cb077216-6a43-4af6-b9cd-909bce2446d9",
				"size": float64(56 * recoveryGiB),
			}
			volume := object{"metadata": object{"id": temporaryAttachedRawID, "type": "VolumeStatuses.block.talos.dev",
				"namespace": "runtime", "phase": "running"}, "spec": spec}
			switch fault {
			case "different provider disk":
				spec["parentLocation"] = "/dev/sdb"
			case "different child":
				spec["location"] = "/dev/sdca1"
			case "unencrypted":
				spec["encryptionProvider"] = ""
			case "unlocked":
				spec["encryptionLockedToState"] = false
			case "wrong key":
				spec["configuredEncryptionKeys"] = []any{"static"}
			case "wrong size":
				spec["size"] = float64(55 * recoveryGiB)
			}
			if matchesPreparedAttachedVolume(volume, observation) != (fault == "") {
				t.Fatal("Talos partition proof did not distinguish the exact encrypted device")
			}
		})
	}
}

func TestAttachedVolumeConfigReadbackRejectsSystemDiskOrExpandedScope(t *testing.T) {
	selector, err := attachedDiskSelector(121)
	if err != nil {
		t.Fatal(err)
	}
	partition := object{"grow": false, "minSize": float64(56 * recoveryGiB)}
	diskSelector := object{"match": selector}
	key := object{"type": "nodeID", "slot": float64(0), "lockToState": true}
	config := object{
		"metadata": object{"id": temporaryAttachedRawID, "type": "VolumeConfigs.block.talos.dev",
			"namespace": "runtime", "phase": "running"},
		"spec": object{"type": "partition", "provisioning": object{"diskSelector": diskSelector, "partitionSpec": partition},
			"encryption": object{"provider": "luks2", "keys": []any{key}}},
	}
	if !matchesAttachedVolumeConfig(config, selector) {
		t.Fatal("the exact Talos volume declaration was refused")
	}
	diskSelector["match"] = "system_disk"
	if matchesAttachedVolumeConfig(config, selector) {
		t.Fatal("a declaration targeting the boot disk was accepted")
	}
	diskSelector["match"] = declaredAttachedDiskSelector
	if !matchesAttachedVolumeConfig(config, selector) {
		t.Fatal("the declaration from ksail.prod.yaml was refused")
	}
	partition["minSize"] = float64(55 * recoveryGiB)
	if matchesAttachedVolumeConfig(config, selector) {
		t.Fatal("a declared partition of another size was accepted")
	}
	partition["minSize"] = float64(56 * recoveryGiB)
	diskSelector["match"] = selector
	partition["grow"] = true
	if matchesAttachedVolumeConfig(config, selector) {
		t.Fatal("an expanding partition declaration was accepted")
	}
	partition["grow"] = false
	key["lockToState"] = false
	if matchesAttachedVolumeConfig(config, selector) {
		t.Fatal("a declaration detached from the STATE salt was accepted")
	}
}

func TestPreparedAttachedDigestChangesWithThePartitionIdentity(t *testing.T) {
	const uid = "8f83a4ea-349f-4968-8da8-ff1a333d4267"
	observation := attachedRawDiskObservation{
		AttachedDiskReport: longhorninventory.AttachedDiskReport{SizeBytes: 57 * recoveryGiB, Digest: strings.Repeat("a", 64)},
		DevicePath:         "/dev/sdc",
		Plan:               attachedRawDiskPlan{VolumeID: 121, Temporary: &temporaryV2Binding{NodeUID: uid, ProviderID: "hcloud://32", BootID: uid}},
	}
	spec := object{
		"phase": "ready", "type": "partition", "parentLocation": "/dev/sdc", "location": "/dev/sdc1",
		"mountLocation": "/dev/dm-3", "encryptionProvider": "luks2", "encryptionLockedToState": true,
		"configuredEncryptionKeys": []any{"nodeID"}, "partitionUUID": uid, "size": float64(56 * recoveryGiB),
	}
	volume := object{"metadata": object{"id": temporaryAttachedRawID, "type": "VolumeStatuses.block.talos.dev",
		"namespace": "runtime", "phase": "running"}, "spec": spec}
	intent := benchmarkResource{Name: "prepared", Namespace: "longhorn-system", UID: uid}
	before, err := preparedAttachedVolumeDigest(observation, intent, volume)
	if err != nil || !retentionDigest.MatchString(before) {
		t.Fatalf("the verified encrypted partition did not produce a digest: %v", err)
	}
	spec["partitionUUID"] = "cb077216-6a43-4af6-b9cd-909bce2446d9"
	after, err := preparedAttachedVolumeDigest(observation, intent, volume)
	if err != nil || before == after {
		t.Fatal("the preparation digest did not distinguish a replaced partition")
	}
}

func TestAttachedPreparationPreservesExistingTalosVolumeSpecs(t *testing.T) {
	volume := func(revision, provider string) object {
		return object{"metadata": object{"version": revision}, "spec": object{"encryption": object{"provider": provider}}}
	}
	before := map[string]object{"EPHEMERAL": volume("1", "luks2"), "r-longhorn": volume("1", "luks2")}
	after := map[string]object{"EPHEMERAL": volume("2", "luks2"), "r-longhorn": volume("2", "luks2")}
	if !sameAttachedPreparationVolumeConfigs(before, after) {
		t.Fatal("a version change with the same rendered layout was refused")
	}
	after["EPHEMERAL"] = volume("2", "")
	if sameAttachedPreparationVolumeConfigs(before, after) {
		t.Fatal("preparation accepted a changed system volume encryption policy")
	}
	delete(after, "EPHEMERAL")
	after["u-other"] = volume("2", "luks2")
	if sameAttachedPreparationVolumeConfigs(before, after) {
		t.Fatal("preparation accepted a replaced system volume declaration")
	}
}

func TestAttachedPreparationReceiptBindsBothProtectedRuns(t *testing.T) {
	const uid, selection = "8f83a4ea-349f-4968-8da8-ff1a333d4267", "temporary-v1-1"
	data := object{"run": "124", "source": strings.Repeat("a", 40), "artifact": "sha256:" + strings.Repeat("b", 64),
		"observation": strings.Repeat("c", 64), "acquisitionUID": uid, "acquisitionRun": "123", "acquisitionSource": strings.Repeat("d", 40),
		"nodeUID": uid, "bootID": uid, "volume": "121", "device": "/dev/sdc", "selection": selection}
	receipt := object{"apiVersion": "v1", "kind": "ConfigMap", "immutable": true,
		"metadata": object{"name": attachedPreparationIntentName(selection), "namespace": "longhorn-system", "uid": uid, "resourceVersion": "4"},
		"data":     data}
	proof, err := decodeAttachedPreparation(receipt, selection)
	if err != nil || proof.Run != "124" || proof.AcquisitionRun != "123" ||
		proof.AcquisitionSource != data["acquisitionSource"] || proof.Intent.UID != uid ||
		proof.VolumeID != 121 || proof.DevicePath != "/dev/sdc" {
		t.Fatal("the preparation did not retain both owners and the exact device")
	}
	for key, wrong := range map[string]string{
		"selection": "temporary-v1-2", "acquisitionRun": "124", "acquisitionSource": "", "acquisitionUID": "unknown",
		"artifact": strings.Repeat("b", 64), "observation": "", "volume": "0121", "device": "/dev/sdc/../sdb",
	} {
		t.Run(key, func(t *testing.T) {
			changed := maps.Clone(data)
			changed[key] = wrong
			testReceipt := maps.Clone(receipt)
			testReceipt["data"] = changed
			if _, err := decodeAttachedPreparation(testReceipt, selection); err == nil {
				t.Fatal("an altered preparation receipt qualified")
			}
		})
	}
	receipt["immutable"] = false
	if _, err := decodeAttachedPreparation(receipt, selection); err == nil {
		t.Fatal("a mutable preparation receipt qualified")
	}
}

func TestAttachedPreparationNamesTheRefusedCheckWithoutWriting(t *testing.T) {
	source := strings.Repeat("a", 40)
	var commands []string
	activation := temporaryV2Activation{
		c: client{context: "admin@prod", run: func(_ context.Context, input []byte, program string, args ...string) ([]byte, error) {
			commands = append(commands, program+" "+strings.Join(args, " "))
			if input != nil || slices.Contains(args, "create") || slices.Contains(args, "patch") {
				t.Fatalf("a refused preparation tried to write: %s %v", program, args)
			}
			return nil, errors.New("private server detail")
		}},
		source: source, owner: "500",
	}
	receipt, err := activation.prepareAttachedCapacity(t.Context(), nil, "fixture", "temporary-v1-1",
		"sha256:"+strings.Repeat("b", 64), strings.Repeat("c", 64), attachedRawDiskPlan{Run: "123", Source: source, SizeGB: attachedCapacityGB})
	if receipt != "" || !errors.Is(err, errAttachedCapacityPreparation) || !strings.HasSuffix(err.Error(), ": phase=disk-observation") {
		t.Fatalf("the refusal did not name its check: receipt=%q error=%v", receipt, err)
	}
	if len(commands) == 0 || strings.Contains(err.Error(), "private server detail") {
		t.Fatalf("the refusal read nothing or exposed a command's output: %v", err)
	}
}

func TestVolumeConfigurationRefusalNamesItsReason(t *testing.T) {
	entry := func(id, phase string) string {
		return `{"metadata":{"id":"` + id + `","namespace":"runtime","type":"VolumeConfigs.block.talos.dev","phase":"` + phase + `"}}`
	}
	many := strings.Builder{}
	for i := range 129 {
		many.WriteString(entry("system-"+strconv.Itoa(i), "running"))
	}
	for reason, payload := range map[string]string{
		"volume configuration unreadable":       "",
		"volume configuration too large":        strings.Repeat(" ", 512<<10+1),
		"too many volume configurations":        many.String(),
		"malformed volume configuration":        entry("EPHEMERAL", "tearingDown"),
		"unexpected extra volume configuration": entry("u-private-name", "running"),
	} {
		t.Run(reason, func(t *testing.T) {
			probe := temporaryPreparation{preparation: preparation{c: client{run: func(context.Context, []byte, string, ...string) ([]byte, error) {
				if payload == "" {
					return nil, errors.New("private server detail")
				}
				return []byte(payload), nil
			}}}}
			configs, err := probe.readRetainedVolumeConfigs(t.Context(), "10.0.0.1")
			if configs != nil || !errors.Is(err, errInventory) || !strings.HasSuffix(err.Error(), ": "+reason) || strings.Contains(err.Error(), "private") {
				t.Fatalf("the refusal did not name only its reason: %v", err)
			}
		})
	}
}
