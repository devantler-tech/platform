package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
)

var errKubescapeReplayReadback = errors.New("the Kubescape recovery does not match the confirmed archive and verifier run")

type kubescapeReplaySource struct {
	Pod, Claim     benchmarkResource
	Backup         rustFSBackupReceipt
	BackupSchedule string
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
		text(assets.Restore.restore, "metadata", "annotations", filesystemReplaySchedule) != source.BackupSchedule ||
		!filesystemReplayRestoreMatches(restore, assets.Restore.restore, ids.Restore, kubescapeReplayOwner, run) ||
		cleanVeleroResult(restore) != nil {
		return zero, errKubescapeReplayReadback
	}
	transfer, err := uniqueFilesystemRestoreTransfer(restore, ids.Pod, ids.Claim, kubescapeRestorePayload(source, assets),
		transfers, errKubescapeReplayReadback)
	if err != nil || !kubescapeReplayWitnessMatches(witness, assets.Witness, ids.Witness, log) ||
		!kubescapeReplayVerifierCompleted(pod, node, ids, assets, verifierManifestImage) {
		return zero, errKubescapeReplayReadback
	}
	return transfer, nil
}

func kubescapeRestorePayload(source kubescapeReplaySource, assets kubescapeReplayAssets) filesystemRestorePayload {
	return filesystemRestorePayload{
		Namespace: kubescapeReplayNamespace, Volume: "data", Location: source.Backup.Location.Name,
		Snapshot: source.Backup.Snapshot, Bytes: source.Backup.Bytes,
		MaxBytes: providerVolumeBytes(text(assets.Restore.claim, "spec", "resources", "requests", "storage")),
	}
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

func kubescapeReplayVerifierCompleted(pod, node object, ids kubescapeReplayIdentity, assets kubescapeReplayAssets, verifierManifestImage string) bool {
	manifestDigest, pinnedManifest := strings.CutPrefix(verifierManifestImage, kubescapeReplayImage)
	indexDigest, pinnedIndex := strings.CutPrefix(assets.verifier, kubescapeReplayImage)
	if !pinnedManifest || !retentionDigest.MatchString(manifestDigest) || !pinnedIndex || !retentionDigest.MatchString(indexDigest) ||
		benchmarkIdentity(pod) != ids.Pod || text(pod, "status", "phase") != "Succeeded" ||
		!filesystemReplayFinishedProcess(pod, "initContainerStatuses", "restore-wait", assets.helper) {
		return false
	}
	// Containerd can report the signed index used to pull the Pod or its
	// verified platform manifest. Either identity must match exactly.
	if !filesystemReplayFinishedProcess(pod, "containerStatuses", "verify", assets.verifier) &&
		!filesystemReplayFinishedProcess(pod, "containerStatuses", "verify", verifierManifestImage) {
		return false
	}
	return kubescapeReplayPodMatches(pod, node, ids.Pod, ids.Restore, assets)
}

func kubescapeReplayPodMatches(pod, node object, id, restore benchmarkResource, assets kubescapeReplayAssets) bool {
	if !recoveredNativeObject(pod, "v1", "Pod", id.Namespace) || benchmarkIdentity(pod) != id ||
		text(pod, "spec", "serviceAccountName") != "default" ||
		text(node, "status", "nodeInfo", "architecture") != "amd64" || text(node, "status", "nodeInfo", "operatingSystem") != "linux" {
		return false
	}
	desired := assets.verifierPod(id.Name, restore)
	hostname := text(pod, "spec", "nodeName")
	expected, err := copyPodDesiredTopology(pod, desired, node, hostname)
	return err == nil && hostname != "" &&
		reflect.DeepEqual(value(pod, "spec", "nodeSelector"), value(desired, "spec", "nodeSelector")) &&
		matchStorageCopyVolumePodShape(pod, expected, id.Namespace, kubescapeReplayOwner)
}
