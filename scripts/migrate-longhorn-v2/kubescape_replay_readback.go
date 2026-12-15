package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
)

var errKubescapeReplayReadback = errors.New("Kubescape recovery does not match the confirmed archive and verifier run")

type kubescapeReplaySource struct {
	Pod, Claim benchmarkResource
	Backup     rustFSBackupReceipt
}

type kubescapeReplayIdentity struct {
	Restore, Pod, Claim, Witness benchmarkResource
}

// qualifyKubescapeReplayReadback binds the native transfer's snapshot and
// scratch identities to a successful verification of the immutable witness.
// The protected caller separately proves the scratch PV and V2 backend and
// resolves the verifier's platform manifest from its signed release.
func qualifyKubescapeReplayReadback(run string, source kubescapeReplaySource, ids kubescapeReplayIdentity,
	assets kubescapeReplayAssets, verifierManifestImage string, restore, pod, node, witness object,
	transfers []object, log []byte,
) (benchmarkResource, error) {
	var zero benchmarkResource
	ns := kubescapeReplayPrefix + run
	if !validCanonicalRunID(run) || !stageResourceMatches(source.Claim, kubescapeServingClaim, kubescapeReplayNamespace) ||
		!stageResourceMatches(source.Pod, source.Pod.Name, kubescapeReplayNamespace) ||
		!kubescapeArchivedPodName.MatchString(source.Pod.Name) ||
		!stageResourceMatches(ids.Restore, ns, "velero") || !stageResourceMatches(ids.Pod, source.Pod.Name, ns) ||
		!stageResourceMatches(ids.Claim, kubescapeReplayClaim, ns) || !stageResourceMatches(ids.Witness, ns+"-witness", ns) ||
		ids.Pod.UID == source.Pod.UID || ids.Claim.UID == source.Claim.UID || !source.Backup.valid() ||
		text(assets.Restore.restore, "spec", "backupName") != source.Backup.Parent.Name ||
		!filesystemReplayRestoreMatches(restore, assets.Restore.restore, ids.Restore, kubescapeReplayOwner, run) ||
		cleanVeleroResult(restore) != nil {
		return zero, errKubescapeReplayReadback
	}
	scratchBytes := providerVolumeBytes(text(assets.Restore.claim, "spec", "resources", "requests", "storage"))
	transfer := filesystemReplayTransfer(restore, ids.Pod, ids.Claim, filesystemRestorePayload{
		Namespace: kubescapeReplayNamespace, Volume: "data", Location: source.Backup.Location.Name,
		Snapshot: source.Backup.Snapshot, Bytes: source.Backup.Bytes, MaxBytes: scratchBytes,
	}, transfers)
	if transfer == zero || !kubescapeReplayWitnessMatches(witness, assets.Witness, ids.Witness, log) ||
		!kubescapeReplayVerifierCompleted(pod, node, ids, assets, verifierManifestImage, run, source.Backup.Parent.Name) {
		return zero, errKubescapeReplayReadback
	}
	return transfer, nil
}

func kubescapeReplayWitnessMatches(witness, desired object, id benchmarkResource, log []byte) bool {
	if !recoveredNativeObject(witness, "v1", "ConfigMap", id.Namespace) || benchmarkIdentity(witness) != id ||
		value(witness, "immutable") != true || value(witness, "binaryData") != nil ||
		!reflect.DeepEqual(value(witness, "data"), value(desired, "data")) ||
		!reflect.DeepEqual(value(witness, "metadata", "labels"), value(desired, "metadata", "labels")) ||
		value(witness, "metadata", "ownerReferences") != nil {
		return false
	}
	var records []kubescapeReplaySample
	if json.Unmarshal([]byte(text(desired, "data", "samples.json")), &records) != nil || len(records) == 0 || len(records) > 8 {
		return false
	}
	want := fmt.Sprintf("KUBESCAPE_ARCHIVE=VERIFIED metadata=INTEGRAL manifests=%d writesToArchive=0\n", len(records))
	return string(log) == want
}

func kubescapeReplayVerifierCompleted(pod, node object, ids kubescapeReplayIdentity, assets kubescapeReplayAssets, verifierManifestImage, run, backup string) bool {
	manifestDigest, pinnedManifest := strings.CutPrefix(verifierManifestImage, kubescapeReplayImage)
	indexDigest, pinnedIndex := strings.CutPrefix(assets.verifier, kubescapeReplayImage)
	if !pinnedManifest || !retentionDigest.MatchString(manifestDigest) || !pinnedIndex || !retentionDigest.MatchString(indexDigest) ||
		benchmarkIdentity(pod) != ids.Pod || text(pod, "status", "phase") != "Succeeded" ||
		text(pod, "spec", "serviceAccountName") != "default" ||
		text(node, "status", "nodeInfo", "architecture") != "amd64" || text(node, "status", "nodeInfo", "operatingSystem") != "linux" ||
		!filesystemReplayFinishedProcess(pod, "initContainerStatuses", "restore-wait", assets.helper) {
		return false
	}
	// Containerd can report the signed index used to pull the Pod or its
	// verified platform manifest. Either identity must match exactly.
	if !filesystemReplayFinishedProcess(pod, "containerStatuses", "verify", assets.verifier) &&
		!filesystemReplayFinishedProcess(pod, "containerStatuses", "verify", verifierManifestImage) {
		return false
	}
	spec := kubescapeReplayPodSpec(assets.helper, assets.verifier, ids.Witness.Name)
	value(spec, "initContainers").([]any)[0].(object)["args"] = []any{ids.Restore.UID}
	desired := object{"apiVersion": "v1", "kind": "Pod",
		"metadata": object{"name": ids.Pod.Name, "namespace": ids.Pod.Namespace, "labels": object{
			kubescapeReplayOwner: run, "velero.io/exclude-from-backup": "true",
			"velero.io/backup-name": backup, "velero.io/restore-name": ids.Restore.Name,
		}},
		"spec": spec}
	hostname := text(pod, "spec", "nodeName")
	expected, err := copyPodDesiredTopology(pod, desired, node, hostname)
	return err == nil && hostname != "" &&
		reflect.DeepEqual(value(pod, "spec", "nodeSelector"), value(desired, "spec", "nodeSelector")) &&
		matchStorageCopyVolumePodShape(pod, expected, ids.Pod.Namespace, kubescapeReplayOwner)
}
