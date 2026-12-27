package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
)

var errCNPGStreamingCutoverProof = errors.New("the exact retained PostgreSQL streaming recovery is unverified")

type cnpgRecordedStreamingRecovery struct {
	Journal      benchmarkResource
	RecordSHA256 string
}

func captureCNPGStreamingRecovery(cm object) cnpgRecordedStreamingRecovery {
	digest := sha256.Sum256([]byte(text(cm, "data", "record")))
	return cnpgRecordedStreamingRecovery{Journal: benchmarkIdentity(cm), RecordSHA256: hex.EncodeToString(digest[:])}
}

func validCNPGRecordedStreamingRecovery(database cnpgSource, expected *cnpgRecordedStreamingRecovery) bool {
	if database.Name == "" || cnpgStreamingRecoveryDatabaseSource(database.Name) != database {
		return expected == nil
	}
	return expected != nil && retentionDigest.MatchString(expected.RecordSHA256) &&
		stageResourceMatches(expected.Journal, "lh-cnpg-stream-"+database.Name, cnpgStreamingRecoveryJournalNamespace)
}

func sameCNPGStreamingRecovery(expected, actual *cnpgRecordedStreamingRecovery) bool {
	if expected == nil || actual == nil {
		return expected == actual
	}
	return *expected == *actual
}

func cnpgStreamingRecoveryDatabaseSource(name string) cnpgSource {
	switch name {
	case "substrate-db":
		return cnpgSource{Namespace: "ate-system", Name: name}
	case "kagent-db":
		return cnpgSource{Namespace: "kagent", Name: name}
	default:
		return cnpgSource{}
	}
}

func bindCNPGStreamingCutoverProof(cm object, database cnpgSource, cluster benchmarkResource, primary postgresState) (cnpgStreamingRecoveryRecord, error) {
	var zero, record cnpgStreamingRecoveryRecord
	name := "lh-cnpg-stream-" + database.Name
	encoded := text(cm, "data", "record")
	if database.Name == "" || cnpgStreamingRecoveryDatabaseSource(database.Name) != database ||
		!recoveredNativeObject(cm, "v1", "ConfigMap", cnpgStreamingRecoveryJournalNamespace) ||
		!stageResourceMatches(benchmarkIdentity(cm), name, cnpgStreamingRecoveryJournalNamespace) ||
		len(valueObject(cm, "data")) != 1 || len(encoded) > 24<<10 || json.Unmarshal([]byte(encoded), &record) != nil ||
		record.Version != 1 || record.Database != database.Name || record.Phase != "verified-retained" || record.PendingResource != "" ||
		!record.validSourceBinding() || !inventoryTarget.MatchString(record.Node) ||
		text(cm, "metadata", "annotations", cnpgStreamingRecoveryOwner) != record.Run+":"+record.Source ||
		record.Cluster != cluster || !stageResourceMatches(cluster, database.Name, database.Namespace) ||
		!stageResourceMatches(record.Standby, record.Standby.Name, database.Namespace) ||
		!benchmarkDynamicVolume.MatchString(record.SourcePV.Name) || !stageResourceMatches(record.SourcePV, record.SourcePV.Name, "") ||
		!stageResourceMatches(record.SourceLH, record.SourcePV.Name, "longhorn-system") ||
		validPostgresState(record.Barrier) != nil || !record.Barrier.InRecovery || validPostgresState(primary) != nil || primary.InRecovery ||
		record.Barrier.SystemID != primary.SystemID {
		return zero, errCNPGStreamingCutoverProof
	}
	_, standbyErr := cnpgInstanceID(record.Standby.Name, database.Name)
	barrier, _ := walPosition(record.Barrier.ReplayLSN)
	current, _ := walPosition(primary.FlushLSN)
	canonical, encodeErr := json.Marshal(record)
	if standbyErr != nil || barrier > current || encodeErr != nil || string(canonical) != encoded {
		return zero, errCNPGStreamingCutoverProof
	}
	seen := make(map[string]bool)
	for _, identity := range []benchmarkResource{benchmarkIdentity(cm), cluster, record.Standby, record.SourcePV, record.SourceLH} {
		if seen[identity.UID] {
			return zero, errCNPGStreamingCutoverProof
		}
		seen[identity.UID] = true
	}
	for _, key := range []string{"backup", "replay"} {
		claim, pv, volume := record.Resources[key], record.Resources[key+"-pv"], record.Resources[key+"-longhorn"]
		if !stageResourceMatches(claim, "lh-cnpg-stream-"+record.Run+"-"+key, database.Namespace) ||
			!stageResourceMatches(pv, "pvc-"+claim.UID, "") || !stageResourceMatches(volume, pv.Name, "longhorn-system") ||
			pv.Name == record.SourcePV.Name {
			return zero, errCNPGStreamingCutoverProof
		}
		for _, identity := range []benchmarkResource{claim, pv, volume} {
			if seen[identity.UID] {
				return zero, errCNPGStreamingCutoverProof
			}
			seen[identity.UID] = true
		}
	}
	return record, nil
}

func readCNPGStreamingCutoverJournal(ctx context.Context, c client, database cnpgSource, observation cnpgObservation,
	expected *cnpgRecordedStreamingRecovery,
) (cnpgStreamingRecoveryJournal, cnpgRecordedStreamingRecovery, error) {
	var zero cnpgStreamingRecoveryJournal
	var noProof cnpgRecordedStreamingRecovery
	if c.context != "admin@prod" || c.cnpgStreamingCutover != database || !observation.streamingCutover {
		return zero, noProof, errCNPGStreamingCutoverProof
	}
	cm, err := c.get(ctx, "configmap", cnpgStreamingRecoveryJournalNamespace, "lh-cnpg-stream-"+database.Name, false)
	if err != nil {
		return zero, noProof, err
	}
	primaryName := text(observation.Cluster, "status", "currentPrimary")
	primary := observation.States[primaryName]
	record, err := bindCNPGStreamingCutoverProof(cm, database, benchmarkIdentity(observation.Cluster), primary)
	if err != nil {
		return zero, noProof, err
	}
	bound := captureCNPGStreamingRecovery(cm)
	if expected != nil && !sameCNPGStreamingRecovery(expected, &bound) {
		return zero, noProof, errCNPGStreamingCutoverProof
	}
	first, err := readFinishedMigrationRunAttempt(ctx, c, record.Run, record.workflowSource(), true)
	if err != nil || first.Conclusion != "success" || first.Path != ".github/workflows/prepare-longhorn-v2-node.yaml" {
		return zero, noProof, errors.Join(err, errCNPGStreamingCutoverProof)
	}
	if err := verifyCNPGStreamingRecoveryLineage(ctx, c, observation, record.Barrier); err != nil {
		return zero, noProof, err
	}
	return cnpgStreamingRecoveryJournal{c: c, identity: bound.Journal, record: record}, bound, nil
}

func (a temporaryV2Activation) rebindCNPGStreamingCutoverStorage(ctx context.Context, database cnpgSource, observation cnpgObservation,
	needsCapacity bool, expected *cnpgRecordedStreamingRecovery,
) (cnpgStorageEnvironment, error) {
	var zero cnpgStorageEnvironment
	journal, bound, err := readCNPGStreamingCutoverJournal(ctx, a.c, database, observation, expected)
	if err != nil {
		return zero, err
	}
	var requested *string
	if needsCapacity {
		size := "5Gi"
		requested = &size
	}
	storage, err := a.observeRecoveryStorage(ctx, requested)
	if err != nil {
		return zero, err
	}
	if err := journal.verifyRetainedStreamingCutoverVolumes(ctx, storage.Disks); err != nil {
		return zero, err
	}
	storage.streamingRecovery = &bound
	return storage, nil
}

func verifyRecordedCNPGStreamingRecovery(ctx context.Context, c client, observation cnpgObservation, database cnpgSource,
	expected *cnpgRecordedStreamingRecovery, disks []cnpgRecoveryDiskBinding,
) error {
	if !validCNPGRecordedStreamingRecovery(database, expected) {
		return errCNPGStreamingCutoverProof
	}
	if expected == nil {
		return nil
	}
	journal, _, err := readCNPGStreamingCutoverJournal(ctx, c, database, observation, expected)
	if err != nil {
		return err
	}
	return journal.verifyRetainedStreamingCutoverVolumes(ctx, disks)
}

func verifyCNPGStreamingRecoveryLineage(ctx context.Context, c client, observed cnpgObservation, standby postgresState) error {
	name := text(observed.Cluster, "status", "currentPrimary")
	primary := observed.States[name]
	if primary.Timeline == standby.Timeline {
		return nil
	}
	// WAL coordinates also advance on other forks. Require the retained recovery
	// timeline and its own fork point in the live writer's history.
	writer := cnpgRecoveryPodByName(observed.Pods, name)
	barrier := postgresState{SystemID: standby.SystemID, Timeline: standby.Timeline, FlushLSN: standby.ReplayLSN}
	if err := verifyCNPGTimeline(ctx, c, observed.Cluster, writer, barrier, primary, false); err != nil {
		return errors.Join(err, errCNPGStreamingCutoverProof)
	}
	return nil
}

func (j cnpgStreamingRecoveryJournal) verifyRetainedStreamingCutoverVolumes(ctx context.Context, disks []cnpgRecoveryDiskBinding) error {
	for _, key := range []string{"backup", "replay"} {
		if err := j.verifyRetainedStreamingCutoverVolume(ctx, key, disks); err != nil {
			return err
		}
	}
	_, err := j.current(ctx)
	return err
}

func (j cnpgStreamingRecoveryJournal) verifyRetainedStreamingCutoverVolume(ctx context.Context, key string, disks []cnpgRecoveryDiskBinding) error {
	claimID, pvID, volumeID := j.record.Resources[key], j.record.Resources[key+"-pv"], j.record.Resources[key+"-longhorn"]
	claim, claimErr := j.c.get(ctx, "persistentvolumeclaim", claimID.Namespace, claimID.Name, false)
	pv, pvErr := j.c.get(ctx, "persistentvolume", "", pvID.Name, false)
	if err := errors.Join(claimErr, pvErr); err != nil {
		return err
	}
	backend, err := j.c.readIdleV2StageBackend(ctx, volumeID, "5368709120", errCNPGStreamingCutoverProof)
	if err != nil || !j.matchesRetainedV2Stage(key, claim, pv, backend) {
		return errors.Join(err, errCNPGStreamingCutoverProof)
	}
	if err := j.c.verifyV2StageConsumers(ctx, claimID.Namespace, claimID.Name, benchmarkResource{}, errCNPGStreamingCutoverProof); err != nil {
		return err
	}
	if err := j.c.verifyV2StageHasNoCSIAttachment(ctx, pvID.Name, volumeID.Name, errCNPGStreamingCutoverProof); err != nil {
		return err
	}
	replicas, err := j.c.list(ctx, "replicas.longhorn.io", volumeID.Namespace)
	if err != nil || !recoveredStorageInventory(replicas, "longhorn.io/v1beta2", "Replica", volumeID.Namespace) || !healthyStoppedV2Copies(backend, replicas, disks) {
		return errors.Join(err, errCNPGStreamingCutoverProof)
	}
	return nil
}
