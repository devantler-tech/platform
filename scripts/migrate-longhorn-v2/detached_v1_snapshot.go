package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	detachedV1SnapshotOperation        = "observe-detached-v1-snapshot"
	detachedV1ReplicaSnapshotOperation = "observe-detached-v1-replica-snapshot"
)

var errDetachedV1Snapshot = errors.New("the exact historical V1 snapshot is unverified")
var errDetachedV1SnapshotDeleting = errors.New("the selected V1 snapshot is pending deletion")

func authorizeDetachedV1Snapshot(getenv func(string) string) (string, string, error) {
	raw := getenv("LONGHORN_V2_CONFIRM")
	fields := strings.Split(raw, ":")
	operation := getenv("LONGHORN_V2_OPERATION")
	if len(fields) != 3 || fields[0] != operation ||
		(operation != detachedV1SnapshotOperation && operation != detachedV1ReplicaSnapshotOperation) ||
		getenv("LONGHORN_V2_NODE") != "" || getenv("LONGHORN_V2_DATABASE") != "" ||
		!validDetachedV1SnapshotName(fields[2]) {
		return "", "", errDetachedV1Snapshot
	}
	claimUID, ok := strings.CutPrefix(fields[1], "pvc-")
	if !ok || !isolationUID.MatchString(claimUID) {
		return "", "", errDetachedV1Snapshot
	}
	if err := authorizeWorkflow(getenv, raw); err != nil {
		return "", "", err
	}
	return fields[1], fields[2], nil
}

func validDetachedV1SnapshotName(name string) bool {
	uid, ok := strings.CutPrefix(name, "snapshot-")
	return ok && isolationUID.MatchString(uid)
}

type detachedV1Snapshot struct {
	Digest, Phase string
	Bytes         int64
	Encrypted     bool
	Replicas      int
	Layers        int
}

func bindDetachedV1Snapshot(source detachedV1SourceObjects, engines []object, snapshot object, name string) (detachedV1Snapshot, error) {
	binding, _, err := bindDetachedV1SnapshotPoint(source, engines, snapshot, name, false)
	return binding, err
}

func bindDetachedV1SnapshotPoint(source detachedV1SourceObjects, engines []object, snapshot object, name string, deleting bool) (detachedV1Snapshot, object, error) {
	var zero detachedV1Snapshot
	original, err := bindDetachedV1Source(source.pv, source.claim, source.volume, source.tickets, source.pods, source.attachments)
	if err != nil {
		return zero, nil, err
	}
	const api, namespace = "longhorn.io/v1beta2", "longhorn-system"
	volumeName := text(source.volume, "metadata", "name")
	if !validDetachedV1SnapshotName(name) || text(snapshot, "metadata", "name") != name ||
		text(snapshot, "spec", "volume") != volumeName || !recoveredVolumeOwner(snapshot, source.volume) {
		return zero, nil, errDetachedV1Snapshot
	}
	deletion := value(snapshot, "metadata", "deletionTimestamp")
	removed, removedKnown := value(snapshot, "status", "markRemoved").(bool)
	if !deleting && (deletion != nil || removed) {
		return zero, nil, errDetachedV1SnapshotDeleting
	}
	if deleting {
		_, parseErr := time.Parse(time.RFC3339Nano, text(snapshot, "metadata", "deletionTimestamp"))
		if parseErr != nil || text(snapshot, "apiVersion") != api || text(snapshot, "kind") != "Snapshot" ||
			text(snapshot, "metadata", "namespace") != namespace ||
			!isolationUID.MatchString(text(snapshot, "metadata", "uid")) || text(snapshot, "metadata", "resourceVersion") == "" {
			return zero, nil, errDetachedV1Snapshot
		}
	} else if !recoveredNativeObject(snapshot, api, "Snapshot", namespace) {
		return zero, nil, errDetachedV1Snapshot
	}
	if !removedKnown ||
		value(snapshot, "status", "readyToUse") != true || value(snapshot, "status", "userCreated") != true ||
		text(source.pv, "spec", "volumeMode") != "Filesystem" {
		return zero, nil, errDetachedV1Snapshot
	}
	var engine object
	for _, candidate := range engines {
		if text(candidate, "spec", "volumeName") == volumeName {
			if engine != nil {
				return zero, nil, errDetachedV1Snapshot
			}
			engine = candidate
		}
	}
	snapshotError := value(snapshot, "status", "error")
	if !absentOrEmptyString(snapshotError) && (!deleting || !detachedV1SnapshotDeletionDelayed(snapshotError, engine)) {
		return zero, nil, errDetachedV1Snapshot
	}
	point := valueObject(engine, "status", "snapshots", name)
	created := text(snapshot, "status", "creationTime")
	_, timeErr := time.Parse(time.RFC3339Nano, created)
	stored, restoreSizeKnown := nativeObservationUint(value(snapshot, "status", "restoreSize"))
	rawPointBytes := text(point, "size")
	pointBytes, pointSizeErr := strconv.ParseUint(rawPointBytes, 10, 64)
	snapshotBytes, snapshotSizeKnown := nativeObservationUint(value(snapshot, "status", "size"))
	encrypted, encryptionKnown := value(source.volume, "spec", "encrypted").(bool)
	if !recoveredNativeObject(engine, api, "Engine", namespace) || !recoveredVolumeOwner(engine, source.volume) ||
		value(engine, "spec", "active") != true || text(engine, "spec", "dataEngine") != "v1" ||
		text(engine, "spec", "desireState") != "stopped" || text(engine, "status", "currentState") != "stopped" ||
		!absentOrEmptyString(value(engine, "status", "snapshotsError")) || text(point, "name") != name ||
		value(point, "usercreated") != true || value(point, "removed") != removed || text(point, "created") != created ||
		text(point, "parent") != text(snapshot, "status", "parent") ||
		timeErr != nil || !restoreSizeKnown || stored != uint64(original.Bytes) ||
		pointSizeErr != nil || strconv.FormatUint(pointBytes, 10) != rawPointBytes ||
		!snapshotSizeKnown || snapshotBytes != pointBytes || !encryptionKnown {
		return zero, nil, errDetachedV1Snapshot
	}
	fields := []any{original.Digest, benchmarkIdentity(engine), benchmarkIdentity(snapshot),
		name, created, text(point, "parent"), pointBytes, text(snapshot, "status", "checksum"), encrypted}
	if deleting {
		fields = append(fields, deletion, removed, snapshotError)
	}
	identity, err := json.Marshal(fields)
	if err != nil {
		return zero, nil, errDetachedV1Snapshot
	}
	return detachedV1Snapshot{Digest: fmt.Sprintf("%x", sha256.Sum256(identity)), Phase: original.Phase,
		Bytes: original.Bytes, Encrypted: encrypted}, engine, nil
}

// Longhorn v1.13.0 reports this deletion delay when CurrentImage is empty on
// a stopped engine. Accept that exact status on the replica metadata path
// after ruling out an engine process or upgrade, while leaving deletion held.
func detachedV1SnapshotDeletionDelayed(report any, engine object) bool {
	image := text(engine, "spec", "image")
	return image != "" &&
		absentOrEmptyString(value(engine, "status", "currentImage")) &&
		absentOrEmptyString(value(engine, "status", "instanceManagerName")) &&
		absentOrEmptyMap(value(engine, "spec", "upgradedReplicaAddressMap")) &&
		falseOrAbsent(value(engine, "status", "started")) &&
		falseOrAbsent(value(engine, "status", "starting")) &&
		report == fmt.Sprintf("snapshot deletion delayed: volume engine %s is upgrading from image  to %s",
			text(engine, "metadata", "name"), image)
}

func (c client) observeDetachedV1Snapshot(ctx context.Context, source, pvName, snapshotName string, deleting bool) (detachedV1Snapshot, error) {
	if c.context != "admin@prod" {
		return detachedV1Snapshot{}, errDetachedV1Snapshot
	}
	var observations [2]detachedV1Snapshot
	for i := range observations {
		if err := sourceCurrent(ctx, c.run, source); err != nil {
			return detachedV1Snapshot{}, err
		}
		original, err := c.readDetachedV1SourceObjects(ctx, pvName)
		if err != nil {
			return detachedV1Snapshot{}, err
		}
		engines, err := c.list(ctx, "engines.longhorn.io", "longhorn-system")
		if err != nil {
			return detachedV1Snapshot{}, err
		}
		snapshot, err := c.get(ctx, "snapshots.longhorn.io", "longhorn-system", snapshotName, false)
		if err != nil {
			return detachedV1Snapshot{}, err
		}
		if deleting {
			observations[i], err = c.readDetachedV1ReplicaSnapshot(ctx, original, engines, snapshot, snapshotName)
		} else {
			observations[i], err = bindDetachedV1Snapshot(original, engines, snapshot, snapshotName)
		}
		if err != nil {
			return detachedV1Snapshot{}, err
		}
	}
	if observations[0] != observations[1] {
		return detachedV1Snapshot{}, errDetachedV1Snapshot
	}
	return observations[1], sourceCurrent(ctx, c.run, source)
}
