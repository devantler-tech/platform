package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

const corootClickHouseStageArchiveOperation = "archive-unused-coroot-clickhouse-stage"

var errCorootClickHouseStageArchive = errors.New("the unused ClickHouse stage is not verified for archival")

type corootClickHouseStageArchiveInput struct {
	ordinal, rollbackRun, stageUID, cutoverUID string
}

func authorizeCorootClickHouseStageArchive(getenv func(string) string) (corootClickHouseStageArchiveInput, error) {
	var none corootClickHouseStageArchiveInput
	confirmation := getenv("LONGHORN_V2_CONFIRM")
	parts := strings.Split(confirmation, ":")
	if len(parts) != 5 || parts[0] != corootClickHouseStageArchiveOperation ||
		getenv("LONGHORN_V2_OPERATION") != corootClickHouseStageArchiveOperation ||
		getenv("LONGHORN_V2_DATABASE") != "" || getenv("LONGHORN_V2_NODE") != "" ||
		(parts[1] != "0" && parts[1] != "1") || !benchmarkRunPattern.MatchString(parts[2]) ||
		parts[2] == getenv("GITHUB_RUN_ID") || !isolationUID.MatchString(parts[3]) ||
		!isolationUID.MatchString(parts[4]) || parts[3] == parts[4] {
		return none, errCorootClickHouseStageArchive
	}
	if err := authorizeWorkflow(getenv, confirmation); err != nil {
		return none, err
	}
	return corootClickHouseStageArchiveInput{ordinal: parts[1], rollbackRun: parts[2], stageUID: parts[3], cutoverUID: parts[4]}, nil
}

func (i corootClickHouseStageArchiveInput) names() (stage, cutover, archive string) {
	stage = "longhorn-v2-coroot-clickhouse-" + i.ordinal
	cutover = "longhorn-v2-coroot-clickhouse-cutover-" + i.ordinal
	return stage, cutover, cutover + "-preserved-" + i.rollbackRun
}

func (i corootClickHouseStageArchiveInput) accepts(r corootClickHouseCutoverRecord) bool {
	_, cutover, _ := i.names()
	// The phase validator ties a missing shutdown timestamp to a pre-eviction
	// phase. An interrupted asset creation is not a terminal rollback.
	return r.validate() && r.journalName() == cutover && r.Stage.Phase == "staged-detached" &&
		r.Rollback == "source-ready" && r.AttemptRun == i.rollbackRun && r.AttemptRun != r.Run &&
		r.Creating == "" && r.StopRequestedAt == ""
}

func (i corootClickHouseStageArchiveInput) readArchive(cm object) (corootClickHouseCutoverRecord, error) {
	var r corootClickHouseCutoverRecord
	_, _, name := i.names()
	raw := text(cm, "data", "record")
	if !recoveredNativeObject(cm, "v1", "ConfigMap", "longhorn-system") ||
		text(cm, "metadata", "name") != name || value(cm, "immutable") != true ||
		value(cm, "metadata", "ownerReferences") != nil || len(valueObject(cm, "data")) != 3 ||
		text(cm, "data", "stageJournalUID") != i.stageUID || text(cm, "data", "cutoverJournalUID") != i.cutoverUID ||
		len(raw) > 24<<10 || json.Unmarshal([]byte(raw), &r) != nil || !i.accepts(r) {
		return r, errCorootClickHouseStageArchive
	}
	canonical, err := json.Marshal(r)
	if err != nil || string(canonical) != raw {
		return r, errCorootClickHouseStageArchive
	}
	return r, nil
}

func (i corootClickHouseStageArchiveInput) readRecords(saved, cutover, stage object) (corootClickHouseCutoverRecord, error) {
	stageName, _, _ := i.names()
	var record corootClickHouseCutoverRecord
	var err error
	if saved == nil {
		record, err = readCorootClickHouseCutoverRecord(cutover)
		if err != nil || !i.accepts(record) || stage == nil || cutover == nil {
			return record, errCorootClickHouseStageArchive
		}
	} else {
		record, err = i.readArchive(saved)
		if err != nil || (stage == nil && cutover != nil) {
			return record, errCorootClickHouseStageArchive
		}
	}
	if cutover != nil {
		current, err := readCorootClickHouseCutoverRecord(cutover)
		if err != nil || current != record || text(cutover, "metadata", "uid") != i.cutoverUID {
			return record, errCorootClickHouseStageArchive
		}
	}
	if stage != nil {
		current, err := readCorootClickHouseStageRecord(stage, stageName)
		if err != nil || current != record.Stage || text(stage, "metadata", "uid") != i.stageUID {
			return record, errCorootClickHouseStageArchive
		}
	}
	return record, nil
}

func archiveCorootClickHouseStage(ctx context.Context, c client, run, source string, input corootClickHouseStageArchiveInput) error {
	if c.context != "admin@prod" || !validBenchmarkOwner(run, source) || run == input.rollbackRun {
		return errCorootClickHouseStageArchive
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return err
	}
	stageName, cutoverName, archiveName := input.names()
	saved, err := c.get(ctx, "configmap", "longhorn-system", archiveName, true)
	if err != nil {
		return err
	}
	cutover, err := c.get(ctx, "configmap", "longhorn-system", cutoverName, true)
	if err != nil {
		return err
	}
	stage, err := c.get(ctx, "configmap", "longhorn-system", stageName, true)
	if err != nil {
		return err
	}
	record, err := input.readRecords(saved, cutover, stage)
	if err != nil {
		return err
	}
	rollback, err := readFinishedMigrationRun(ctx, c, input.rollbackRun, record.attemptWorkflowSource())
	if err != nil || rollback.Attempt != 1 || rollback.Conclusion != "success" {
		return errCorootClickHouseStageArchive
	}
	if err := verifyPreservedCorootClickHouseStage(ctx, c, source, record); err != nil {
		return err
	}
	// Keep the old claim bound while testing whether the normal staging path
	// can afford a second allocation. The retained reservation still counts.
	if stage != nil {
		if err := verifyCorootStageAllocation(ctx, c, stageName); err != nil {
			return err
		}
		if err := verifyLonghornV2RetainClass(ctx, c); err != nil {
			return err
		}
		activation := temporaryV2Activation{c: c, source: source, owner: run, pools: c.inventoryPools}
		size := corootClickHouseDataSize
		if _, err := activation.observeRecoveryStorage(ctx, &size); err != nil {
			return err
		}
	}
	if saved == nil {
		if _, err := c.create(ctx, source, object{
			"apiVersion": "v1", "kind": "ConfigMap", "immutable": true,
			"metadata": object{"name": archiveName, "namespace": "longhorn-system"},
			"data":     object{"record": text(cutover, "data", "record"), "stageJournalUID": input.stageUID, "cutoverJournalUID": input.cutoverUID},
		}); err != nil {
			return err
		}
	}
	if err := confirmCorootClickHouseStageArchive(ctx, c, input, record); err != nil {
		return err
	}
	if err := verifyPreservedCorootClickHouseStage(ctx, c, source, record); err != nil {
		return err
	}
	// Cutover first. If interrupted, the original stage remains the active
	// staging record until a retry proves the same immutable archive.
	if err := releaseCorootClickHouseStageJournal(ctx, c, source, cutoverName, cutover); err != nil {
		return err
	}
	if err := confirmCorootClickHouseStageArchive(ctx, c, input, record); err != nil {
		return err
	}
	if err := releaseCorootClickHouseStageJournal(ctx, c, source, stageName, stage); err != nil {
		return err
	}
	if err := confirmCorootClickHouseStageArchive(ctx, c, input, record); err != nil {
		return err
	}
	return verifyPreservedCorootClickHouseStage(ctx, c, source, record)
}

func confirmCorootClickHouseStageArchive(ctx context.Context, c client, input corootClickHouseStageArchiveInput, record corootClickHouseCutoverRecord) error {
	_, _, name := input.names()
	saved, err := c.get(ctx, "configmap", "longhorn-system", name, false)
	if err != nil {
		return err
	}
	current, err := input.readArchive(saved)
	if err != nil || current != record {
		return errCorootClickHouseStageArchive
	}
	return nil
}

func releaseCorootClickHouseStageJournal(ctx context.Context, c client, source, name string, observed object) error {
	if observed != nil {
		path := "/api/v1/namespaces/longhorn-system/configmaps/" + name
		// Deleting a journal must never cascade to retained storage.
		if err := c.deleteObservedWithPropagation(ctx, source, path, observed, "Orphan"); err != nil {
			return err
		}
	}
	return waitReadyWithin(ctx, 30*time.Second, func(ctx context.Context) error {
		current, err := c.get(ctx, "configmap", "longhorn-system", name, true)
		if err != nil || (current != nil && benchmarkIdentity(current) != benchmarkIdentity(observed)) {
			return errors.Join(errReadinessTerminal, errCorootClickHouseStageArchive)
		}
		if current != nil {
			return errCorootClickHouseStageArchive
		}
		return nil
	})
}

// A member may restart between the stage and its archive. Its storage may not
// change, whether it still uses a provider disk or already serves from V2.
func (s corootClickHouseSourceSet) preserves(before corootClickHouseSourceSet) bool {
	return s.Controller == before.Controller && s.Revision == before.Revision && s.Generation == before.Generation &&
		sameCorootClickHouseStorage(s.Members[0], before.Members[0]) &&
		sameCorootClickHouseStorage(s.Members[1], before.Members[1])
}

func verifyPreservedCorootClickHouseStage(ctx context.Context, c client, source string, r corootClickHouseCutoverRecord) error {
	current, _, err := readCorootClickHouseSourcesWithStorage(ctx, c, source)
	if err != nil || !current.preserves(r.Stage.Before) {
		return errCorootClickHouseStageArchive
	}
	budget, err := readCorootClickHouseBudget(ctx, c, current)
	if err != nil || budget != r.Stage.Budget {
		return errCorootClickHouseStageArchive
	}
	podFence, claimFence, err := corootClickHouseFences(r.Rebind, r.FenceUser)
	if err != nil {
		return err
	}
	for _, fence := range []object{podFence, claimFence} {
		for _, kind := range []string{keeperBindingKind, keeperPolicyKind} {
			active, err := c.get(ctx, kind, "", text(fence, "metadata", "name"), true)
			if err != nil || active != nil {
				return errCorootClickHouseStageArchive
			}
		}
	}
	assets, err := r.copyAssets()
	if err != nil {
		return err
	}
	for _, asset := range []struct {
		kind string
		spec object
	}{{"pod", assets.Pod}, {"configmap", assets.Gate}, {"ciliumnetworkpolicy.cilium.io", assets.Isolation}} {
		active, err := c.get(ctx, asset.kind, corootClickHouseNamespace, text(asset.spec, "metadata", "name"), true)
		if err != nil || active != nil {
			return errCorootClickHouseStageArchive
		}
	}
	stage := corootClickHouseStage{c: c, record: r.Stage}
	return stage.verifyDetached(ctx, corootClickHouseStagingClaim(r.Stage.Run, r.Stage.Source))
}
