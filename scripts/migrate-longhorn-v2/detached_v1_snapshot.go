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

const detachedV1SnapshotOperation = "observe-detached-v1-snapshot"

var errDetachedV1Snapshot = errors.New("the exact historical V1 snapshot is unverified")
var errDetachedV1SnapshotDeleting = errors.New("the selected V1 snapshot is pending deletion")

func authorizeDetachedV1Snapshot(getenv func(string) string) (string, string, error) {
	raw := getenv("LONGHORN_V2_CONFIRM")
	fields := strings.Split(raw, ":")
	if len(fields) != 3 || fields[0] != detachedV1SnapshotOperation ||
		getenv("LONGHORN_V2_OPERATION") != detachedV1SnapshotOperation ||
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
}

func bindDetachedV1Snapshot(source detachedV1SourceObjects, engines []object, snapshot object, name string) (detachedV1Snapshot, error) {
	var zero detachedV1Snapshot
	original, err := bindDetachedV1Source(source.pv, source.claim, source.volume, source.tickets, source.pods, source.attachments)
	if err != nil {
		return zero, err
	}
	const api, namespace = "longhorn.io/v1beta2", "longhorn-system"
	volumeName := text(source.volume, "metadata", "name")
	if !validDetachedV1SnapshotName(name) || text(snapshot, "metadata", "name") != name ||
		text(snapshot, "spec", "volume") != volumeName || !recoveredVolumeOwner(snapshot, source.volume) {
		return zero, errDetachedV1Snapshot
	}
	if value(snapshot, "metadata", "deletionTimestamp") != nil || value(snapshot, "status", "markRemoved") == true {
		return zero, errDetachedV1SnapshotDeleting
	}
	if !recoveredNativeObject(snapshot, api, "Snapshot", namespace) ||
		value(snapshot, "status", "readyToUse") != true || value(snapshot, "status", "userCreated") != true ||
		value(snapshot, "status", "markRemoved") != false || !absentOrEmptyString(value(snapshot, "status", "error")) ||
		text(source.pv, "spec", "volumeMode") != "Filesystem" {
		return zero, errDetachedV1Snapshot
	}
	var engine object
	for _, candidate := range engines {
		if text(candidate, "spec", "volumeName") == volumeName {
			if engine != nil {
				return zero, errDetachedV1Snapshot
			}
			engine = candidate
		}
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
		value(point, "usercreated") != true || value(point, "removed") != false || text(point, "created") != created ||
		text(point, "parent") != text(snapshot, "status", "parent") ||
		timeErr != nil || !restoreSizeKnown || stored != uint64(original.Bytes) ||
		pointSizeErr != nil || strconv.FormatUint(pointBytes, 10) != rawPointBytes ||
		!snapshotSizeKnown || snapshotBytes != pointBytes || !encryptionKnown {
		return zero, errDetachedV1Snapshot
	}
	identity, err := json.Marshal([]any{original.Digest, benchmarkIdentity(engine), benchmarkIdentity(snapshot),
		name, created, text(point, "parent"), pointBytes, text(snapshot, "status", "checksum"), encrypted})
	if err != nil {
		return zero, errDetachedV1Snapshot
	}
	return detachedV1Snapshot{Digest: fmt.Sprintf("%x", sha256.Sum256(identity)), Phase: original.Phase,
		Bytes: original.Bytes, Encrypted: encrypted}, nil
}

func (c client) observeDetachedV1Snapshot(ctx context.Context, source, pvName, snapshotName string) (detachedV1Snapshot, error) {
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
		observations[i], err = bindDetachedV1Snapshot(original, engines, snapshot, snapshotName)
		if err != nil {
			return detachedV1Snapshot{}, err
		}
	}
	if observations[0] != observations[1] {
		return detachedV1Snapshot{}, errDetachedV1Snapshot
	}
	return observations[1], sourceCurrent(ctx, c.run, source)
}
