package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"time"

	"sigs.k8s.io/yaml"
)

const (
	observeLaneStoreOperation = "observe-lane-store-v2"
	backupLaneStoreOperation  = "backup-lane-store-v1"
	laneStoreBackupPolicy     = "velero-daily-volume-policies"
	laneStoreBackupOwner      = "storage.platform.devantler.tech/lane-store-backup"
)

func authorizeLaneStoreBackup(getenv func(string) string, operation string) (string, error) {
	raw := getenv("LONGHORN_V2_CONFIRM")
	if getenv("LONGHORN_V2_NODE") != "" || getenv("LONGHORN_V2_DATABASE") != "" ||
		getenv("LONGHORN_V2_OPERATION") != operation {
		return "", errLaneStoreBackup
	}
	switch operation {
	case observeLaneStoreOperation:
		return "", authorizeWorkflow(getenv, operation)
	case backupLaneStoreOperation:
		digest, ok := strings.CutPrefix(raw, operation+":")
		if !ok || !retentionDigest.MatchString(digest) {
			return "", errLaneStoreBackup
		}
		return digest, authorizeWorkflow(getenv, raw)
	default:
		return "", errLaneStoreBackup
	}
}

func dispatchLaneStoreBackup(ctx context.Context, c client, operation string) error {
	digest, err := authorizeLaneStoreBackup(os.Getenv, operation)
	if err != nil {
		return err
	}
	source := os.Getenv("GITHUB_SHA")
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return err
	}
	if operation == observeLaneStoreOperation {
		_, confirmation, err := observeLaneStore(ctx, c)
		if err != nil || sourceCurrent(ctx, c.run, source) != nil {
			return errors.Join(err, errLaneStoreBackup)
		}
		fmt.Printf("LANE_STORE_SOURCE=VERIFIED retainedV1=true writes=0 confirmation=%s\n", confirmation)
		return nil
	}
	if err := runLaneStoreBackup(ctx, c, os.Getenv("GITHUB_RUN_ID"), source, digest); err != nil {
		return err
	}
	fmt.Println("LANE_STORE_BACKUP=VERIFIED copies=1 uploader=KOPIA source=UNCHANGED restore=PENDING")
	return nil
}

func laneStoreBackupAsset(run, source, digest string) object {
	return object{"apiVersion": "velero.io/v1", "kind": "Backup",
		"metadata": object{"name": "lane-store-v1-" + run, "namespace": "velero",
			"labels": object{laneStoreBackupOwner: run}, "annotations": object{laneStoreBackupOwner: source + ":" + digest}},
		"spec": object{
			"includedNamespaces": []any{laneStoreNamespace}, "includedResources": []any{"pods", "persistentvolumeclaims"},
			"labelSelector":           object{"matchLabels": object{"app.kubernetes.io/name": laneStoreName}},
			"includeClusterResources": false, "resourcePolicy": object{"kind": "ConfigMap", "name": laneStoreBackupPolicy},
			"storageLocation": "default", "snapshotVolumes": false, "snapshotMoveData": false, "defaultVolumesToFsBackup": true,
			"ttl": "168h0m0s", "itemOperationTimeout": "20m0s",
		}}
}

func laneStoreBackupMatches(current, wanted object) bool {
	if !seedVeleroIdentity(current) || text(current, "kind") != "Backup" || text(current, "apiVersion") != "velero.io/v1" ||
		text(current, "metadata", "name") != text(wanted, "metadata", "name") ||
		text(current, "metadata", "labels", laneStoreBackupOwner) != text(wanted, "metadata", "labels", laneStoreBackupOwner) ||
		text(current, "metadata", "annotations", laneStoreBackupOwner) != text(wanted, "metadata", "annotations", laneStoreBackupOwner) {
		return false
	}
	for field, expected := range valueObject(wanted, "spec") {
		if !reflect.DeepEqual(value(current, "spec", field), expected) {
			return false
		}
	}
	for _, field := range []string{"hooks", "orLabelSelectors", "orderedResources", "volumeSnapshotLocations", "datamover"} {
		if value(current, "spec", field) != nil {
			return false
		}
	}
	return true
}

func readLaneStoreBackupPolicy(ctx context.Context, c client) (object, error) {
	policy, err := c.get(ctx, "configmap", "velero", laneStoreBackupPolicy, false)
	if err != nil || !recoveredNativeObject(policy, "v1", "ConfigMap", "velero") {
		return nil, errors.Join(err, errLaneStoreBackup)
	}
	if !laneStoreBackupPolicyAllowsFilesystem(text(policy, "data", "policy.yaml")) {
		return nil, errLaneStoreBackup
	}
	return policy, nil
}

func laneStoreBackupPolicyAllowsFilesystem(raw string) bool {
	var native object
	if len(raw) == 0 || len(raw) > 8<<10 || yaml.UnmarshalStrict([]byte(raw), &native) != nil || text(native, "version") != "v1" || len(native) != 2 {
		return false
	}
	rules, _ := value(native, "volumePolicies").([]any)
	emptyDirSkipped := false
	for _, rawRule := range rules {
		rule, _ := rawRule.(object)
		conditions := valueObject(rule, "conditions")
		switch text(rule, "action", "type") {
		case "fs-backup":
			// A prior blanket rule could copy scratch data before the
			// explicit skip rule. Only the reviewed PVC rule is needed.
			if !reflect.DeepEqual(conditions, object{"storageClass": []any{"longhorn"}}) {
				return false
			}
		case "skip":
			emptyDirSkipped = emptyDirSkipped || reflect.DeepEqual(conditions, object{"volumeTypes": []any{"emptyDir"}})
		default:
			return false
		}
	}
	return emptyDirSkipped
}

func existingLaneStoreBackupInput(ctx context.Context, c client) (object, error) {
	policy, err := readLaneStoreBackupPolicy(ctx, c)
	if err != nil {
		return nil, err
	}
	location, err := c.get(ctx, "backupstoragelocations.velero.io", "velero", "default", false)
	if err != nil || !seedVeleroIdentity(location) || text(location, "status", "phase") != "Available" ||
		text(location, "spec", "accessMode") != "ReadWrite" {
		return nil, errors.Join(err, errLaneStoreBackup)
	}
	backups, err := c.list(ctx, "backups.velero.io", "velero")
	if err != nil {
		return nil, err
	}
	for _, backup := range backups {
		switch text(backup, "status", "phase") {
		case "Completed", "Failed", "FailedValidation", "PartiallyFailed":
		default:
			return nil, errLaneStoreBackup
		}
	}
	return policy, nil
}

func runLaneStoreBackup(ctx context.Context, c client, run, source, confirmation string) error {
	if c.context != "admin@prod" || !validBenchmarkOwner(run, source) || !retentionDigest.MatchString(confirmation) {
		return errLaneStoreBackup
	}
	ctx, cancel := context.WithTimeout(ctx, 32*time.Minute)
	defer cancel()
	current, digest, err := observeLaneStore(ctx, c)
	if err != nil || digest != confirmation {
		return errors.Join(err, errLaneStoreBackup)
	}
	policy, err := existingLaneStoreBackupInput(ctx, c)
	if err != nil {
		return err
	}
	wanted := laneStoreBackupAsset(run, source, digest)
	name := text(wanted, "metadata", "name")
	existing, err := c.get(ctx, "backups.velero.io", "velero", name, true)
	if err != nil || existing != nil {
		return errors.Join(err, errLaneStoreBackup)
	}
	if observed, err := readLaneStoreSource(ctx, c); err != nil || observed != current {
		return errors.Join(err, errLaneStoreBackup)
	}
	backup, err := c.create(ctx, source, wanted)
	if err != nil || !laneStoreBackupMatches(backup, wanted) {
		return errors.Join(err, errLaneStoreBackup)
	}
	if err := waitLaneStoreBackup(ctx, c, wanted, benchmarkIdentity(backup), current); err != nil {
		return err
	}
	bound, err := readLaneStoreBackupPolicy(ctx, c)
	if err != nil || benchmarkIdentity(bound) != benchmarkIdentity(policy) ||
		text(bound, "metadata", "resourceVersion") != text(policy, "metadata", "resourceVersion") {
		return errors.Join(err, errLaneStoreBackup)
	}
	after, observed, err := observeLaneStore(ctx, c)
	if err != nil || after != current || observed != digest {
		return errors.Join(err, errLaneStoreBackup)
	}
	return sourceCurrent(ctx, c.run, source)
}

func waitLaneStoreBackup(ctx context.Context, c client, wanted object, identity benchmarkResource, current laneStoreSource) error {
	return waitReadyWithin(ctx, 25*time.Minute, func(ctx context.Context) error {
		backup, err := c.get(ctx, "backups.velero.io", "velero", identity.Name, false)
		if err != nil || benchmarkIdentity(backup) != identity || !laneStoreBackupMatches(backup, wanted) {
			return errors.Join(errReadinessTerminal, errLaneStoreBackup)
		}
		switch text(backup, "status", "phase") {
		case "Failed", "FailedValidation", "PartiallyFailed", "Deleting":
			return errors.Join(errReadinessTerminal, errLaneStoreBackup)
		case "Completed":
		default:
			return errLaneStoreBackup
		}
		transfers, err := c.list(ctx, "podvolumebackups.velero.io", "velero")
		if err != nil {
			return err
		}
		claim := object{"metadata": object{"name": current.Claim.Name, "uid": current.Claim.UID, "namespace": current.Claim.Namespace}}
		pod := object{"metadata": object{"name": current.Pod.Name, "uid": current.Pod.UID, "namespace": current.Pod.Namespace}}
		if _, err := laneStoreCompletedSnapshot(backup, claim, pod, transfers); err != nil {
			return errors.Join(errReadinessTerminal, err)
		}
		return nil
	})
}
