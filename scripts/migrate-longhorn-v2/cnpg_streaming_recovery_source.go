package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
)

var errCNPGStreamingRecoverySource = errors.New("the serving V2 standby has no verified streaming recovery source")

const observeCNPGStreamingRecoveryOperation = "observe-v2-database-stream-recovery"

func cnpgStreamingRecoveryScope(binding cnpgStreamSource) (string, error) {
	binding.State.FlushLSN, binding.State.ReplayLSN = "", ""
	raw, err := json.Marshal(binding)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]), nil
}

const cnpgStreamingStandbyLimitsSQL = `SELECT pg_catalog.json_build_object(
  'version', pg_catalog.current_setting('server_version_num')::int,
  'hot', pg_catalog.current_setting('hot_standby')::bool,
  'senders', pg_catalog.current_setting('max_wal_senders')::int - (SELECT count(*) FROM pg_catalog.pg_stat_replication),
  'slots', pg_catalog.current_setting('max_replication_slots')::int - (SELECT count(*) FROM pg_catalog.pg_replication_slots));`

func verifiedCNPGStreamingExecutionSource(ctx context.Context, c client, getenv func(string) string) (string, error) {
	run, source := getenv("GITHUB_RUN_ID"), getenv("LONGHORN_CNPG_STREAM_SOURCE")
	digest := getenv("LONGHORN_CNPG_STREAM_DIGEST")
	if c.context != "admin@prod" || !validBenchmarkOwner(run, source) || !validFleetDMAppliedDigest(digest) ||
		sourceCurrent(ctx, c.run, source) != nil {
		return "", errCNPGStreamingRecoverySource
	}
	if err := c.verifyStorageMigrationRelease(ctx, digest); err != nil {
		return "", err
	}
	return source, nil
}

const cnpgStreamingPrimaryBackupSQL = `SELECT pg_catalog.json_build_object(
  'fullPageWrites', pg_catalog.current_setting('full_page_writes')::bool,
  'alternateTablespaces', (SELECT count(*) FROM pg_catalog.pg_tablespace WHERE spcname NOT IN ('pg_default', 'pg_global')));`

func bindCNPGStreamingRecoverySource(observation cnpgObservation, memberName string) (cnpgStreamSource, error) {
	cluster := observation.Cluster
	port := text(cluster, "spec", "postgresql", "parameters", "port")
	primary := text(cluster, "status", "currentPrimary")
	if !observation.readOnlyStreamStage || !cnpgStreamingStandbyStage(cluster) || (port != "" && port != "5432") ||
		memberName == "" || primary == memberName ||
		verifyPostgresStandby(observation.States[primary], observation.States[memberName]) != nil {
		return cnpgStreamSource{}, errCNPGStreamingRecoverySource
	}
	return bindCNPGStreamMember(observation, cnpgStreamMember(observation.Pods, memberName), "-ro", "5Gi")
}

func authorizeCNPGStreamingRecoveryObservation(getenv func(string) string) error {
	database := getenv("LONGHORN_V2_DATABASE")
	confirmation := observeCNPGStreamingRecoveryOperation + ":" + database
	if !knownCNPGStreamingRecoveryDatabase(database) || getenv("LONGHORN_V2_NODE") != "" ||
		getenv("LONGHORN_V2_OPERATION") != observeCNPGStreamingRecoveryOperation || getenv("LONGHORN_V2_CONFIRM") != confirmation {
		return errCNPGStreamingRecoverySource
	}
	return authorizeWorkflow(getenv, confirmation)
}

func knownCNPGStreamingRecoveryDatabase(database string) bool {
	return cnpgStreamingRecoveryDatabaseSource(database) != (cnpgSource{})
}

func readCNPGStreamingRecoverySource(ctx context.Context, c client, database, source string) (cnpgStreamSource, error) {
	var none cnpgStreamSource
	if c.context != "admin@prod" || !knownCNPGStreamingRecoveryDatabase(database) {
		return none, errCNPGStreamingRecoverySource
	}
	before, err := observeServingCNPGMigration(ctx, c, database, source)
	if err != nil {
		return none, err
	}
	memberName, err := c.currentCNPGStreamingRecoveryMember(ctx, before)
	if err != nil {
		return none, err
	}
	binding, err := readCNPGStreamingRecoveryBinding(ctx, c, before, memberName)
	if err != nil {
		return none, err
	}
	cluster := before.Cluster
	primary := cnpgStreamMember(before.Pods, text(cluster, "status", "currentPrimary"))
	member := cnpgStreamMember(before.Pods, memberName)
	if err := verifyCNPGStreamingBackupPrerequisites(ctx, c, cluster, primary, member); err != nil {
		return none, err
	}
	if err := c.verifyCNPGStreamTLS(ctx, cluster, member, binding); err != nil {
		return none, err
	}
	after, err := observeServingCNPGMigration(ctx, c, database, source)
	if err != nil || validateCNPGObservation(before, after) != nil {
		return none, errCNPGStreamingRecoverySource
	}
	currentMember, err := c.currentCNPGStreamingRecoveryMember(ctx, after)
	if err != nil || currentMember != memberName {
		return none, errCNPGStreamingRecoverySource
	}
	current, err := readCNPGStreamingRecoveryBinding(ctx, c, after, memberName)
	if err != nil || !cnpgSameStreamSource(binding, current) {
		return none, errCNPGStreamingRecoverySource
	}
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return none, err
	}
	return current, nil
}

func (c client) currentCNPGStreamingRecoveryMember(ctx context.Context, observation cnpgObservation) (string, error) {
	cluster := observation.Cluster
	if !observation.readOnlyStreamStage || !cnpgStreamingStandbyStage(cluster) {
		return "", errCNPGStreamingRecoverySource
	}
	namespace := text(cluster, "metadata", "namespace")
	primary := text(cluster, "status", "currentPrimary")
	var standby string
	for _, pod := range observation.Pods {
		name := text(pod, "metadata", "name")
		claim, err := c.get(ctx, "persistentvolumeclaim", namespace, name, false)
		if err != nil || !recoveredNativeObject(claim, "v1", "PersistentVolumeClaim", namespace) ||
			text(claim, "status", "phase") != "Bound" || !recoveredPostgresMount(pod, claim) {
			return "", errCNPGStreamingRecoverySource
		}
		switch text(claim, "spec", "storageClassName") {
		case "longhorn", "longhorn-wffc":
		case "longhorn-v2":
			if standby != "" || name == primary {
				return "", errCNPGStreamingRecoverySource
			}
			standby = name
		default:
			return "", errCNPGStreamingRecoverySource
		}
	}
	if standby == "" {
		return "", errCNPGStreamingRecoverySource
	}
	return standby, nil
}

func readCNPGStreamingRecoveryBinding(ctx context.Context, c client, observation cnpgObservation, memberName string) (cnpgStreamSource, error) {
	binding, err := bindCNPGStreamingRecoverySource(observation, memberName)
	if err != nil {
		return cnpgStreamSource{}, err
	}
	if err := c.bindCNPGStreamStorage(ctx, cnpgStreamMember(observation.Pods, memberName), &binding); err != nil {
		return cnpgStreamSource{}, err
	}
	volume, err := c.get(ctx, "volumes.longhorn.io", "longhorn-system", binding.Volume.Name, false)
	if err != nil || benchmarkIdentity(volume) != binding.Volume || text(volume, "spec", "dataEngine") != "v2" {
		return cnpgStreamSource{}, errCNPGStreamingRecoverySource
	}
	return binding, nil
}

func verifyCNPGStreamingBackupPrerequisites(ctx context.Context, c client, cluster, primary, member object) error {
	raw, err := c.readBoundPostgresSQL(ctx, cluster, primary, cnpgStreamingPrimaryBackupSQL)
	var writer struct {
		FullPageWrites       *bool
		AlternateTablespaces *int
	}
	if err != nil || json.Unmarshal(raw, &writer) != nil || writer.FullPageWrites == nil || !*writer.FullPageWrites ||
		writer.AlternateTablespaces == nil || *writer.AlternateTablespaces != 0 {
		return errCNPGStreamingRecoverySource
	}
	raw, err = c.readBoundPostgresSQL(ctx, cluster, member, cnpgStreamingStandbyLimitsSQL)
	var standby struct {
		Version, Senders, Slots int
		Hot                     bool
	}
	if err != nil || json.Unmarshal(raw, &standby) != nil || standby.Version != 180007 || !standby.Hot ||
		standby.Senders < 2 || standby.Slots < 1 {
		return errCNPGStreamingRecoverySource
	}
	return nil
}
