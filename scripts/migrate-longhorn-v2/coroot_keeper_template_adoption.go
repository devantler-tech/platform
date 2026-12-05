package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/devantler-tech/platform/internal/strictjson"
)

const (
	observeKeeperTemplateOperation = "observe-coroot-keeper-v2-template"
	adoptKeeperTemplateOperation   = "adopt-coroot-keeper-v2-template"
	keeperTemplateJournal          = "longhorn-v2-coroot-keeper-template"
	keeperTemplateControllerPath   = "/apis/apps/v1/namespaces/" + corootKeeperNamespace + "/statefulsets/" + corootKeeperName
)

type keeperTemplateAdoptionRecord struct {
	Run, Source string
	Before      keeperTemplateWitness
}

func authorizeKeeperTemplate(getenv func(string) string, operation string) (string, error) {
	confirmation := getenv("LONGHORN_V2_CONFIRM")
	if getenv("LONGHORN_V2_OPERATION") != operation || getenv("LONGHORN_V2_NODE") != "" || getenv("LONGHORN_V2_DATABASE") != "" {
		return "", errKeeperTemplateAdoption
	}
	var digest string
	switch operation {
	case observeKeeperTemplateOperation:
		if confirmation != operation {
			return "", errKeeperTemplateAdoption
		}
	case adoptKeeperTemplateOperation:
		parts := strings.Split(confirmation, ":")
		if len(parts) != 2 || parts[0] != operation || !retentionDigest.MatchString(parts[1]) {
			return "", errKeeperTemplateAdoption
		}
		digest = parts[1]
	default:
		return "", errKeeperTemplateAdoption
	}
	return digest, authorizeWorkflow(getenv, confirmation)
}

func runKeeperTemplateAdoption(ctx context.Context, c client, source, run, confirmation string) (string, error) {
	if c.context != "admin@prod" || !validBenchmarkOwner(run, source) {
		return "", errKeeperTemplateAdoption
	}
	activation := temporaryV2Activation{c: c, source: source, owner: run, pools: c.inventoryPools}
	storage, err := activation.observeRecoveryStorage(ctx, nil)
	if err != nil {
		return "", err
	}
	live, controller, err := readKeeperTemplateWitness(ctx, c, source, storage.Disks)
	if err != nil {
		return "", err
	}
	record, checkpoint, err := readKeeperTemplateAdoptionRecord(ctx, c)
	if err != nil {
		return "", err
	}
	if live.Class == "longhorn-v2" {
		if checkpoint != nil && !keeperTemplateAdopted(record.Before, live) {
			return "", errKeeperTemplateAdoption
		}
		return "COROOT_KEEPER_TEMPLATE=VERIFIED class=longhorn-v2 members=3 claims=3 quorum=HEALTHY", nil
	}
	if checkpoint != nil && record.Before != live {
		return "", errKeeperTemplateAdoption
	}
	digest, err := keeperTemplateSHA(keeperTemplateAdoptionRecord{Source: source, Before: live})
	if err != nil {
		return "", err
	}
	if confirmation == "" {
		return fmt.Sprintf("COROOT_KEEPER_TEMPLATE=OBSERVED phase=eligible sha=%s digest=%s writes=0", source, digest), nil
	}
	if confirmation != digest {
		return "", errKeeperTemplateAdoption
	}
	if checkpoint != nil {
		if err := verifyInterruptedOpenBaoAttempt(ctx, c, record.Run, record.Source); err != nil {
			return "", errKeeperTemplateAdoption
		}
	}
	if err := c.deleteObservedWithOptions(ctx, source, keeperTemplateControllerPath, controller, "Orphan", true); err != nil {
		return "", fmt.Errorf("Keeper orphan preflight: %w", err)
	}
	if checkpoint == nil {
		record = keeperTemplateAdoptionRecord{Run: run, Source: source, Before: live}
		checkpoint, err = createKeeperTemplateAdoptionRecord(ctx, c, record)
		if err != nil {
			return "", err
		}
	}
	latest, controller, err := readKeeperTemplateWitness(ctx, c, source, storage.Disks)
	if err != nil || latest != record.Before {
		return "", errKeeperTemplateAdoption
	}
	saved, savedCheckpoint, err := readKeeperTemplateAdoptionRecord(ctx, c)
	if err != nil || saved != record || benchmarkIdentity(savedCheckpoint) != benchmarkIdentity(checkpoint) {
		return "", errKeeperTemplateAdoption
	}
	// Retain the serving Pods, ControllerRevisions and claims while the Coroot
	// operator recreates its StatefulSet with the already-declared V2 template.
	requestErr := c.deleteObservedWithPropagation(ctx, source, keeperTemplateControllerPath, controller, "Orphan")
	err = waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
		after, _, err := readKeeperTemplateWitness(ctx, c, source, storage.Disks)
		if err != nil {
			return err
		}
		if !keeperTemplateAdopted(record.Before, after) {
			return errKeeperTemplateAdoption
		}
		return nil
	})
	if err != nil {
		return "", errors.Join(requestErr, err)
	}
	return "COROOT_KEEPER_TEMPLATE=ADOPTED class=longhorn-v2 originalMembers=3 originalClaims=3 quorum=HEALTHY", nil
}

func readKeeperTemplateAdoptionRecord(ctx context.Context, c client) (keeperTemplateAdoptionRecord, object, error) {
	var record keeperTemplateAdoptionRecord
	cm, err := c.get(ctx, "configmap", "longhorn-system", keeperTemplateJournal, true)
	if err != nil || cm == nil {
		return record, nil, err
	}
	raw := []byte(text(cm, "data", "record"))
	if !recoveredNativeObject(cm, "v1", "ConfigMap", "longhorn-system") ||
		value(cm, "immutable") != true || strictjson.Validate(raw, nil) != nil || json.Unmarshal(raw, &record) != nil ||
		!validBenchmarkOwner(record.Run, record.Source) || !validKeeperTemplateBefore(record.Before) ||
		text(cm, "metadata", "annotations", corootKeeperFenceOwner) != record.Run+":"+record.Source {
		return keeperTemplateAdoptionRecord{}, nil, errKeeperTemplateAdoption
	}
	return record, cm, nil
}

func validKeeperTemplateBefore(before keeperTemplateWitness) bool {
	return before.Class == "hcloud" && before.Controller.Name == corootKeeperName &&
		isolationUID.MatchString(before.Controller.UID) && before.Revision != "" &&
		retentionDigest.MatchString(before.SpecSHA256) && retentionDigest.MatchString(before.TargetSHA256) &&
		before.SpecSHA256 != before.TargetSHA256 && retentionDigest.MatchString(before.CorootSpecSHA256)
}

func createKeeperTemplateAdoptionRecord(ctx context.Context, c client, record keeperTemplateAdoptionRecord) (object, error) {
	if !validBenchmarkOwner(record.Run, record.Source) || !validKeeperTemplateBefore(record.Before) {
		return nil, errKeeperTemplateAdoption
	}
	payload, err := json.Marshal(record)
	if err != nil {
		return nil, err
	}
	return c.create(ctx, record.Source, object{
		"apiVersion": "v1", "kind": "ConfigMap", "immutable": true,
		"metadata": object{"name": keeperTemplateJournal, "namespace": "longhorn-system",
			"annotations": object{corootKeeperFenceOwner: record.Run + ":" + record.Source}},
		"data": object{"record": string(payload)},
	})
}
