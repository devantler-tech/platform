package main

import (
	"context"
	"net/http"
	"strings"
)

const observePreparedAttachedV2Capacity = "observe-prepared-attached-v2-capacity"

func authorizePreparedAttachedObservation(getenv func(string) string) (string, string, error) {
	selection := getenv("LONGHORN_V2_NODE")
	confirmation := getenv("LONGHORN_V2_CONFIRM")
	fields := strings.Split(confirmation, ":")
	if getenv("LONGHORN_V2_OPERATION") != observePreparedAttachedV2Capacity ||
		getenv("LONGHORN_V2_DATABASE") != "" || getenv("GITHUB_ACTOR") != "devantler" || attachedTemporaryPoolRole(selection) != "v1" ||
		len(fields) != 4 || fields[0] != observePreparedAttachedV2Capacity || fields[1] != selection ||
		!validBenchmarkOwner(fields[2], fields[3]) || fields[2] == getenv("GITHUB_RUN_ID") {
		return "", "", errAttachedCapacityPreparation
	}
	if err := authorizeWorkflow(getenv, confirmation); err != nil {
		return "", "", err
	}
	return fields[2], fields[3], nil
}

func verifyAttachedPreparationRun(ctx context.Context, c client, owner attachedPreparation) error {
	run, err := readFinishedMigrationRunAttempt(ctx, c, owner.Run, owner.Source, true)
	if err != nil || run.Path != ".github/workflows/prepare-longhorn-v2-node.yaml" {
		return errAttachedCapacityPreparation
	}
	switch run.Conclusion {
	case "success":
		return nil
	case "failure", "cancelled", "timed_out":
		// An interrupted write needs the original pre-write layout seal.
		if owner.Layout != "" {
			return nil
		}
	}
	return errAttachedCapacityPreparation
}

func (c client) readAttachedPreparation(ctx context.Context, selection string) (attachedPreparation, error) {
	cm, err := c.get(ctx, "configmap", "longhorn-system", attachedPreparationIntentName(selection), false)
	if err != nil {
		return attachedPreparation{}, errAttachedCapacityPreparation
	}
	return decodeAttachedPreparation(cm, selection)
}

// Reconstruct the ordinary preparation digest from live reads after a lost
// response. Registration independently requalifies the same immutable intent
// and the prepared disk before it can register anything.
func (a temporaryV2Activation) observeAttachedPreparation(ctx context.Context, transport http.RoundTripper,
	token, selection, artifact, run, source string) (string, error) {
	if !validBenchmarkOwner(a.owner, a.source) || run == a.owner || sourceCurrent(ctx, a.c.run, a.source) != nil {
		return "", errAttachedCapacityPreparation
	}
	release, err := a.c.confirmAttachedV2Release(ctx, artifact)
	if err != nil {
		return "", errAttachedCapacityPreparation
	}
	owner, err := a.c.readAttachedPreparation(ctx, selection)
	if err != nil || owner.Run != run || owner.Source != source || owner.Layout == "" ||
		verifyAttachedPreparationRun(ctx, a.c, owner) != nil {
		return "", errAttachedCapacityPreparation
	}
	var receipt string
	for pass := range 2 {
		storage, err := a.observeRecoveryStorage(ctx, nil)
		binding, found := storage.Targets[selection]
		if err != nil || !found {
			return "", errAttachedCapacityPreparation
		}
		media, err := a.observePreparedAttachedMedia(ctx, transport, token, binding, owner)
		if err != nil || media.Activation != storage.Activation.UID {
			return "", errAttachedCapacityPreparation
		}
		digest, err := preparedAttachedVolumeDigest(media.Observation, owner.Intent, media.Volume)
		if err != nil || (pass != 0 && digest != receipt) {
			return "", errAttachedCapacityPreparation
		}
		receipt = digest
	}
	currentOwner, err := a.c.readAttachedPreparation(ctx, selection)
	if err != nil || currentOwner != owner || sourceCurrent(ctx, a.c.run, a.source) != nil {
		return "", errAttachedCapacityPreparation
	}
	currentRelease, err := a.c.confirmAttachedV2Release(ctx, artifact)
	if err != nil || currentRelease != release {
		return "", errAttachedCapacityPreparation
	}
	return receipt, nil
}
