package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
)

const resumeUmamiStandbyOperation = "resume-retained-umami-v2-standby"

type umamiStandbyResume struct {
	target, run, source, uid string
}

func authorizeUmamiStandbyResume(getenv func(string) string) (umamiStandbyResume, error) {
	return authorizeCNPGStandbyResume(getenv, resumeUmamiStandbyOperation, "umami-db")
}

func authorizeCNPGStandbyResume(getenv func(string) string, operation, database string) (umamiStandbyResume, error) {
	confirmation := getenv("LONGHORN_V2_CONFIRM")
	parts := strings.Split(confirmation, ":")
	refused := errors.New("the exact retained database standby, original run, source and journal UID are required")
	if len(parts) != 5 || parts[0] != operation ||
		getenv("LONGHORN_V2_OPERATION") != operation ||
		getenv("LONGHORN_V2_DATABASE") != database || getenv("LONGHORN_V2_NODE") != "" ||
		!validBenchmarkOwner(parts[2], parts[3]) || !isolationUID.MatchString(parts[4]) {
		return umamiStandbyResume{}, refused
	}
	if _, err := cnpgInstanceID(parts[1], database); err != nil {
		return umamiStandbyResume{}, refused
	}
	if err := authorizeWorkflow(getenv, confirmation); err != nil {
		return umamiStandbyResume{}, err
	}
	return umamiStandbyResume{target: parts[1], run: parts[2], source: parts[3], uid: parts[4]}, nil
}

func resumeUmamiStandbyReplacement(ctx context.Context, c client, next umamiReplacementOwner, prior umamiStandbyResume) error {
	return resumeCNPGStandbyReplacement(ctx, c, next, prior, "umami-db")
}

func resumeCNPGStandbyReplacement(ctx context.Context, c client, next umamiReplacementOwner, prior umamiStandbyResume, database string) error {
	journal, err := readResumableCNPGStandby(ctx, c, next, prior, database)
	if err != nil {
		return err
	}
	if journal.record.Phase == umamiReplacementOriginalDetached {
		return observeUmamiReplacementReady(ctx, &journal)
	}
	if err = evictUmamiRetainedStandby(ctx, &journal); err != nil {
		return err
	}
	return observeUmamiStandbyRebuild(ctx, &journal)
}

// Claim-retained precedes eviction intent. Original-detached only permits
// readback of an existing replacement and publication of its terminal receipt.
func readResumableCNPGStandby(ctx context.Context, c client, next umamiReplacementOwner, prior umamiStandbyResume, database string) (umamiStandbyReplacementJournal, error) {
	refused := errors.New("the exact interrupted database standby replacement is unverified")
	_, targetErr := cnpgInstanceID(prior.target, database)
	if c.context != "admin@prod" || targetErr != nil || !validBenchmarkOwner(prior.run, prior.source) ||
		!isolationUID.MatchString(prior.uid) || !validBenchmarkOwner(next.Run, next.Source) ||
		next.Run == prior.run || database == "umami-db" && next.Source == prior.source {
		return umamiStandbyReplacementJournal{}, refused
	}
	name := "longhorn-v2-standby-replacement-" + prior.target
	cm, err := c.get(ctx, "configmap", umamiStandbyJournalNamespace, name, false)
	if err != nil {
		return umamiStandbyReplacementJournal{}, err
	}
	record, err := bindResumableCNPGStandby(cm, name, prior)
	if err != nil || record.Original.Database.Name != database {
		return umamiStandbyReplacementJournal{}, refused
	}
	run, err := readFinishedMigrationRun(ctx, c, prior.run, prior.source)
	if err != nil || run.Attempt != 1 ||
		(run.Conclusion != "failure" && run.Conclusion != "cancelled" && run.Conclusion != "timed_out") {
		return umamiStandbyReplacementJournal{}, refused
	}
	if err = sourceCurrent(ctx, c.run, next.Source); err != nil {
		return umamiStandbyReplacementJournal{}, err
	}
	journal := umamiStandbyReplacementJournal{c: c, uid: prior.uid, record: record, resume: &next}
	if _, err = journal.read(ctx); err != nil {
		return umamiStandbyReplacementJournal{}, err
	}
	return journal, nil
}

func bindResumableCNPGStandby(cm object, name string, prior umamiStandbyResume) (umamiStandbyReplacementRecord, error) {
	refused := errors.New("the original database standby journal is outside the safe continuation checkpoints")
	raw := text(cm, "data", "record")
	var record umamiStandbyReplacementRecord
	if !recoveredNativeObject(cm, "v1", "ConfigMap", umamiStandbyJournalNamespace) ||
		text(cm, "metadata", "name") != name || text(cm, "metadata", "uid") != prior.uid ||
		text(cm, "metadata", "labels", "app.kubernetes.io/managed-by") != "github-actions" ||
		len(raw) > 65536 || json.Unmarshal([]byte(raw), &record) != nil ||
		text(cm, "metadata", "labels", "storage.platform.devantler.tech/recovery-run") != record.Run ||
		record.Original.Consumer.Name != prior.target || record.Replacement != nil || record.NameRelease != nil ||
		!validUmamiOriginalReplacement(record) {
		return umamiStandbyReplacementRecord{}, refused
	}
	owner := umamiReplacementOwner{Run: record.Run, Source: record.Source}
	switch record.Phase {
	case umamiReplacementClaimRetained:
		if record.Continuation != nil {
			return umamiStandbyReplacementRecord{}, refused
		}
	case umamiReplacementOriginalDetached:
		if record.Continuation != nil {
			owner = *record.Continuation
			if !validBenchmarkOwner(owner.Run, owner.Source) || owner.Run == record.Run ||
				record.Original.Database.Name == "umami-db" && owner.Source == record.Source {
				return umamiStandbyReplacementRecord{}, refused
			}
		}
	default:
		return umamiStandbyReplacementRecord{}, refused
	}
	if owner.Run != prior.run || owner.Source != prior.source {
		return umamiStandbyReplacementRecord{}, refused
	}
	encoded, err := json.Marshal(record)
	if err != nil || string(encoded) != raw {
		return umamiStandbyReplacementRecord{}, refused
	}
	return record, nil
}
