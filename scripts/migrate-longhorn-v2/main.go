// Command migrate-longhorn-v2 prepares Longhorn V2 workers.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

// main admits explicit migration operations through their distinct confirmations
// and protected workflow identities before constructing any production client.
func main() {
	if len(os.Args) > 1 {
		fmt.Fprintln(os.Stderr, "Migration operations accept no command-line arguments.")
		os.Exit(1)
	}
	operation := os.Getenv("LONGHORN_V2_OPERATION")
	if operation == verifyHistoricalRootOperation {
		if err := runHistoricalRootProof(os.Getenv); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if operation == runtimePublicationCaptureOperation || operation == runtimePublicationCheckOperation {
		if err := runRuntimePublication(context.Background(), os.Getenv); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	target := os.Getenv("LONGHORN_V2_NODE")
	var detachedVolume, detachedSnapshot string
	var authorization error
	switch operation {
	case stageHistoricalRootOperation, publishHistoricalRootOperation, backupHistoricalRootOperation, restoreHistoricalRootOperation:
		_, authorization = authorizeHistoricalRootArchive(os.Getenv, operation)
	case "prepare-worker":
		authorization = authorize(os.Getenv, target)
	case "prepare-unused-temporary-worker":
		authorization = authorizeTemporaryPreparation(os.Getenv, target)
	case "prepare-retained-temporary-worker":
		authorization = authorizeRetainedTemporaryPreparation(os.Getenv, target)
	case observeTemporaryRecoveryOperation:
		authorization = authorizeTemporaryRecoveryObservation(os.Getenv, target)
	case temporaryReserveObservation:
		authorization = authorizeTemporaryReserveObservation(os.Getenv)
	case observeAttachedV2Capacity:
		_, authorization = authorizeAttachedV2Capacity(os.Getenv)
	case acquireAttachedV2Capacity:
		authorization = authorizeAttachedCapacityAcquisition(os.Getenv)
	case prepareAttachedV2Capacity:
		_, _, authorization = authorizeAttachedCapacityPreparation(os.Getenv)
	case observePreparedAttachedV2Capacity:
		_, _, authorization = authorizePreparedAttachedObservation(os.Getenv)
	case registerAttachedV2Capacity:
		_, authorization = authorizeAttachedRegistration(os.Getenv)
	case enableAttachedV2Capacity, withdrawAttachedV2Capacity:
		_, _, authorization = authorizeAttachedScheduling(os.Getenv, operation)
	case temporaryReserveRegistrationOperation:
		authorization = authorizeTemporaryReserveRegistration(os.Getenv)
	case "benchmark-v1", "benchmark-v2":
		authorization = authorizeBenchmark(os.Getenv, operation[len("benchmark-"):])
	case recoverUnstartedV1Operation:
		authorization = authorizeUnstartedV1Recovery(os.Getenv)
	case recoverBoundV1Operation:
		authorization = authorizeBoundV1Recovery(os.Getenv)
	case "register-temporary-v2-storage":
		authorization = authorizeTemporaryActivation(os.Getenv)
	case replaceLostTemporaryMemberOperation:
		_, _, authorization = authorizeTemporaryReplacement(os.Getenv)
	case nativeSeedOperation:
		authorization = authorizeNativeSeed(os.Getenv)
	case nativeRestoreOperation:
		authorization = authorizeNativeRestore(os.Getenv)
	case nativeRestoreResumeOperation:
		_, authorization = nativeRestoreResumeRun(os.Getenv)
	case nativeReattachmentOperation:
		_, _, authorization = authorizeNativeReattachment(os.Getenv)
	case nativeRestoreReclaimOperation, nativeRestoreReclaimResume:
		_, authorization = authorizedNativeRestoreReclaimRun(os.Getenv)
	case "inventory-replicas":
		authorization = authorizeInventory(os.Getenv, target)
	case "inspect-host-memory":
		authorization = authorizeHostMemory(os.Getenv, target)
	case "reboot-host-for-hugepages":
		authorization = authorizeHostReboot(os.Getenv, target)
	case "observe-database":
		authorization = authorizeCNPGObservation(os.Getenv)
	case observeCNPGStreamOperation:
		authorization = authorizeCNPGStreamObservation(os.Getenv)
	case observeCNPGStreamingRecoveryOperation:
		authorization = authorizeCNPGStreamingRecoveryObservation(os.Getenv)
	case copyCNPGStreamingRecoveryOperation:
		_, _, authorization = authorizeCNPGStreamingRecoveryCopy(os.Getenv)
	case retireUnstartedCNPGStreamOperation:
		_, authorization = authorizeCNPGUnstartedRecovery(os.Getenv)
	case observeCorootKeeperOperation:
		authorization = authorizeCorootKeeperObservation(os.Getenv)
	case observeCorootClickHouseOperation:
		authorization = authorizeCorootClickHouseObservation(os.Getenv)
	case observeCorootPrometheusOperation:
		authorization = authorizeCorootPrometheusObservation(os.Getenv)
	case corootPrometheusStageOperation:
		_, _, authorization = authorizeCorootPrometheusStage(os.Getenv)
	case observeCorootPrometheusReplayOperation:
		authorization = authorizeCorootPrometheusReplayObservation(os.Getenv)
	case observeActualBudgetOffsiteOperation:
		authorization = authorizeActualBudgetOffsiteObservation(os.Getenv)
	case actualBudgetOffsiteReplayOperation:
		_, authorization = authorizeActualBudgetOffsiteReplay(os.Getenv)
	case recoverActualBudgetOffsiteOperation:
		_, authorization = authorizeActualBudgetOffsiteRecovery(os.Getenv)
	case recoverCorootPrometheusReplayOperation:
		_, authorization = authorizeCorootPrometheusReplayRecovery(os.Getenv)
	case corootPrometheusReplayOperation:
		_, authorization = authorizeCorootPrometheusReplay(os.Getenv)
	case observeCorootApplicationOperation:
		authorization = authorizeCorootApplicationObservation(os.Getenv)
	case observeSPIREOrphan, retireSPIREOrphan:
		_, authorization = authorizeSPIREOrphan(os.Getenv, operation)
	case observeAbsentProviderOperation, retireAbsentProviderOperation:
		_, _, authorization = authorizeAbsentProviderMetadata(os.Getenv, operation)
	case observeRetainedOpenBaoSnapshot:
		_, authorization = authorizeRetainedOpenBaoSnapshot(os.Getenv)
	case fleetDMMySQLObservationOperation:
		authorization = authorizeFleetDMMySQLObservation(os.Getenv)
	case rustFSObserveOperation:
		authorization = authorizeRustFSObservation(os.Getenv)
	case rustFSStageOperation:
		_, authorization = authorizeRustFSStage(os.Getenv)
	case rustFSCopyOperation, rustFSResumeOperation, rustFSRestoreOperation:
		_, authorization = authorizeRustFSCopy(os.Getenv)
	case rustFSAdoptionOperation:
		_, authorization = authorizeRustFSAdoption(os.Getenv)
	case rustFSReplayObserveOperation, rustFSReplayOperation:
		_, authorization = authorizeRustFSReplay(os.Getenv, operation)
	case rustFSReplayRecoveryOperation:
		_, authorization = authorizeRustFSReplayRecovery(os.Getenv)
	case observeLaneStoreOperation, backupLaneStoreOperation:
		_, authorization = authorizeLaneStoreBackup(os.Getenv, operation)
	case observeOpenBaoAuditArchiveOperation:
		authorization = authorizeOpenBaoAuditArchiveObservation(os.Getenv)
	case observeOpenBaoAuditBackupOperation:
		_, authorization = authorizeOpenBaoAuditBackupObservation(os.Getenv)
	case backupOpenBaoAuditOperation:
		_, authorization = authorizeOpenBaoAuditBackup(os.Getenv)
	case recordKubescapeWitnessOperation:
		_, authorization = authorizeKubescapeWitnessCapture(os.Getenv)
	case observeKubescapeReplayOperation, kubescapeReplayRestoreOperation:
		_, authorization = authorizeKubescapeReplayDispatch(os.Getenv)
	case observeKubescapeResumeOperation, resumeKubescapeReplayOperation:
		_, _, authorization = authorizeKubescapeReplayResume(os.Getenv)
	case observeOpenBaoAuditReplayOperation:
		_, _, authorization = authorizeOpenBaoAuditReplayObservation(os.Getenv)
	case replayOpenBaoAuditOperation:
		_, authorization = authorizeOpenBaoAuditReplay(os.Getenv)
	case recoverOpenBaoAuditReplayOperation:
		_, authorization = authorizeOpenBaoAuditReplayRecovery(os.Getenv)
	case fleetDMStageOperation:
		_, authorization = authorizeFleetDMStage(os.Getenv)
	case fleetDMCutoverOperation, fleetDMResumeOperation, fleetDMRestoreOperation:
		_, authorization = authorizeFleetDMCutover(os.Getenv, operation)
	case fleetDMTemplateAdoptOperation, fleetDMTemplateResumeOperation:
		_, authorization = authorizeFleetDMTemplateAdoption(os.Getenv, operation)
	case fleetDMTemplateHandbackOperation:
		_, authorization = authorizeFleetDMTemplateHandback(os.Getenv)
	case corootClickHouseStageOperation:
		_, _, authorization = authorizeCorootClickHouseStage(os.Getenv)
	case corootClickHouseStageArchiveOperation:
		_, authorization = authorizeCorootClickHouseStageArchive(os.Getenv)
	case corootClickHouseCutoverOperation, corootClickHouseResumeOperation, corootClickHouseRollbackOperation:
		_, authorization = authorizeCorootClickHouseCutover(os.Getenv)
	case corootApplicationStageOperation, corootApplicationRecoverStage:
		_, _, authorization = authorizeCorootApplicationStage(os.Getenv, operation)
	case corootClickHouseExpandOperation:
		_, authorization = authorizeCorootClickHouseExpansion(os.Getenv)
	case corootClickHouseExpansionObservation:
		authorization = authorizeCorootClickHouseExpansionObservation(os.Getenv)
	case signInCopyOperation:
		_, _, authorization = authorizeSignInCopy(os.Getenv)
	case corootKeeperCutoverOperation:
		_, authorization = authorizeCorootKeeperCutover(os.Getenv)
	case transferCorootKeeperOperation:
		_, authorization = authorizeCorootKeeperOperation(os.Getenv, operation)
	case observeKeeperTemplateOperation, adoptKeeperTemplateOperation:
		_, authorization = authorizeKeeperTemplate(os.Getenv, operation)
	case observeKeeperStageOperation:
		_, authorization = authorizeKeeperStageObservation(os.Getenv)
	case openBaoPairOperation:
		_, _, authorization = authorizeOpenBaoPair(os.Getenv)
	case openBaoPairResumeOperation:
		_, _, authorization = authorizeOpenBaoPairResume(os.Getenv)
	case openBaoStageRetirementOperation:
		_, authorization = authorizeOpenBaoStageRetirement(os.Getenv)
	case cnpgArchiveProofOperation:
		authorization = authorizeCNPGArchiveProof(os.Getenv)
	case observeCNPGProofRetirementOperation, retireCNPGProofOperation:
		_, _, authorization = authorizeCNPGProofRetirement(os.Getenv, operation)
	case umamiArchiveIsolationResumeOperation:
		_, authorization = authorizeUmamiArchiveIsolationResume(os.Getenv)
	case umamiArchiveDataResumeOperation:
		_, authorization = authorizeUmamiArchiveDataResume(os.Getenv)
	case umamiStandbyObservationOperation:
		_, _, authorization = authorizeUmamiStandbyObservation(os.Getenv)
	case observeCNPGV1StandbyOperation, replaceCNPGV1StandbyOperation, resumeCNPGV1StandbyOperation, recoverCNPGV1StandbyOperation, switchCNPGPrimaryOperation,
		returnCNPGPrimaryOperation:
		_, authorization = authorizeCNPGStreamingCutover(os.Getenv, operation)
	case providerCNPGStandbyObservation:
		_, authorization = authorizeProviderCNPGStandby(os.Getenv)
	case replaceProviderCNPGStandbyOperation, resumeProviderCNPGStandbyOperation, recoverProviderCNPGStandbyOperation, providerV2SwitchoverOperation:
		_, authorization = authorizeProviderCNPGReplacement(os.Getenv, operation)
	case umamiStandbyReplacementOperation, umamiV2SwitchoverOperation:
		_, _, authorization = authorizeUmamiStandbyTarget(os.Getenv, operation)
	case weddingV2SwitchoverOperation:
		_, _, authorization = authorizeCNPGStandbyTarget(os.Getenv, operation, weddingStandbySource.Name)
	case resumeUmamiStandbyOperation:
		_, authorization = authorizeUmamiStandbyResume(os.Getenv)
	case recoverUmamiStandbyNameOperation:
		_, authorization = authorizeUmamiStandbyNameRecovery(os.Getenv)
	case replaceWeddingStandbyOperation, resumeWeddingStandbyOperation, recoverWeddingStandbyOperation:
		_, authorization = authorizeWeddingStandbyOperation(os.Getenv, operation)
	case "repair-v1-reservation":
		authorization = authorizeV1ReservationRepair(os.Getenv, target)
	case "reserve-v1-scratch":
		authorization = authorizeV1ScratchHeadroom(os.Getenv, target)
	case "reserve-v1-backup-scratch":
		authorization = authorizeV1BackupHeadroom(os.Getenv)
	case prepareActualBudgetScratch, retireActualBudgetScratch:
		_, authorization = authorizeActualBudgetScratch(os.Getenv)
	case actualBudgetBackupOperation:
		authorization = authorizeActualBudgetBackup(os.Getenv)
	case actualBudgetRestoreOperation, actualBudgetRestoreResume, actualBudgetRestoreRetry:
		_, authorization = authorizeActualBudgetRestore(os.Getenv)
	case observeActualBudgetResidualOperation:
		_, _, authorization = authorizeActualBudgetResidualObservation(os.Getenv)
	case detachedV1SourceOperation:
		detachedVolume, authorization = authorizeDetachedV1Source(os.Getenv)
	case detachedV1SnapshotOperation, detachedV1ReplicaSnapshotOperation:
		detachedVolume, detachedSnapshot, authorization = authorizeDetachedV1Snapshot(os.Getenv)
	case releasedV1ArchiveOperation, releasedV1DatabaseArchiveOperation:
		_, authorization = authorizeReleasedV1Archive(os.Getenv)
	case retainV1SourceOperation:
		authorization = authorizeV1SourceRetention(os.Getenv)
	case retainProviderSourceOperation:
		authorization = authorizeProviderSourceRetention(os.Getenv)
	case "inventory-storage-root":
		authorization = authorizeStorageRoot(os.Getenv, target)
	case "inventory-storage-layout":
		authorization = authorizeStorageLayout(os.Getenv, target)
	case "inventory-provider-volume-footprint":
		authorization = authorizeProviderVolumeFootprint(os.Getenv)
	case runtimeInventoryOperation:
		authorization = authorizeRuntimeInventory(os.Getenv)
	case observeElasticEvacuationOperation:
		_, authorization = authorizeElasticEvacuationObservation(os.Getenv)
	case observeElasticEnrollmentOperation, recordElasticServiceBaselineOperation:
		_, authorization = authorizeElasticStorageObservation(os.Getenv, operation)
	default:
		authorization = authorizeRefresh(os.Getenv)
	}
	if authorization != nil {
		fmt.Fprintln(os.Stderr, authorization)
		os.Exit(1)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 110*time.Minute)
	defer cancel()
	if operation == observeKeeperStageOperation {
		input, err := authorizeKeeperStageObservation(os.Getenv)
		var digest string
		if err == nil {
			reader := client{context: "admin@prod", run: keeperStageReadCommand(input)}
			digest, err = observeUnwrittenKeeperStage(ctx, reader, input, os.Getenv("GITHUB_SHA"))
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Printf("COROOT_KEEPER_PRECOPY_STAGE=VERIFIED detached=true scope=%s writes=0\n", digest)
		return
	}
	if operation == recordKubescapeWitnessOperation {
		if err := dispatchKubescapeWitnessCapture(ctx, os.Getenv); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if operation == observeActualBudgetResidualOperation {
		receipt, err := observeActualBudgetResidual(ctx, os.Getenv)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println(receipt)
		return
	}
	if operation == recordElasticServiceBaselineOperation {
		target, err := authorizeElasticStorageObservation(os.Getenv, operation)
		var recorded bool
		if err == nil {
			recorded, err = runElasticServiceBaseline(ctx, target, os.Getenv("GITHUB_SHA"), os.Getenv("HCLOUD_TOKEN"))
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "Elastic service baseline held:", err)
			os.Exit(1)
		}
		fmt.Printf("ELASTIC_V2_SERVICE_BASELINE=VERIFIED updated=%t providerProtection=RETAINED\n", recorded)
		return
	}
	if operation == observeElasticEnrollmentOperation {
		target, err := authorizeElasticStorageObservation(os.Getenv, operation)
		if err == nil {
			err = runElasticEnrollmentObservation(ctx, target, os.Getenv("GITHUB_SHA"), os.Getenv("HCLOUD_TOKEN"))
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "Elastic V2 enrollment observation held:", err)
			os.Exit(1)
		}
		fmt.Println("ELASTIC_V2_ENROLLMENT=VERIFIED localRaw=true providerProtected=true writes=0")
		return
	}
	if operation == observeElasticEvacuationOperation {
		target, err := authorizeElasticEvacuationObservation(os.Getenv)
		if err == nil {
			err = runElasticEvacuationObservation(ctx, target, os.Getenv("GITHUB_SHA"), os.Getenv("HCLOUD_TOKEN"))
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "Elastic V2 evacuation observation held:", err)
			os.Exit(1)
		}
		fmt.Println("ELASTIC_V2_EVACUATION=VERIFIED providerProtection=RETAINED writes=0")
		return
	}
	if operation == observeCNPGProofRetirementOperation || operation == retireCNPGProofOperation {
		target, digest, err := authorizeCNPGProofRetirement(os.Getenv, operation)
		if err == nil {
			source, run := os.Getenv("GITHUB_SHA"), os.Getenv("GITHUB_RUN_ID")
			if operation == observeCNPGProofRetirementOperation {
				c := client{run: cnpgProofRetirementReadCommand, context: "admin@prod"}
				var phase string
				digest, phase, err = observeCNPGProofRetirement(ctx, c, target, os.Getenv("LONGHORN_CNPG_PROOF_OBSERVATION_SOURCE"), run)
				if err == nil {
					fmt.Printf("CNPG_PROOF_RETIREMENT=OBSERVED database=%s phase=%s digest=%s writes=0\n", target, phase, digest)
					return
				}
			} else {
				c := client{run: execute, context: "admin@prod"}
				err = runCNPGProofRetirement(ctx, c, target, digest, source, run)
				if err == nil {
					fmt.Printf("CNPG_PROOF_RETIREMENT=VERIFIED database=%s recoveredVolumesRemoved=1 servingArchive=VERIFIED originalProof=PRESERVED\n", target)
					return
				}
			}
		}
		fmt.Fprintln(os.Stderr, "Database recovery proof retirement held:", err)
		os.Exit(1)
	}
	if operation == detachedV1SourceOperation {
		c := client{run: detachedV1SourceReadCommand, context: "admin@prod"}
		receipt, err := c.observeDetachedV1Source(ctx, os.Getenv("GITHUB_SHA"), detachedVolume)
		if err != nil {
			fmt.Fprintln(os.Stderr, "Detached V1 source qualification held")
			os.Exit(1)
		}
		fmt.Printf("DETACHED_V1_SOURCE=VERIFIED phase=%s bytes=%d digest=%s writes=0\n", receipt.Phase, receipt.Bytes, receipt.Digest)
		return
	}
	if operation == detachedV1SnapshotOperation || operation == detachedV1ReplicaSnapshotOperation {
		c := client{run: detachedV1SourceReadCommand, context: "admin@prod"}
		replicaSnapshot := operation == detachedV1ReplicaSnapshotOperation
		receipt, err := c.observeDetachedV1Snapshot(ctx, os.Getenv("GITHUB_SHA"), detachedVolume, detachedSnapshot, replicaSnapshot)
		if err != nil {
			reason := "unverified snapshot metadata"
			if errors.Is(err, errDetachedV1SnapshotDeleting) {
				reason = "snapshot pending deletion"
			}
			fmt.Fprintln(os.Stderr, "Detached V1 snapshot qualification held:", reason)
			os.Exit(1)
		}
		if replicaSnapshot {
			fmt.Printf("DETACHED_V1_REPLICA_SNAPSHOT=OBSERVED phase=%s bytes=%d encrypted=%t copies=%d layers=%d digest=%s writes=0\n",
				receipt.Phase, receipt.Bytes, receipt.Encrypted, receipt.Replicas, receipt.Layers, receipt.Digest)
			return
		}
		fmt.Printf("DETACHED_V1_SNAPSHOT=OBSERVED phase=%s bytes=%d encrypted=%t digest=%s writes=0\n",
			receipt.Phase, receipt.Bytes, receipt.Encrypted, receipt.Digest)
		return
	}
	if operation == prepareActualBudgetScratch || operation == retireActualBudgetScratch {
		confirmation, err := authorizeActualBudgetScratch(os.Getenv)
		if err == nil {
			err = runActualBudgetScratch(ctx, client{run: execute, context: "admin@prod"}, operation,
				os.Getenv("GITHUB_SHA"), os.Getenv("GITHUB_RUN_ID"), confirmation)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "Actual Budget staging reservation held:", err)
			os.Exit(1)
		}
		fmt.Println("ACTUAL_BUDGET_BACKUP_SCRATCH=VERIFIED")
		return
	}
	if operation == actualBudgetBackupOperation {
		digest := os.Getenv("LONGHORN_V2_CONFIRM")[len(actualBudgetBackupOperation)+1:]
		if err := runActualBudgetBackup(ctx, client{run: execute, context: "admin@prod"}, os.Getenv("GITHUB_SHA"), os.Getenv("GITHUB_RUN_ID"), digest); err != nil {
			fmt.Fprintln(os.Stderr, "Actual Budget archive held:", err)
			os.Exit(1)
		}
		fmt.Println("ACTUAL_BUDGET_V1_BACKUP=VERIFIED transfer=KOPIA sourceBinding=UNCHANGED restore=UNVERIFIED")
		return
	}
	if operation == nativeSeedOperation {
		if err := runNativeSeed(ctx, client{run: execute, context: "admin@prod", nativeSeed: true}, os.Getenv("GITHUB_SHA"), os.Getenv("GITHUB_RUN_ID")); err != nil {
			fmt.Fprintln(os.Stderr, "Disposable canary source held:", err)
			fmt.Fprintln(os.Stderr, "Preserve its journal and assets for explicit recovery; no V2 restore or migration is accepted.")
			os.Exit(1)
		}
		fmt.Println("LONGHORN_NATIVE_SEED=SOURCE_CLEANED transfer=KOPIA v2Restore=UNVERIFIED reattachment=UNVERIFIED migration=UNVERIFIED")
		return
	}
	if operation == observeCorootApplicationOperation {
		receipt, err := runCorootApplicationObservation(ctx, os.Getenv("GITHUB_SHA"), os.Getenv("HCLOUD_TOKEN"))
		if err != nil {
			fmt.Fprintln(os.Stderr, "Coroot application storage observation held:", err)
			os.Exit(1)
		}
		fmt.Printf("COROOT_APPLICATION_V2_SOURCE=VERIFIED members=2 providerDisks=2 destinationGiB=10 scope=%s writes=0\n", receipt.Source)
		for ordinal, confirmation := range receipt.Recovery {
			if confirmation != "" {
				fmt.Printf("COROOT_APPLICATION_V2_PROBE_RECOVERY=AVAILABLE ordinal=%d confirmation=%s writes=0\n", ordinal, confirmation)
			}
		}
		return
	}
	if operation == runtimeInventoryOperation {
		receipt, err := observeRuntimeInventory(ctx, client{run: runtimeInventoryReadCommand, context: "admin@prod"}, os.Getenv("LONGHORN_RUNTIME_INVENTORY_SOURCE"))
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Printf("LONGHORN_RUNTIME_INVENTORY=OBSERVED kubernetesNodes=%d storageNodes=%d pods=%d instanceManagers=%d v1Volumes=%d v2Volumes=%d default=%s epochSHA256=%s declaredOverlap=%s overlapNodes=%d adoption=UNVERIFIED headroom=UNVERIFIED writes=0\n", receipt.KubernetesNodes, receipt.Nodes, receipt.Pods, receipt.InstanceManagers, receipt.V1Volumes, receipt.V2Volumes, receipt.Default, receipt.EpochSHA, receipt.DeclaredOverlap, receipt.OverlapNodes)
		return
	}
	if operation == "inventory-provider-volume-footprint" {
		receipt, err := observeProviderVolumeFootprint(ctx, client{run: providerFootprintReadCommand, context: "admin@prod"}, os.Getenv("GITHUB_SHA"))
		if err != nil {
			fmt.Fprintln(os.Stderr, "Provider volume footprint held:", err)
			os.Exit(1)
		}
		fmt.Printf("LONGHORN_PROVIDER_VOLUME_FOOTPRINT=OBSERVED claims=%d measured=%d unmeasured=%d requestedGiBUpper=%d measuredUsedGiBUpper=%d unmeasuredRequestedGiBUpper=%d\n",
			receipt.Claims, receipt.Measured, receipt.Unmeasured, providerUsageGiBUpper(receipt.RequestedBytes),
			providerUsageGiBUpper(receipt.MeasuredUsedBytes), providerUsageGiBUpper(receipt.UnmeasuredRequestedBytes))
		return
	}
	if operation == "observe-database" {
		observationContext, stop := context.WithTimeout(ctx, 5*time.Minute)
		defer stop()
		observation, err := observeServingCNPGMigration(observationContext, client{run: execute, context: "admin@prod"}, os.Getenv("LONGHORN_V2_DATABASE"), os.Getenv("GITHUB_SHA"))
		if err != nil {
			fmt.Fprintln(os.Stderr, "Database migration observation held:", err)
			os.Exit(1)
		}
		fmt.Printf("CNPG_MIGRATION_OBSERVATION=PASS databases=1 instances=%d writes=0\n", len(observation.States))
		return
	}
	if operation == "repair-v1-reservation" {
		if err := repairV1Reservation(ctx, client{run: execute, context: "admin@prod"}, os.Getenv("GITHUB_SHA")); err != nil {
			fmt.Fprintln(os.Stderr, "V1 reservation repair held:", err)
			os.Exit(1)
		}
		return
	}
	if operation == "reserve-v1-scratch" {
		if err := reserveV1ScratchHeadroom(ctx, client{run: execute, context: "admin@prod"}, os.Getenv("GITHUB_SHA")); err != nil {
			fmt.Fprintln(os.Stderr, "V1 scratch reservation held:", err)
			os.Exit(1)
		}
		return
	}
	if operation == "reserve-v1-backup-scratch" {
		if err := reserveV1BackupHeadroom(ctx, client{run: execute, context: "admin@prod"}, os.Getenv("GITHUB_SHA")); err != nil {
			fmt.Fprintln(os.Stderr, "V1 backup staging reservation held:", err)
			os.Exit(1)
		}
		return
	}
	if operation == retainV1SourceOperation || operation == retainProviderSourceOperation {
		retain := retainV1Source
		if operation == retainProviderSourceOperation {
			retain = retainProviderSource
		}
		if err := retain(ctx, client{run: execute, context: "admin@prod"}, os.Getenv("GITHUB_SHA"), os.Getenv("LONGHORN_V2_CONFIRM")); err != nil {
			fmt.Fprintln(os.Stderr, "Source retention held:", err)
			os.Exit(1)
		}
		return
	}
	if operation == "inventory-storage-layout" {
		if err := runStorageLayoutInventory(ctx, target, os.Getenv("GITHUB_SHA"), os.Getenv("GITHUB_RUN_ID")); err != nil {
			fmt.Fprintln(os.Stderr, inventoryFailureMessage(err))
			os.Exit(1)
		}
		return
	}
	if operation == "inspect-host-memory" {
		if err := runHostMemory(ctx, target, os.Getenv("GITHUB_SHA"), os.Getenv("GITHUB_RUN_ID")); err != nil {
			fmt.Fprintln(os.Stderr, inventoryFailureMessage(err))
			os.Exit(1)
		}
		return
	}
	if operation == "inventory-storage-root" {
		if err := runStorageRootInventory(ctx, target, os.Getenv("GITHUB_SHA"), os.Getenv("GITHUB_RUN_ID")); err != nil {
			fmt.Fprintln(os.Stderr, inventoryFailureMessage(err))
			os.Exit(1)
		}
		return
	}
	if operation == "inventory-replicas" {
		if err := runReplicaInventory(ctx, target, os.Getenv("GITHUB_SHA"), os.Getenv("GITHUB_RUN_ID")); err != nil {
			fmt.Fprintln(os.Stderr, inventoryFailureMessage(err))
			os.Exit(1)
		}
		return
	}
	if operation == recoverUnstartedV1Operation {
		if err := recoverUnstartedV1Benchmark(ctx, client{run: execute, context: "admin@prod"}, os.Getenv("GITHUB_SHA"), os.Getenv("GITHUB_RUN_ID")); err != nil {
			fmt.Fprintln(os.Stderr, "Unstarted V1 benchmark recovery held:", err)
			os.Exit(1)
		}
		fmt.Println("LONGHORN_V1_UNSTARTED_RECOVERY=COMPLETE")
		return
	}
	if operation == recoverBoundV1Operation {
		original := strings.TrimPrefix(os.Getenv("LONGHORN_V2_CONFIRM"), recoverBoundV1Confirmation)
		if err := recoverBoundV1Benchmark(ctx, client{run: execute, context: "admin@prod"}, os.Getenv("GITHUB_SHA"), os.Getenv("GITHUB_RUN_ID"), original); err != nil {
			fmt.Fprintln(os.Stderr, "Bound V1 benchmark recovery held:", err)
			os.Exit(1)
		}
		fmt.Println("LONGHORN_V1_BOUND_RECOVERY=COMPLETE")
		return
	}
	if operation == "benchmark-v1" || operation == "benchmark-v2" {
		if err := runBenchmark(ctx, client{run: execute, context: "admin@prod"}, os.Getenv("GITHUB_SHA"), os.Getenv("GITHUB_RUN_ID"), operation[len("benchmark-"):]); err != nil {
			fmt.Fprintln(os.Stderr, "Storage benchmark held:", err)
			fmt.Fprintln(os.Stderr, "Preserve its journal and scratch resources for explicit recovery; no baseline is accepted.")
			os.Exit(1)
		}
		return
	}
	config, err := os.ReadFile("ksail.prod.yaml")
	if err != nil {
		fmt.Fprintln(os.Stderr, "Reviewed capacity configuration is unreadable.")
		os.Exit(1)
	}
	if operation == nativeRestoreOperation || operation == nativeRestoreResumeOperation || operation == nativeReattachmentOperation {
		c := client{run: execute, context: "admin@prod"}
		switch operation {
		case nativeReattachmentOperation:
			err = resumeNativeReattachment(ctx, c, config)
		case nativeRestoreResumeOperation:
			err = resumeNativeRestore(ctx, c, config)
		default:
			err = runNativeRestore(ctx, c, os.Getenv("GITHUB_SHA"), os.Getenv("GITHUB_RUN_ID"), config)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "Disposable V2 restore held:", err)
			fmt.Fprintln(os.Stderr, "Preserve the seed, restore journal and its assets for explicit recovery.")
			os.Exit(1)
		}
		fmt.Println("LONGHORN_NATIVE_RESTORE=VERIFIED transfer=KOPIA engine=v2 reattachment=VERIFIED migration=UNVERIFIED")
		return
	}
	if operation == nativeRestoreReclaimOperation || operation == nativeRestoreReclaimResume {
		if err := runNativeRestoreReclaim(ctx, client{run: execute, context: "admin@prod"}, config); err != nil {
			fmt.Fprintln(os.Stderr, "Disposable V2 reclaim held:", err)
			fmt.Fprintln(os.Stderr, "Preserve the reclaim journal and any confirmed admission policies for explicit recovery.")
			os.Exit(1)
		}
		fmt.Println("LONGHORN_NATIVE_RESTORE_RECLAIM=COMPLETE engine=v2 sourceBackup=RETAINED")
		return
	}
	pools, err := configuredMigrationPools(config)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if operation == observeKubescapeReplayOperation || operation == kubescapeReplayRestoreOperation {
		if err := dispatchKubescapeReplay(ctx, os.Getenv, pools); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if operation == observeKubescapeResumeOperation || operation == resumeKubescapeReplayOperation {
		if err := dispatchKubescapeReplayResume(ctx, os.Getenv, pools); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if operation == stageHistoricalRootOperation || operation == publishHistoricalRootOperation ||
		operation == backupHistoricalRootOperation || operation == restoreHistoricalRootOperation {
		input, _ := authorizeHistoricalRootArchive(os.Getenv, operation)
		c := client{run: execute, context: "admin@prod", inventoryPools: pools}
		run, source := os.Getenv("GITHUB_RUN_ID"), os.Getenv("GITHUB_SHA")
		switch operation {
		case stageHistoricalRootOperation:
			err = runHistoricalRootArchive(ctx, c, run, source, input)
		case publishHistoricalRootOperation:
			err = runHistoricalRootPublication(ctx, c, run, source, input)
		case backupHistoricalRootOperation:
			err = runHistoricalRootBackup(ctx, c, run, source, input)
		case restoreHistoricalRootOperation:
			err = runHistoricalRootRestore(ctx, c, run, source, input)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if operation == observeCNPGStreamOperation {
		c := client{run: execute, context: "admin@prod"}
		binding, err := resolveCNPGStreamSource(ctx, c, os.Getenv("LONGHORN_V2_DATABASE"), os.Getenv("GITHUB_SHA"))
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		role := "primary"
		if binding.State.InRecovery {
			role = "standby"
		}
		fmt.Printf("CNPG_STREAM_SOURCE=VERIFIED role=%s tlsRefs=BOUND tlsHandshake=VERIFIED walSenders=AVAILABLE storage=BOUND writes=0\n", role)
		return
	}
	if operation == observeCNPGStreamingRecoveryOperation {
		c := client{run: execute, context: "admin@prod"}
		source, err := verifiedCNPGStreamingExecutionSource(ctx, c, os.Getenv)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		binding, err := readCNPGStreamingRecoverySource(ctx, c, os.Getenv("LONGHORN_V2_DATABASE"), source)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		confirmation, err := cnpgStreamingRecoveryScope(binding)
		if err != nil {
			fmt.Fprintln(os.Stderr, "the current streaming source scope could not be encoded")
			os.Exit(1)
		}
		fmt.Printf("CNPG_STREAM_RECOVERY_SOURCE=VERIFIED engine=v2 role=standby tls=VERIFIED prerequisites=VERIFIED confirmation=%s writes=0\n", confirmation)
		return
	}
	if operation == copyCNPGStreamingRecoveryOperation {
		confirmation, node, _ := authorizeCNPGStreamingRecoveryCopy(os.Getenv)
		c := client{run: execute, context: "admin@prod", inventoryPools: pools}
		source, err := verifiedCNPGStreamingExecutionSource(ctx, c, os.Getenv)
		if err == nil {
			err = copyCNPGStreamingRecovery(ctx, c, os.Getenv("LONGHORN_V2_DATABASE"), os.Getenv("GITHUB_RUN_ID"), source,
				os.Getenv("GITHUB_SHA"), confirmation, node)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println("CNPG_STREAM_RECOVERY=VERIFIED engine=v2 backup=RETAINED manifest=VERIFIED wal=REPLAYED addresses=ISOLATED originalClaims=UNCHANGED")
		return
	}
	if operation == retireUnstartedCNPGStreamOperation {
		prior, _ := authorizeCNPGUnstartedRecovery(os.Getenv)
		c := client{run: execute, context: "admin@prod"}
		source, err := verifiedCNPGStreamingExecutionSource(ctx, c, os.Getenv)
		if err == nil {
			err = retireUnstartedCNPGStreamingRecovery(ctx, c, source, os.Getenv("GITHUB_RUN_ID"), prior)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Printf("CNPG_STREAM_UNSTARTED=RETIRED originalRun=%s copy=NEVER_STARTED scratchVolume=RETAINED_IF_MADE originalClaims=UNCHANGED\n", prior.run)
		return
	}
	if operation == observeCorootKeeperOperation {
		c := client{run: execute, context: "admin@prod", inventoryPools: pools}
		receipt, err := observeCorootKeeperQuorum(ctx, c, os.Getenv("GITHUB_SHA"), os.Getenv("GITHUB_RUN_ID"))
		if err != nil {
			fmt.Fprintln(os.Stderr, "Coroot Keeper observation held:", err)
			os.Exit(1)
		}
		fmt.Println("COROOT_KEEPER_QUORUM=VERIFIED members=3 syncedFollowers=2 disruptionBudget=VERIFIED writes=0")
		for i, member := range receipt.Members {
			if !member.Leader && receipt.Disks[i].Digest != "" {
				fmt.Printf("COROOT_KEEPER_FOLLOWER=QUALIFIED ordinal=%d digest=%s\n", i, receipt.Disks[i].Digest)
			}
		}
		return
	}
	if operation == observeSPIREOrphan || operation == retireSPIREOrphan {
		confirmation, _ := authorizeSPIREOrphan(os.Getenv, operation)
		c := client{run: execute, context: "admin@prod"}
		digest, retired, err := runSPIREOrphan(ctx, c, nil, os.Getenv("HCLOUD_TOKEN"), os.Getenv("GITHUB_SHA"), operation, confirmation)
		if err != nil {
			fmt.Fprintln(os.Stderr, "Orphaned SPIRE storage verification held")
			os.Exit(1)
		}
		if operation == observeSPIREOrphan {
			fmt.Printf("SPIRE_ORPHAN=VERIFIED provider=ABSENT retainedPV=VERIFIED claimAbsent=%t writes=0 confirmation=%s\n", retired, digest)
		} else {
			fmt.Printf("SPIRE_ORPHAN=RETIRED provider=ABSENT retainedPV=VERIFIED claimAbsent=%t\n", retired)
		}
		return
	}
	if operation == observeAbsentProviderOperation || operation == retireAbsentProviderOperation {
		c := client{run: execute, context: "admin@prod"}
		receipt, err := dispatchAbsentProviderMetadata(ctx, c, os.Getenv, operation)
		if err != nil {
			fmt.Fprintln(os.Stderr, "Absent provider metadata verification held")
			os.Exit(1)
		}
		fmt.Println(receipt)
		return
	}
	if operation == observeRetainedOpenBaoSnapshot {
		c := client{run: execute, context: "admin@prod"}
		receipt, err := observeRetainedOpenBaoSnapshotMetadata(ctx, c, os.Getenv)
		if err != nil {
			fmt.Fprintln(os.Stderr, "Retained OpenBao snapshot verification held")
			os.Exit(1)
		}
		fmt.Println(receipt)
		return
	}
	if operation == observeCorootClickHouseOperation {
		c := client{run: execute, context: "admin@prod", inventoryPools: pools}
		receipt, err := observeCorootClickHouse(ctx, c, os.Getenv("GITHUB_SHA"))
		if err != nil {
			fmt.Fprintln(os.Stderr, "Coroot ClickHouse observation held:", err)
			os.Exit(1)
		}
		fmt.Printf("COROOT_CLICKHOUSE_STORAGE=VERIFIED members=2 providerVolumes=%d tables=%d replicated=%d local=%d views=%d maxReplicaDelaySeconds=%d writes=0\n",
			receipt.ProviderVolumes, receipt.Tables, receipt.Replicated, receipt.Local, receipt.Views, receipt.MaxReplicaDelaySeconds)
		for ordinal, confirmation := range receipt.CopyConfirmation {
			if confirmation != "" {
				fmt.Printf("COROOT_CLICKHOUSE_COPY_SCOPE ordinal=%d confirmation=%s\n", ordinal, confirmation)
			}
		}
		return
	}
	if operation == observeCorootPrometheusOperation {
		c := client{run: execute, context: "admin@prod"}
		history, confirmation, err := observeCorootPrometheus(ctx, c, os.Getenv("GITHUB_SHA"), time.Now())
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Printf("COROOT_PROMETHEUS_SOURCE=VERIFIED storage=RETAINED history=READ at=%d historyDigest=%s writes=0 confirmation=%s\n",
			history.Time, history.Digest, confirmation)
		return
	}
	if operation == corootPrometheusStageOperation {
		at, confirmation, err := authorizeCorootPrometheusStage(os.Getenv)
		if err == nil {
			c := client{run: execute, context: "admin@prod", inventoryPools: pools}
			err = runCorootPrometheusStage(ctx, c, os.Getenv("GITHUB_RUN_ID"), os.Getenv("GITHUB_SHA"), at, confirmation)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println("PROMETHEUS_V2_STAGE=VERIFIED size=20Gi replicaDomains=3 original=UNCHANGED")
		return
	}
	if operation == observeCorootPrometheusReplayOperation {
		c := client{run: corootPrometheusReplayReadCommand, context: "admin@prod"}
		_, digest, err := c.observeCorootPrometheusReplay(ctx, os.Getenv("GITHUB_SHA"))
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Printf("PROMETHEUS_OFFSITE_SOURCE=VERIFIED confirmation=%s:%s writes=0\n", corootPrometheusReplayOperation, digest)
		return
	}
	if operation == observeActualBudgetOffsiteOperation {
		c := client{run: actualBudgetOffsiteReadCommand, context: "admin@prod"}
		_, digest, err := c.observeActualBudgetOffsiteReplay(ctx, os.Getenv("GITHUB_SHA"))
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Printf("ACTUAL_BUDGET_OFFSITE_SOURCE=VERIFIED confirmation=%s:%s writes=0\n", actualBudgetOffsiteReplayOperation, digest)
		return
	}
	if operation == actualBudgetOffsiteReplayOperation {
		confirmation, _ := authorizeActualBudgetOffsiteReplay(os.Getenv)
		c := client{run: execute, context: "admin@prod", inventoryPools: pools}
		digest, err := runActualBudgetOffsiteReplay(ctx, c, os.Getenv("GITHUB_RUN_ID"), os.Getenv("GITHUB_SHA"),
			os.Getenv("LONGHORN_ACTUAL_BUDGET_REPLAY_ARTIFACT"), confirmation)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Printf("ACTUAL_BUDGET_V2_OFFSITE_REPLAY=VERIFIED content=VERIFIED replicaDomains=3 scratch=RETIRED original=SERVING journalDigest=%s\n", digest)
		return
	}
	if operation == recoverActualBudgetOffsiteOperation {
		c := client{run: execute, context: "admin@prod"}
		digest, err := recoverActualBudgetOffsite(ctx, c, os.Getenv("LONGHORN_ACTUAL_BUDGET_REPLAY_ARTIFACT"))
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Printf("ACTUAL_BUDGET_OFFSITE_INTERRUPTION=RETIRED scratch=ABSENT original=SERVING journalDigest=%s\n", digest)
		return
	}
	if operation == recoverCorootPrometheusReplayOperation {
		c := client{run: execute, context: "admin@prod"}
		if err := recoverCorootPrometheusReplay(ctx, c, os.Getenv("LONGHORN_PROMETHEUS_REPLAY_ARTIFACT")); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println("PROMETHEUS_OFFSITE_INTERRUPTION=RETIRED scratch=ABSENT original=SERVING")
		return
	}
	if operation == corootPrometheusReplayOperation {
		confirmation, _ := authorizeCorootPrometheusReplay(os.Getenv)
		c := client{run: execute, context: "admin@prod", inventoryPools: pools}
		digest, err := runCorootPrometheusReplay(ctx, c, os.Getenv("GITHUB_RUN_ID"), os.Getenv("GITHUB_SHA"),
			os.Getenv("LONGHORN_PROMETHEUS_REPLAY_ARTIFACT"), confirmation)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Printf("PROMETHEUS_V2_OFFSITE_REPLAY=VERIFIED historicalSamples=MATCHED replicaDomains=3 scratch=RETIRED original=SERVING journalDigest=%s\n", digest)
		return
	}
	if operation == fleetDMMySQLObservationOperation {
		c := client{run: execute, context: "admin@prod"}
		digest, err := observeFleetDMMySQL(ctx, c, os.Getenv("LONGHORN_FLEETDM_OBSERVATION_SOURCE"))
		if err != nil {
			fmt.Fprintln(os.Stderr, "Fleet MySQL observation held:", err)
			os.Exit(1)
		}
		fmt.Printf("FLEETDM_MYSQL_SOURCE=VERIFIED storage=RETAINED applicationSchema=VERIFIED writes=0 confirmation=%s\n", digest)
		return
	}
	if operation == rustFSObserveOperation {
		c := client{run: execute, context: "admin@prod"}
		_, confirmation, err := observeRustFS(ctx, c, os.Getenv("LONGHORN_RUSTFS_OBSERVATION_SOURCE"))
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Printf("RUSTFS_SOURCE=VERIFIED storage=RETAINED readyServingEndpoint=VERIFIED writes=0 confirmation=%s\n", confirmation)
		return
	}
	if operation == rustFSStageOperation {
		input, err := authorizeRustFSStage(os.Getenv)
		if err == nil {
			c := client{run: execute, context: "admin@prod", inventoryPools: pools}
			err = runRustFSStage(ctx, c, os.Getenv("GITHUB_RUN_ID"), input)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println("RUSTFS_V2_STAGE=VERIFIED size=10Gi target=DETACHED original=UNCHANGED")
		return
	}
	if operation == rustFSCopyOperation || operation == rustFSResumeOperation || operation == rustFSRestoreOperation {
		input, err := authorizeRustFSCopy(os.Getenv)
		if err == nil {
			c := client{run: execute, context: "admin@prod", inventoryPools: pools}
			if operation == rustFSRestoreOperation {
				err = runRustFSOriginalRestore(ctx, c, os.Getenv("GITHUB_RUN_ID"), os.Getenv("GITHUB_SHA"), input)
			} else {
				err = runRustFSCopy(ctx, c, os.Getenv("GITHUB_RUN_ID"), os.Getenv("GITHUB_SHA"), input)
			}
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		if operation == rustFSRestoreOperation {
			fmt.Println("RUSTFS_ORIGINAL_SERVING=VERIFIED authenticatedObjectRead=VERIFIED destination=DETACHED")
		} else {
			fmt.Println("RUSTFS_V2_SERVING=VERIFIED replicaDomains=3 authenticatedObjectRead=VERIFIED original=RETAINED")
		}
		return
	}
	if operation == rustFSAdoptionOperation {
		copyRun, err := authorizeRustFSAdoption(os.Getenv)
		if err == nil {
			c := client{run: execute, context: "admin@prod", inventoryPools: pools}
			err = c.adoptRustFSRelease(ctx, os.Getenv("GITHUB_RUN_ID"), os.Getenv("GITHUB_SHA"), copyRun,
				os.Getenv("LONGHORN_RUSTFS_ADOPTION_DIGEST"))
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println("RUSTFS_V2_TEMPLATE=DECLARATIVE application=HEALTHY backup=ENROLLED original=RETAINED")
		return
	}
	if operation == rustFSReplayObserveOperation || operation == rustFSReplayOperation {
		c := client{run: execute, context: "admin@prod", inventoryPools: pools}
		if err := dispatchRustFSReplay(ctx, c, operation); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if operation == rustFSReplayRecoveryOperation {
		c := client{run: execute, context: "admin@prod", inventoryPools: pools}
		if err := recoverRustFSReplayRetirement(ctx, c); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if operation == observeLaneStoreOperation || operation == backupLaneStoreOperation {
		c := client{run: execute, context: "admin@prod"}
		if err := dispatchLaneStoreBackup(ctx, c, operation); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if operation == observeOpenBaoAuditArchiveOperation {
		c := client{run: execute, context: "admin@prod"}
		if err := dispatchOpenBaoAuditArchiveObservation(ctx, c, os.Getenv("GITHUB_SHA")); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if operation == observeOpenBaoAuditBackupOperation {
		c := client{run: openBaoAuditBackupReadCommand, context: "admin@prod"}
		if err := dispatchOpenBaoAuditBackupObservation(ctx, c); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if operation == backupOpenBaoAuditOperation {
		c := client{run: execute, context: "admin@prod"}
		if err := dispatchOpenBaoAuditBackup(ctx, c); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if operation == observeOpenBaoAuditReplayOperation {
		token := os.Getenv("HCLOUD_TOKEN")
		c := client{run: openBaoAuditReplayReadCommand, context: "admin@prod"}
		c.readProviderVolume = func(ctx context.Context, handle string) (object, error) {
			return readOpenBaoProviderVolume(ctx, nil, token, handle)
		}
		if err := dispatchOpenBaoAuditReplayObservation(ctx, c); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if operation == replayOpenBaoAuditOperation || operation == recoverOpenBaoAuditReplayOperation {
		token := os.Getenv("HCLOUD_TOKEN")
		c := client{run: execute, context: "admin@prod", inventoryPools: pools}
		c.readProviderVolume = func(ctx context.Context, handle string) (object, error) {
			return readOpenBaoProviderVolume(ctx, nil, token, handle)
		}
		var err error
		if operation == replayOpenBaoAuditOperation {
			err = dispatchOpenBaoAuditReplay(ctx, c)
		} else {
			err = recoverOpenBaoAuditReplayOriginal(ctx, c)
			if err == nil {
				fmt.Println("OPENBAO_AUDIT_REPLAY_RECOVERY=VERIFIED original=DETACHED_RETAINED scope=RECLAIMED")
			}
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if operation == corootClickHouseExpandOperation || operation == corootClickHouseExpansionObservation {
		token := os.Getenv("HCLOUD_TOKEN")
		c := client{run: execute, context: "admin@prod"}
		c.readProviderVolume = func(ctx context.Context, handle string) (object, error) {
			return readOpenBaoProviderVolume(ctx, nil, token, handle)
		}
		if operation == corootClickHouseExpansionObservation {
			observationContext, cancel := context.WithTimeout(ctx, 4*time.Minute)
			defer cancel()
			qualified, err := qualifyCorootClickHouseExpansion(observationContext, c, os.Getenv("GITHUB_SHA"))
			if err != nil {
				fmt.Fprintln(os.Stderr, "Coroot ClickHouse source expansion observation held:", err)
				os.Exit(1)
			}
			fmt.Printf("COROOT_CLICKHOUSE_SOURCE_EXPANSION_SCOPE=VERIFIED ordinal=0 sizeGiB=%d confirmation=%s writes=0\n",
				qualified.SizeGiB, qualified.Confirmation)
			return
		}
		scope, err := authorizeCorootClickHouseExpansion(os.Getenv)
		var capacity uint64
		if err == nil {
			capacity, err = runCorootClickHouseExpansion(ctx, c, os.Getenv("GITHUB_RUN_ID"), os.Getenv("GITHUB_SHA"), scope)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "Coroot ClickHouse source expansion held:", err)
			os.Exit(1)
		}
		fmt.Printf("COROOT_CLICKHOUSE_SOURCE_EXPANSION=VERIFIED ordinal=0 sizeGiB=%d filesystem=EXPANDED servingProcesses=UNCHANGED\n", capacity)
		return
	}
	if operation == fleetDMStageOperation {
		digest, err := authorizeFleetDMStage(os.Getenv)
		if err == nil {
			c := client{run: execute, context: "admin@prod", inventoryPools: pools}
			err = runFleetDMStage(ctx, c, os.Getenv("GITHUB_RUN_ID"), os.Getenv("GITHUB_SHA"), digest)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println("FLEETDM_MYSQL_V2_STAGE=VERIFIED size=20Gi replicaDomains=3 original=UNCHANGED")
		return
	}
	if operation == fleetDMCutoverOperation || operation == fleetDMResumeOperation || operation == fleetDMRestoreOperation {
		input, err := authorizeFleetDMCutover(os.Getenv, operation)
		if err == nil {
			token := os.Getenv("HCLOUD_TOKEN")
			c := client{run: execute, context: "admin@prod", inventoryPools: pools}
			c.readProviderVolume = func(ctx context.Context, handle string) (object, error) {
				return readOpenBaoProviderVolume(ctx, nil, token, handle)
			}
			source := os.Getenv("GITHUB_SHA")
			if operation == fleetDMResumeOperation {
				source = input.RuntimeSource
			}
			err = runFleetDMCutover(ctx, c, os.Getenv("GITHUB_RUN_ID"), source, input)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		if input.RestoreOriginal {
			fmt.Println("FLEETDM_MYSQL_ORIGINAL=RESTORED application=HEALTHY originalProvider=BOUND")
		} else {
			fmt.Println("FLEETDM_MYSQL_V2=VERIFIED application=HEALTHY originalProvider=DETACHED_RETAINED")
		}
		return
	}
	if operation == fleetDMTemplateHandbackOperation {
		adoption, err := authorizeFleetDMTemplateHandback(os.Getenv)
		if err == nil {
			c := client{run: execute, context: "admin@prod", inventoryPools: pools}
			err = runFleetDMTemplateHandback(ctx, c, os.Getenv("GITHUB_SHA"), os.Getenv("LONGHORN_FLEETDM_RESUME_DIGEST"), adoption)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println("FLEETDM_MYSQL_V2_TEMPLATE=DECLARATIVE application=HEALTHY")
		return
	}
	if operation == fleetDMTemplateAdoptOperation || operation == fleetDMTemplateResumeOperation {
		boundRun, err := authorizeFleetDMTemplateAdoption(os.Getenv, operation)
		if err == nil {
			token := os.Getenv("HCLOUD_TOKEN")
			c := client{run: execute, context: "admin@prod", inventoryPools: pools}
			c.readProviderVolume = func(ctx context.Context, handle string) (object, error) {
				return readOpenBaoProviderVolume(ctx, nil, token, handle)
			}
			cutoverRun, previous := boundRun, ""
			if operation == fleetDMTemplateResumeOperation {
				cutoverRun, previous = "", boundRun
			}
			err = runFleetDMTemplateAdoption(ctx, c, os.Getenv("GITHUB_RUN_ID"), os.Getenv("GITHUB_SHA"), cutoverRun, previous)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println("FLEETDM_MYSQL_V2_TEMPLATE=ACTIVE application=HEALTHY servingPod=UNCHANGED fluxRelease=HELD")
		return
	}
	if operation == corootClickHouseStageArchiveOperation {
		input, err := authorizeCorootClickHouseStageArchive(os.Getenv)
		if err == nil {
			c := client{run: execute, context: "admin@prod", inventoryPools: pools}
			err = archiveCorootClickHouseStage(ctx, c, os.Getenv("GITHUB_RUN_ID"), os.Getenv("GITHUB_SHA"), input)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println("COROOT_CLICKHOUSE_UNUSED_STAGE=ARCHIVED originalStorage=RETAINED stageStorage=RETAINED")
		return
	}
	if operation == corootClickHouseStageOperation {
		ordinal, confirmation, err := authorizeCorootClickHouseStage(os.Getenv)
		if err == nil {
			c := client{run: execute, context: "admin@prod", inventoryPools: pools}
			_, err = runCorootClickHouseStage(ctx, c, os.Getenv("GITHUB_RUN_ID"), os.Getenv("GITHUB_SHA"), ordinal, confirmation)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Printf("COROOT_CLICKHOUSE_STAGE=VERIFIED ordinal=%d replicas=3 source=UNCHANGED\n", ordinal)
		return
	}
	if operation == corootClickHouseCutoverOperation || operation == corootClickHouseResumeOperation || operation == corootClickHouseRollbackOperation {
		c := client{run: execute, context: "admin@prod", inventoryPools: pools}
		receipt, err := dispatchCorootClickHouseCutover(ctx, c, os.Getenv)
		if err != nil {
			fmt.Fprintln(os.Stderr, "Coroot ClickHouse cutover held:", err)
			os.Exit(1)
		}
		if receipt.Rollback == "source-ready" {
			fmt.Printf("COROOT_CLICKHOUSE_ORIGINAL=RESTORED ordinal=%d engine=provider sql=VERIFIED\n", receipt.Stage.Ordinal)
		} else {
			fmt.Printf("COROOT_CLICKHOUSE_REPLACEMENT=VERIFIED ordinal=%d engine=v2 replicas=3 originalStorage=RETAINED sql=VERIFIED\n", receipt.Stage.Ordinal)
		}
		return
	}
	if operation == corootApplicationStageOperation || operation == corootApplicationRecoverStage {
		ordinal, confirmation, err := authorizeCorootApplicationStage(os.Getenv, operation)
		token := os.Getenv("HCLOUD_TOKEN")
		if err == nil && token == "" {
			err = errCorootApplicationStage
		}
		if err == nil {
			c := client{run: execute, context: "admin@prod", inventoryPools: pools}
			c.readProviderVolume = func(ctx context.Context, handle string) (object, error) {
				return readOpenBaoProviderVolume(ctx, nil, token, handle)
			}
			_, err = runCorootApplicationStage(ctx, c, os.Getenv("GITHUB_RUN_ID"), os.Getenv("GITHUB_SHA"), ordinal, confirmation, operation == corootApplicationRecoverStage)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Printf("COROOT_APPLICATION_V2_STAGE=VERIFIED ordinal=%d replicas=3 source=UNCHANGED\n", ordinal)
		return
	}
	switch operation {
	case corootApplicationPreflightOperation, corootApplicationMigrateOperation, corootApplicationObserveInterrupted,
		corootApplicationResumeOperation, corootApplicationRollbackOperation:
		c := client{run: execute, context: "admin@prod", inventoryPools: pools}
		result, err := dispatchCorootApplicationCutover(ctx, c, os.Getenv)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println(result)
		return
	case observeCorootApplicationTemplate, adoptCorootApplicationTemplate:
		c := client{run: execute, context: "admin@prod", inventoryPools: pools}
		result, err := dispatchCorootApplicationTemplate(ctx, c, os.Getenv)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println(result)
		return
	}
	if operation == releasedV1ArchiveOperation || operation == releasedV1DatabaseArchiveOperation {
		input, err := authorizeReleasedV1Archive(os.Getenv)
		if err == nil {
			c := client{run: execute, context: "admin@prod", inventoryPools: pools}
			err = runReleasedV1Archive(ctx, c, os.Getenv("GITHUB_RUN_ID"), os.Getenv("GITHUB_SHA"), input)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		if input.Database {
			fmt.Println("RELEASED_DATABASE_V1_ARCHIVE=VERIFIED engine=v2 originalStorage=RETAINED originalReference=RESTORED")
		} else {
			fmt.Println("WEDDING_HISTORICAL_ARCHIVE=VERIFIED engine=v2 originalStorage=RETAINED originalReference=RESTORED")
		}
		return
	}
	if operation == signInCopyOperation {
		digest, node, err := authorizeSignInCopy(os.Getenv)
		if err == nil {
			c := client{run: execute, context: "admin@prod", inventoryPools: pools}
			err = runSignInCopy(ctx, c, signInCopyRecord{
				Run: os.Getenv("GITHUB_RUN_ID"), Source: os.Getenv("GITHUB_SHA"), Confirmation: digest, Node: node,
			})
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if operation == corootKeeperCutoverOperation {
		input, err := authorizeCorootKeeperCutover(os.Getenv)
		if err == nil {
			c := client{run: execute, context: "admin@prod", inventoryPools: pools}
			err = runCorootKeeperCutover(ctx, c, os.Getenv("GITHUB_SHA"), os.Getenv("GITHUB_RUN_ID"), input)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println("COROOT_KEEPER_REPLACEMENT=VERIFIED originalStorage=RETAINED engine=v2 replicas=3 raft=SYNCED")
		return
	}
	if operation == transferCorootKeeperOperation {
		input, err := authorizeCorootKeeperOperation(os.Getenv, operation)
		if err == nil {
			c := client{run: execute, context: "admin@prod", inventoryPools: pools}
			err = runCorootKeeperLeadershipTransfer(ctx, c, os.Getenv("GITHUB_SHA"), os.Getenv("GITHUB_RUN_ID"), input)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "Coroot Keeper leadership held:", err)
			os.Exit(1)
		}
		fmt.Println("COROOT_KEEPER_V2_LEADER=VERIFIED quorum=HEALTHY providerMember=FOLLOWER")
		return
	}
	if operation == observeKeeperTemplateOperation || operation == adoptKeeperTemplateOperation {
		digest, err := authorizeKeeperTemplate(os.Getenv, operation)
		var receipt string
		if err == nil {
			c := client{run: execute, context: "admin@prod", inventoryPools: pools}
			receipt, err = runKeeperTemplateAdoption(ctx, c, os.Getenv("GITHUB_SHA"), os.Getenv("GITHUB_RUN_ID"), digest)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "Coroot Keeper template adoption held:", err)
			os.Exit(1)
		}
		fmt.Println(receipt)
		return
	}
	if operation == openBaoPairOperation {
		input, prior, err := authorizeOpenBaoPair(os.Getenv)
		if err == nil {
			c := client{run: execute, context: "admin@prod", inventoryPools: pools}
			err = runOpenBaoPairCutover(ctx, c, input, prior, os.Getenv("GITHUB_SHA"), os.Getenv("GITHUB_RUN_ID"),
				os.Getenv("HCLOUD_TOKEN"), os.Getenv("OPENBAO_VERSION"))
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println("OPENBAO_V2_PAIR=VERIFIED volumes=2 replicas=3 originalStorage=RETAINED raft=VERIFIED secrets=VERIFIED")
		return
	}
	if operation == openBaoPairResumeOperation {
		input, prior, err := authorizeOpenBaoPairResume(os.Getenv)
		var migrated bool
		if err == nil {
			c := client{run: execute, context: "admin@prod", inventoryPools: pools}
			migrated, err = runOpenBaoPairResume(ctx, c, input, prior, os.Getenv("GITHUB_SHA"), os.Getenv("GITHUB_RUN_ID"),
				os.Getenv("HCLOUD_TOKEN"), os.Getenv("OPENBAO_VERSION"))
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		if migrated {
			fmt.Println("OPENBAO_V2_PAIR=VERIFIED volumes=2 replicas=3 originalStorage=RETAINED raft=VERIFIED secrets=VERIFIED")
		} else {
			fmt.Println("OPENBAO_ORIGINAL_PAIR=RESTORED volumes=2 raft=VERIFIED")
		}
		return
	}
	if operation == openBaoStageRetirementOperation {
		input, err := authorizeOpenBaoStageRetirement(os.Getenv)
		if err == nil {
			c := client{run: execute, context: "admin@prod", inventoryPools: pools}
			err = runOpenBaoStageRetirement(ctx, c, input, os.Getenv("HCLOUD_TOKEN"), os.Getenv("GITHUB_RUN_ID"), os.Getenv("GITHUB_SHA"))
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "OpenBao stage retirement held:", err)
			os.Exit(1)
		}
		fmt.Println("OPENBAO_STAGING_VOLUME=RETIRED volumeCount=1 servingPair=VERIFIED providerOriginals=RETAINED")
		return
	}
	if operation == temporaryReserveObservation {
		observing, stop := context.WithTimeout(ctx, 20*time.Minute)
		defer stop()
		activation := temporaryV2Activation{
			c:      client{run: temporaryReserveReadCommand, context: "admin@prod", inventoryPools: pools},
			source: os.Getenv("LONGHORN_RETAINED_CAPACITY_SOURCE"), owner: os.Getenv("GITHUB_RUN_ID"), pools: pools,
		}
		if err := activation.observeUnusedReserve(observing); err != nil {
			fmt.Fprintln(os.Stderr, "Retained V2 capacity observation held:", err)
			os.Exit(1)
		}
		fmt.Println("LONGHORN_V2_RETAINED_CAPACITY=VERIFIED usableExtentGiB=96 additionalFailureDomains=0 writes=0")
		return
	}
	if operation == observeAttachedV2Capacity {
		plan, err := authorizeAttachedV2Capacity(os.Getenv)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		observing, stop := context.WithTimeout(ctx, 20*time.Minute)
		defer stop()
		activation := temporaryV2Activation{
			c:      client{run: attachedV2CapacityReadCommand, context: "admin@prod", inventoryPools: pools},
			source: os.Getenv("LONGHORN_ATTACHED_DEVICE_SOURCE"), owner: os.Getenv("GITHUB_RUN_ID"), pools: pools,
		}
		report, err := activation.observeTemporaryAttachedRawDisk(observing, nil, os.Getenv("HCLOUD_TOKEN"), target,
			os.Getenv("LONGHORN_ATTACHED_DEVICE_DIGEST"), plan)
		if err != nil {
			fmt.Fprintln(os.Stderr, "Attached V2 capacity observation held:", err)
			os.Exit(1)
		}
		fmt.Printf("LONGHORN_V2_ATTACHED_DEVICE=OBSERVED bytes=%d sectorBytes=%d digest=%s writes=0\n",
			report.SizeBytes, report.SectorSize, report.Digest)
		return
	}
	if operation == acquireAttachedV2Capacity {
		acquiring, stop := context.WithTimeout(ctx, 20*time.Minute)
		defer stop()
		activation := temporaryV2Activation{
			c:      client{run: attachedCapacityAcquireCommand, context: "admin@prod", inventoryPools: pools},
			source: os.Getenv("GITHUB_SHA"), owner: os.Getenv("GITHUB_RUN_ID"), pools: pools,
		}
		if err := activation.acquireAttachedCapacity(acquiring, nil, os.Getenv("HCLOUD_TOKEN"), target,
			os.Getenv("LONGHORN_ATTACHED_DEVICE_DIGEST")); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Printf("LONGHORN_V2_ATTACHED_CAPACITY=ACQUIRED providerGB=%d nativeQualification=PENDING\n", attachedCapacityGB)
		return
	}
	if operation == prepareAttachedV2Capacity {
		plan, observedDigest, err := authorizeAttachedCapacityPreparation(os.Getenv)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		preparing, stop := context.WithTimeout(ctx, 25*time.Minute)
		defer stop()
		activation := temporaryV2Activation{
			c:      client{run: execute, context: "admin@prod", inventoryPools: pools},
			source: os.Getenv("GITHUB_SHA"), owner: os.Getenv("GITHUB_RUN_ID"), pools: pools,
		}
		receipt, err := activation.prepareAttachedCapacity(preparing, nil, os.Getenv("HCLOUD_TOKEN"), target,
			os.Getenv("LONGHORN_ATTACHED_DEVICE_DIGEST"), observedDigest, plan)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Printf("LONGHORN_V2_ATTACHED_CAPACITY=ENCRYPTED reboot=NO registration=PENDING digest=%s\n", receipt)
		return
	}
	if operation == observePreparedAttachedV2Capacity {
		run, source, err := authorizePreparedAttachedObservation(os.Getenv)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		observing, stop := context.WithTimeout(ctx, 10*time.Minute)
		defer stop()
		activation := temporaryV2Activation{
			c:      client{run: attachedV2CapacityReadCommand, context: "admin@prod", inventoryPools: pools},
			source: os.Getenv("GITHUB_SHA"), owner: os.Getenv("GITHUB_RUN_ID"), pools: pools,
		}
		receipt, err := activation.observeAttachedPreparation(observing, nil, os.Getenv("HCLOUD_TOKEN"), target,
			os.Getenv("LONGHORN_ATTACHED_DEVICE_DIGEST"), run, source)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Printf("LONGHORN_V2_ATTACHED_CAPACITY=ENCRYPTION_VERIFIED registration=PENDING digest=%s writes=0\n", receipt)
		return
	}
	if operation == registerAttachedV2Capacity {
		input, err := authorizeAttachedRegistration(os.Getenv)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		registering, stop := context.WithTimeout(ctx, 25*time.Minute)
		defer stop()
		activation := temporaryV2Activation{
			c:      client{run: execute, context: "admin@prod", inventoryPools: pools},
			source: os.Getenv("GITHUB_SHA"), owner: os.Getenv("GITHUB_RUN_ID"), pools: pools,
		}
		record, err := activation.registerAttachedCapacity(registering, nil, os.Getenv("HCLOUD_TOKEN"), target,
			os.Getenv("LONGHORN_ATTACHED_DEVICE_DIGEST"), input)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Printf("LONGHORN_V2_ATTACHED_CAPACITY=REGISTERED scheduling=DISABLED registrationRun=%s registrationSource=%s\n",
			record.Run, record.Source)
		return
	}
	if operation == enableAttachedV2Capacity || operation == withdrawAttachedV2Capacity {
		registrationRun, registrationSource, err := authorizeAttachedScheduling(os.Getenv, operation)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		enabling, stop := context.WithTimeout(ctx, 25*time.Minute)
		defer stop()
		activation := temporaryV2Activation{
			c:      client{run: execute, context: "admin@prod", inventoryPools: pools},
			source: os.Getenv("GITHUB_SHA"), owner: os.Getenv("GITHUB_RUN_ID"), pools: pools,
		}
		if operation == withdrawAttachedV2Capacity {
			if err := activation.withdrawAttachedCapacity(enabling, target, os.Getenv("LONGHORN_ATTACHED_DEVICE_DIGEST"),
				registrationRun, registrationSource); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			fmt.Println("LONGHORN_V2_ATTACHED_CAPACITY=WITHDRAWN encryptedMedia=RETAINED")
			return
		}
		fits, err := activation.enableAttachedCapacity(enabling, nil, os.Getenv("HCLOUD_TOKEN"), target,
			os.Getenv("LONGHORN_ATTACHED_DEVICE_DIGEST"), registrationRun, registrationSource)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Printf("LONGHORN_V2_ATTACHED_CAPACITY=ENABLED restoreSize=%s threeDomainAllocation=%t\n", corootClickHouseDataSize, fits)
		return
	}
	if operation == temporaryReserveRegistrationOperation {
		registering, stop := context.WithTimeout(ctx, 20*time.Minute)
		defer stop()
		activation := temporaryV2Activation{
			c:      client{run: execute, context: "admin@prod", inventoryPools: pools},
			source: os.Getenv("GITHUB_SHA"), owner: os.Getenv("GITHUB_RUN_ID"), pools: pools,
		}
		if err := activation.registerRetainedReserve(registering); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println("LONGHORN_V2_RETAINED_CAPACITY=REGISTERED additionalDisks=1 additionalFailureDomains=0")
		return
	}
	if operation == actualBudgetRestoreOperation || operation == actualBudgetRestoreResume || operation == actualBudgetRestoreRetry {
		confirmation, err := authorizeActualBudgetRestore(os.Getenv)
		if err == nil {
			c := client{run: execute, context: "admin@prod", inventoryPools: pools}
			err = runActualBudgetRestore(ctx, c, os.Getenv("GITHUB_SHA"), os.Getenv("GITHUB_RUN_ID"), confirmation)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "Actual Budget isolated restore held:", err)
			os.Exit(1)
		}
		fmt.Println("ACTUAL_BUDGET_V2_RESTORE=VERIFIED transfer=KOPIA replicas=3 source=RETAINED reader=RETIRED")
		return
	}
	if operation == cnpgArchiveProofOperation || operation == umamiArchiveIsolationResumeOperation || operation == umamiArchiveDataResumeOperation {
		runProof := runCNPGArchiveProof
		switch operation {
		case umamiArchiveIsolationResumeOperation:
			runProof = resumeUmamiArchiveIsolation
		case umamiArchiveDataResumeOperation:
			runProof = resumeUmamiArchiveData
		}
		if err := runProof(ctx, client{run: execute, context: "admin@prod", inventoryPools: pools}); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println("CNPG_ARCHIVE_PROOF=RESTORED engine=v2 physicalHistory=VERIFIED networkIsolation=VERIFIED archiveCredential=RETIRED storageCleanup=REQUIRED migration=UNVERIFIED")
		return
	}
	if operation == umamiStandbyReplacementOperation || operation == resumeUmamiStandbyOperation || operation == recoverUmamiStandbyNameOperation {
		replacementContext, stop := context.WithTimeout(ctx, 40*time.Minute)
		defer stop()
		c := client{run: execute, context: "admin@prod", inventoryPools: pools}
		if err := executeUmamiStandbyReplacement(replacementContext, c, operation); err != nil {
			fmt.Fprintln(os.Stderr, "Umami standby replacement held:", err)
			os.Exit(1)
		}
		fmt.Println("UMAMI_V2_STANDBY_REPLACEMENT=VERIFIED originalStorage=RETAINED replicas=3 physicalReplay=VERIFIED")
		return
	}
	if operation == observeCNPGV1StandbyOperation || operation == replaceCNPGV1StandbyOperation || operation == resumeCNPGV1StandbyOperation ||
		operation == recoverCNPGV1StandbyOperation || operation == switchCNPGPrimaryOperation ||
		operation == returnCNPGPrimaryOperation {
		cutoverContext, stop := context.WithTimeout(ctx, 40*time.Minute)
		defer stop()
		c := client{run: execute, context: "admin@prod", inventoryPools: pools}
		if err := runCNPGStreamingCutover(cutoverContext, c, os.Getenv, operation); err != nil {
			fmt.Fprintln(os.Stderr, "Database V1 storage operation held:", err)
			os.Exit(1)
		}
		switch operation {
		case observeCNPGV1StandbyOperation:
			fmt.Println("CNPG_V1_STANDBY=VERIFIED recovery=VERIFIED originalStorage=RETAINED evictionAdmission=VERIFIED writes=0")
		case switchCNPGPrimaryOperation:
			fmt.Println("CNPG_V2_PRIMARY=VERIFIED originalStorage=RETAINED physicalHistory=VERIFIED writerRoute=VERIFIED")
		case returnCNPGPrimaryOperation:
			fmt.Println("CNPG_V1_PRIMARY=VERIFIED storage=UNCHANGED physicalHistory=VERIFIED writerRoute=VERIFIED")
		default:
			fmt.Println("CNPG_V2_STANDBY_REPLACEMENT=VERIFIED originalStorage=RETAINED replicas=3 physicalReplay=VERIFIED")
		}
		return
	}
	if operation == replaceWeddingStandbyOperation || operation == resumeWeddingStandbyOperation || operation == recoverWeddingStandbyOperation {
		replacementContext, stop := context.WithTimeout(ctx, 30*time.Minute)
		defer stop()
		c := client{run: execute, context: "admin@prod", inventoryPools: pools}
		if err := runWeddingStandbyOperation(replacementContext, c, os.Getenv, operation); err != nil {
			fmt.Fprintln(os.Stderr, "Wedding standby replacement held:", err)
			os.Exit(1)
		}
		fmt.Println("WEDDING_V2_STANDBY_REPLACEMENT=VERIFIED originalStorage=RETAINED replicas=3 physicalReplay=VERIFIED")
		return
	}
	if operation == replaceProviderCNPGStandbyOperation || operation == resumeProviderCNPGStandbyOperation ||
		operation == recoverProviderCNPGStandbyOperation || operation == providerV2SwitchoverOperation {
		replacementContext, stop := context.WithTimeout(ctx, 30*time.Minute)
		defer stop()
		c := client{run: execute, context: "admin@prod", inventoryPools: pools}
		if err := runProviderCNPGReplacement(replacementContext, c, os.Getenv, operation); err != nil {
			fmt.Fprintln(os.Stderr, "Provider database storage operation held:", err)
			os.Exit(1)
		}
		if operation == providerV2SwitchoverOperation {
			fmt.Println("PROVIDER_CNPG_V2_PRIMARY=VERIFIED originalStorage=RETAINED replicas=3 writerRoute=VERIFIED physicalHistory=VERIFIED")
			return
		}
		fmt.Println("PROVIDER_CNPG_V2_STANDBY_REPLACEMENT=VERIFIED originalStorage=RETAINED replicas=3 physicalReplay=VERIFIED")
		return
	}
	if operation == umamiV2SwitchoverOperation || operation == weddingV2SwitchoverOperation {
		database := cnpgSource{Namespace: "umami", Name: "umami-db"}
		if operation == weddingV2SwitchoverOperation {
			database = weddingStandbySource
		}
		previous, target, err := authorizeCNPGStandbyTarget(os.Getenv, operation, database.Name)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		switchoverContext, stop := context.WithTimeout(ctx, 30*time.Minute)
		defer stop()
		c := client{run: execute, context: "admin@prod", inventoryPools: pools}
		if err := runCNPGV2Switchover(switchoverContext, c, database, os.Getenv("GITHUB_SHA"), os.Getenv("GITHUB_RUN_ID"), previous, target); err != nil {
			fmt.Fprintln(os.Stderr, "Database V2 switchover held:", err)
			os.Exit(1)
		}
		if operation == weddingV2SwitchoverOperation {
			fmt.Println("WEDDING_V2_PRIMARY=VERIFIED originalPrimary=RETAINED physicalHistory=VERIFIED")
		} else {
			fmt.Println("UMAMI_V2_PRIMARY=VERIFIED originalPrimary=RETAINED physicalHistory=VERIFIED")
		}
		return
	}
	if operation == umamiStandbyObservationOperation {
		target, spare, err := authorizeUmamiStandbyObservation(os.Getenv)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		observationContext, stop := context.WithTimeout(ctx, 10*time.Minute)
		defer stop()
		c := client{run: execute, context: "admin@prod", inventoryPools: pools}
		source := os.Getenv("GITHUB_SHA")
		witness, err := observeUmamiStandbyCutover(observationContext, c, source, target, spare)
		if err != nil {
			fmt.Fprintln(os.Stderr, "Umami standby observation held:", err)
			os.Exit(1)
		}
		if err := verifyUmamiStandbyEvictionAdmission(observationContext, c, source, witness); err != nil {
			fmt.Fprintln(os.Stderr, "Umami standby admission held:", err)
			os.Exit(1)
		}
		fmt.Println("UMAMI_V2_STANDBY=VERIFIED replicas=3 originalStorage=RETAINED physicalReplay=VERIFIED evictionAdmission=VERIFIED writes=0")
		return
	}
	if operation == providerCNPGStandbyObservation {
		grant, err := authorizeProviderCNPGStandby(os.Getenv)
		if err == nil {
			observationContext, stop := context.WithTimeout(ctx, 10*time.Minute)
			defer stop()
			c := client{run: execute, context: "admin@prod", inventoryPools: pools}
			err = observeProviderCNPGStandby(observationContext, c, grant)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "Provider database V2 standby held:", err)
			os.Exit(1)
		}
		fmt.Println("PROVIDER_CNPG_V2_STANDBY=VERIFIED replicas=3 sources=ATTACHED physicalReplay=VERIFIED writes=0")
		return
	}
	if operation == "register-temporary-v2-storage" {
		legacyReceipts, err := parseLegacyPreparationReceipts(os.Getenv("LONGHORN_V2_LEGACY_PREPARATION_RECEIPTS"))
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		activation := temporaryV2Activation{c: client{run: execute, context: "admin@prod", inventoryPools: pools}, source: os.Getenv("GITHUB_SHA"), owner: os.Getenv("GITHUB_RUN_ID"), pools: pools, legacyReceipts: legacyReceipts}
		if err = activation.run(ctx); err != nil {
			fmt.Fprintln(os.Stderr, "Temporary V2 registration held:", err)
			fmt.Fprintln(os.Stderr, "Preserve its identity journal and any partial registration for explicit recovery.")
			os.Exit(1)
		}
		return
	}
	if operation == replaceLostTemporaryMemberOperation {
		lost, replacement, err := authorizeTemporaryReplacement(os.Getenv)
		if err == nil {
			activation := temporaryV2Activation{c: client{run: execute, context: "admin@prod", inventoryPools: pools}, source: os.Getenv("GITHUB_SHA"), owner: os.Getenv("GITHUB_RUN_ID"), pools: pools}
			err = temporaryReplacement{a: activation, lost: lost, replacement: replacement, token: os.Getenv("HCLOUD_TOKEN")}.run(ctx)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "Temporary V2 member replacement held:", err)
			fmt.Fprintln(os.Stderr, "Preserve every receipt; the same confirmation resumes once the cause is resolved.")
			os.Exit(1)
		}
		return
	}
	if operation == "prepare-unused-temporary-worker" || operation == "prepare-retained-temporary-worker" || operation == observeTemporaryRecoveryOperation {
		c := client{run: execute, context: "admin@prod", inventoryPools: pools}
		if operation == observeTemporaryRecoveryOperation {
			c.run = temporaryRecoveryReadCommand
		}
		nodes, readErr := c.list(ctx, "nodes", "")
		if readErr != nil {
			fmt.Fprintln(os.Stderr, "Temporary preparation held: node inventory is unreadable.")
			os.Exit(1)
		}
		resolved, _, resolveErr := resolveTemporaryInventoryTarget(target, nodes, pools)
		if resolveErr != nil {
			// Recovery may begin with the selected worker's owned cordon. A
			// journal, not the ordinal alone, must prove that exception.
			cm, cmErr := c.get(ctx, "configmap", "longhorn-system", "longhorn-v2-prepare-"+target, true)
			if cmErr != nil || cm == nil {
				fmt.Fprintln(os.Stderr, "Temporary preparation held: reviewed pool selection is unproven.")
				os.Exit(1)
			}
			record, recordErr := decodePreparationJournal([]byte(text(cm, "data", "record")))
			if recordErr != nil || record.TemporarySelection != target {
				fmt.Fprintln(os.Stderr, "Temporary preparation held: recovery identity is unproven.")
				os.Exit(1)
			}
			if record.Phase == "reset-requested" {
				resolved, resolveErr = resolveTemporaryResetRecovery(target, nodes, pools, record)
			} else {
				view, viewErr := temporaryInventoryNodes(nodes, &record)
				if viewErr != nil {
					fmt.Fprintln(os.Stderr, "Temporary preparation held: owned cordon is unproven.")
					os.Exit(1)
				}
				resolved, _, resolveErr = resolveTemporaryInventoryTarget(target, view, pools)
			}
			if resolveErr != nil || resolved != record.Target {
				fmt.Fprintln(os.Stderr, "Temporary preparation held: recovery roster changed.")
				os.Exit(1)
			}
		}
		p := temporaryPreparation{preparation: preparation{c: c, target: resolved, name: "longhorn-v2-prepare-" + target, temporarySelection: target, source: os.Getenv("GITHUB_SHA"), owner: os.Getenv("GITHUB_RUN_ID"), pools: pools}, staging: true}
		if operation == observeTemporaryRecoveryOperation {
			if err = p.observeRecovery(ctx); err != nil {
				fmt.Fprintln(os.Stderr, "Temporary worker recovery observation held:", err)
				os.Exit(1)
			}
			fmt.Println("TEMPORARY_WORKER_RECOVERY=OBSERVED writes=0")
			return
		}
		if err = p.prepare(ctx); err != nil {
			fmt.Fprintln(os.Stderr, "Temporary worker preparation held:", err)
			fmt.Fprintln(os.Stderr, "Preserve its journal and owned cordon; uncertain resets are never replayed.")
			os.Exit(1)
		}
		return
	}
	if operation == "reboot-host-for-hugepages" {
		h := hostMemoryReboot{c: client{run: execute, context: "admin@prod"}, target: target, source: os.Getenv("GITHUB_SHA"), owner: os.Getenv("GITHUB_RUN_ID"), pools: pools}
		if err = h.run(ctx); err != nil {
			fmt.Fprintln(os.Stderr, "Host memory maintenance held:", err)
			fmt.Fprintln(os.Stderr, "Preserve its journal and owned cordon; uncertain reboot requests are never repeated.")
			os.Exit(1)
		}
		if _, err = fmt.Fprintln(os.Stdout, "Host memory maintenance recovered with original storage identities, native allocation, advertised capacity and database identity proved."); err != nil {
			os.Exit(1)
		}
		return
	}
	if operation == "prepare-worker" {
		p := preparation{c: client{run: execute, context: "admin@prod"}, target: target, name: "longhorn-v2-prepare-" + target,
			source: os.Getenv("GITHUB_SHA"), owner: os.Getenv("GITHUB_RUN_ID"), pools: pools}
		if err = p.prepare(ctx); err != nil {
			fmt.Fprintln(os.Stderr, "Node preparation held:", err)
			fmt.Fprintln(os.Stderr, "Preserve the journal and any owned cordon; diagnose before a new confirmed main dispatch.")
			os.Exit(1)
		}
		return
	}
	if err = refreshClients(ctx, client{run: execute, context: "admin@prod"}, os.Getenv("GITHUB_SHA"), pools); err != nil {
		fmt.Fprintln(os.Stderr, "Worker client refresh held:", err)
		os.Exit(1)
	}
}
