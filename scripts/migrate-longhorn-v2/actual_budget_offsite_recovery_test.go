package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
)

func actualBudgetOffsiteRecoveryFixture(t *testing.T) actualBudgetOffsiteAttempt {
	t.Helper()
	archived, backup := actualBudgetOffsiteFixture()
	o := actualBudgetOffsiteObservation{Archived: archived, Backup: backup}
	o.Claim.UID = "32345678-9abc-4def-8123-456789012301"
	o.PV.UID = "32345678-9abc-4def-8123-456789012302"
	o.Volume.UID = "32345678-9abc-4def-8123-456789012303"
	digest, err := keeperTemplateSHA(o)
	if err != nil {
		t.Fatal(err)
	}
	a := actualBudgetOffsiteAttempt{Run: "12345678901", Source: strings.Repeat("a", 40), Confirmation: digest,
		Executor: "maintenance-executor", HelperDigest: strings.Repeat("b", 64), Observation: o}
	assets, err := a.expectedAssets()
	if err != nil {
		t.Fatal(err)
	}
	for i, asset := range assets {
		a.Assets = append(a.Assets, benchmarkResource{
			Name: text(asset.desired, "metadata", "name"), Namespace: text(asset.desired, "metadata", "namespace"),
			UID: fmt.Sprintf("12345678-9abc-4def-8123-%012d", i+1),
		})
	}
	return a
}

func TestActualBudgetOffsiteRecoveryBindsExactFailedFirstAttempt(t *testing.T) {
	a := actualBudgetOffsiteRecoveryFixture(t)
	request := actualBudgetOffsiteRecoveryRequest{Run: a.Run, Source: a.Source, Confirmation: a.Confirmation}
	payload, err := a.payload()
	if err != nil {
		t.Fatal(err)
	}
	journal := object{"apiVersion": "v1", "kind": "ConfigMap", "metadata": object{
		"name": actualBudgetOffsiteAttemptPrefix + a.Run, "namespace": "longhorn-system", "resourceVersion": "10",
		"uid": "12345678-9abc-4def-8123-456789012345", "labels": object{"velero.io/exclude-from-backup": "true"},
		"annotations": object{actualBudgetReplayOwner: a.Run + ":" + a.Source},
	}, "data": object{"record": payload}}
	run := object{"id": 12345678901, "status": "completed", "conclusion": "cancelled", "head_sha": a.Source,
		"head_branch": "main", "event": "workflow_dispatch", "run_attempt": 1, "path": ".github/workflows/prepare-longhorn-v2-node.yaml"}
	check := func(request actualBudgetOffsiteRecoveryRequest, expectedReads int, allowed bool) {
		t.Helper()
		reads := 0
		c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
			reads++
			switch {
			case data == nil && program == "gh" && slices.Equal(args, []string{"api", "repos/devantler-tech/platform/actions/runs/" + a.Run + "/attempts/1"}):
				return json.Marshal(run)
			case data == nil && program == "kubectl" && slices.Equal(args, []string{
				"--context=admin@prod", "--request-timeout=20s", "get", "configmap", actualBudgetOffsiteAttemptPrefix + a.Run, "--output=json", "--namespace=longhorn-system",
			}):
				return json.Marshal(journal)
			default:
				t.Fatalf("unexpected recovery request %s %v", program, args)
				return nil, nil
			}
		}}
		j, err := readInterruptedActualBudgetOffsite(t.Context(), c, request)
		if (err == nil) != allowed || reads != expectedReads || allowed && (j.Attempt.Run != a.Run || j.Attempt.Source != a.Source) {
			t.Fatalf("allowed=%t reads=%d; want allowed=%t reads=%d: %v", err == nil, reads, allowed, expectedReads, err)
		}
	}
	check(request, 2, true)
	run["conclusion"] = "success"
	check(request, 1, false)
	run["status"], run["conclusion"] = "in_progress", "failure"
	check(request, 1, false)
	run["status"] = "completed"
	request.Confirmation = strings.Repeat("e", 64)
	check(request, 2, false)
	request.Confirmation = a.Confirmation
	valueObject(journal, "data")["record"] = " " + payload
	check(request, 2, false)
}

func actualBudgetOffsiteTransferFixture(t *testing.T) (actualBudgetOffsiteAttempt, object, object, object) {
	t.Helper()
	a := actualBudgetOffsiteRecoveryFixture(t)
	expected, err := a.expectedAssets()
	if err != nil {
		t.Fatal(err)
	}
	desired := expected[len(expected)-1].desired
	restore := maps.Clone(desired)
	meta, spec := maps.Clone(valueObject(restore, "metadata")), maps.Clone(valueObject(restore, "spec"))
	restoreID, claimID := a.asset("restore"), a.asset("claim")
	meta["uid"], meta["resourceVersion"] = restoreID.UID, "10"
	spec["excludedResources"] = append(slices.Clone(spec["excludedResources"].([]any)), "nodes", "events", "events.events.k8s.io",
		"backups.velero.io", "restores.velero.io", "resticrepositories.velero.io", "csinodes.storage.k8s.io",
		"volumeattachments.storage.k8s.io", "backuprepositories.velero.io")
	restore["metadata"], restore["spec"], restore["status"] = meta, spec, object{"phase": "PartiallyFailed"}
	podUID := "42345678-9abc-4def-8123-456789012301"
	transfer := object{"apiVersion": "velero.io/v1", "kind": "PodVolumeRestore", "metadata": object{
		"name": "download", "namespace": "velero", "resourceVersion": "2", "uid": "abcd5678-9abc-4def-8123-456789012345",
		"labels":          object{"velero.io/restore-name": restoreID.Name, "velero.io/restore-uid": restoreID.UID, "velero.io/pvc-uid": claimID.UID, "velero.io/pod-uid": podUID},
		"ownerReferences": []any{object{"apiVersion": "velero.io/v1", "kind": "Restore", "controller": true, "name": restoreID.Name, "uid": restoreID.UID}},
	}, "spec": object{"pod": object{"kind": "Pod", "name": a.Observation.Archived.Pod.Name, "namespace": claimID.Namespace, "uid": podUID},
		"sourceNamespace": actualBudgetNamespace, "uploaderType": "kopia", "volume": "data",
		"snapshotID": a.Observation.Backup.Snapshot, "backupStorageLocation": a.Observation.Backup.Location.Name},
		"status": object{"phase": "Failed"}}
	return a, desired, restore, transfer
}

func TestActualBudgetOffsiteRecoveryRequiresStoppedExactTransfer(t *testing.T) {
	a, desired, restore, transfer := actualBudgetOffsiteTransferFixture(t)
	stopped := func(restore object, transfers []object) bool {
		current, ok := selectActualBudgetOffsiteTransfer(a, desired, restore, transfers)
		return ok && actualBudgetOffsiteTransferStopped(current)
	}
	if !stopped(restore, []object{transfer}) {
		t.Fatal("terminal transfer refused")
	}
	if stopped(restore, []object{transfer, transfer}) || stopped(nil, []object{}) {
		t.Fatal("duplicate transfer or missing Restore admitted before retirement intent")
	}
	valueObject(transfer, "status")["phase"] = "InProgress"
	if stopped(restore, []object{transfer}) {
		t.Fatal("an in-progress transfer was admitted")
	}
	valueObject(transfer, "status")["phase"] = "Failed"
	valueObject(transfer, "spec")["snapshotID"] = strings.Repeat("d", 32)
	if stopped(restore, []object{transfer}) {
		t.Fatal("a foreign archive was admitted")
	}
	a.Recovery = &actualBudgetOffsiteRetirement{}
	if !stopped(nil, []object{}) || stopped(nil, []object{transfer}) {
		t.Fatal("retry must verify absence of the Restore and its transfer")
	}
}

func TestActualBudgetOffsiteRestoreBindsTheControllerSchedule(t *testing.T) {
	a, unscheduled, restore, _ := actualBudgetOffsiteTransferFixture(t)
	id := a.asset("restore")
	if !filesystemReplayRestoreMatches(restore, unscheduled, id, actualBudgetReplayOwner, a.Run) {
		t.Fatal("the unscheduled restore was refused")
	}
	a.Observation.BackupSchedule = "daily-full"
	assets, err := a.Observation.replayAssets(a.Run, "docker.io/velero/velero@sha256:"+a.HelperDigest)
	if err != nil {
		t.Fatal(err)
	}
	spec, meta := valueObject(restore, "spec"), valueObject(restore, "metadata")
	meta["annotations"] = value(assets.restore, "metadata", "annotations")
	spec["scheduleName"] = "daily-full"
	if value(assets.restore, "spec", "scheduleName") != nil ||
		!filesystemReplayRestoreMatches(restore, assets.restore, id, actualBudgetReplayOwner, a.Run) {
		t.Fatal("the exact schedule added by Velero was refused")
	}
	spec["scheduleName"] = "different-schedule"
	if filesystemReplayRestoreMatches(restore, assets.restore, id, actualBudgetReplayOwner, a.Run) {
		t.Fatal("an unrelated schedule was admitted")
	}
	spec["scheduleName"] = "daily-full"
	spec["backupName"] = "different-backup"
	if filesystemReplayRestoreMatches(restore, assets.restore, id, actualBudgetReplayOwner, a.Run) {
		t.Fatal("a different backup was admitted under the same schedule")
	}
}

func TestActualBudgetOffsiteRecoveryCancelsOnlyTheExactUnstartedTransfer(t *testing.T) {
	a, desired, restore, transfer := actualBudgetOffsiteTransferFixture(t)
	j := actualBudgetOffsiteJournal{Attempt: a}
	status := valueObject(transfer, "status")
	status["phase"] = "New"
	patches, transferReads := 0, 0
	foreign := false
	c := client{context: "admin@prod", run: func(_ context.Context, input []byte, program string, args ...string) ([]byte, error) {
		if program == "git" {
			if foreign {
				t.Fatal("foreign transfer escaped selection")
			}
			return []byte(a.Source + "\trefs/heads/main\n"), nil
		}
		if program != "kubectl" {
			t.Fatalf("unexpected command %s", program)
		}
		if slices.Contains(args, "get") && slices.Contains(args, "restores.velero.io") {
			return json.Marshal(restore)
		}
		if slices.Contains(args, "get") && slices.Contains(args, "podvolumerestores.velero.io") {
			transferReads++
			if foreign && transferReads > 1 {
				t.Fatal("foreign transfer was polled")
			}
			return json.Marshal(object{"items": []object{transfer}})
		}
		if slices.Contains(args, "patch") && slices.Contains(args, "podvolumerestores.velero.io") {
			patches++
			var got []object
			want := append(identityTests(transfer), object{"op": "add", "path": "/spec/cancel", "value": true})
			if json.Unmarshal(input, &got) != nil || !recoveryJSONEqual(got, want) {
				t.Fatalf("cancel request differs from the exact observed transfer")
			}
			valueObject(transfer, "spec")["cancel"] = true
			status["phase"] = "Canceled"
			return []byte("podvolumerestore.velero.io/download\n"), nil
		}
		return nil, errors.New("unexpected Kubernetes request")
	}}
	if err := j.cancelActualBudgetOffsiteTransfer(t.Context(), c, a.Source, desired); err != nil || patches != 1 {
		t.Fatalf("exact transfer cancellation was not confirmed: %v", err)
	}
	_, _, _, transfer = actualBudgetOffsiteTransferFixture(t)
	valueObject(transfer, "status")["phase"] = "New"
	valueObject(transfer, "spec", "pod")["uid"] = a.Observation.Archived.Pod.UID
	valueObject(transfer, "metadata", "labels")["velero.io/pod-uid"] = a.Observation.Archived.Pod.UID
	transferReads, foreign = 0, true
	if err := j.cancelActualBudgetOffsiteTransfer(t.Context(), c, a.Source, desired); err == nil || patches != 1 || transferReads != 1 {
		t.Fatal("a foreign Pod transfer reached cancellation or polling")
	}
}

func TestActualBudgetOffsiteRecoveryWaitsForAnExistingCancellation(t *testing.T) {
	a, desired, restore, transfer := actualBudgetOffsiteTransferFixture(t)
	j := actualBudgetOffsiteJournal{Attempt: a}
	valueObject(transfer, "status")["phase"] = "Canceling"
	valueObject(transfer, "spec")["cancel"] = true
	reads := 0
	c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
		if program != "kubectl" || len(args) < 4 || args[2] != "get" || len(data) != 0 {
			t.Fatalf("resumed cancellation attempted a write: %s %v", program, args)
		}
		switch args[3] {
		case "restores.velero.io":
			return json.Marshal(restore)
		case "podvolumerestores.velero.io":
			reads++
			if reads > 1 {
				valueObject(transfer, "status")["phase"] = "Canceled"
			}
			return json.Marshal(object{"items": []object{transfer}})
		default:
			return nil, errors.New("unexpected Kubernetes read")
		}
	}}
	if err := j.cancelActualBudgetOffsiteTransfer(t.Context(), c, a.Source, desired); err != nil || reads != 2 {
		t.Fatalf("could not resume the exact pending cancellation: reads=%d err=%v", reads, err)
	}
}

func TestActualBudgetOffsiteRecoveryDistinguishesExpirationFromEarlyLoss(t *testing.T) {
	a := actualBudgetOffsiteRecoveryFixture(t).Observation
	expiry := time.Date(2026, 12, 27, 2, 0, 0, 0, time.UTC)
	a.BackupExpiresAt = expiry.Format(time.RFC3339)
	if expired, err := actualBudgetOffsiteArchiveExpired(a, nil, nil, expiry.Add(-time.Minute)); expired || err == nil {
		t.Fatal("missing archive before verified expiry was accepted")
	}
	if expired, err := actualBudgetOffsiteArchiveExpired(a, nil, nil, expiry); !expired || err != nil {
		t.Fatal("exact expired archive could not be retired")
	}
	extended := object{"metadata": object{"name": a.Backup.Parent.Name, "namespace": a.Backup.Parent.Namespace, "uid": a.Backup.Parent.UID},
		"status": object{"expiration": expiry.Add(time.Hour).Format(time.RFC3339)}}
	if expired, err := actualBudgetOffsiteArchiveExpired(a, extended, nil, expiry); expired || err == nil {
		t.Fatal("a missing transfer for an extended backup was treated as expired")
	}
}

func TestActualBudgetOffsiteArchiveRechecksCustody(t *testing.T) {
	for _, drift := range []string{"", "deleting backup", "changed prefix", "replaced location", "unavailable location",
		"changed repository", "replaced repository", "unready repository", "terminating repository", "missing repository"} {
		t.Run(drift, func(t *testing.T) {
			a := actualBudgetOffsiteRecoveryFixture(t)
			now := time.Now().UTC().Truncate(time.Second)
			expiry := now.Add(30 * time.Minute)
			a.Observation.BackupExpiresAt = expiry.Format(time.RFC3339)
			a.Observation.BackupSchedule = "daily"
			backup := &a.Observation.Backup
			location := rustFSObject("velero.io/v1", "BackupStorageLocation", "velero", "default", 44,
				object{"default": true, "accessMode": "ReadWrite", "provider": "aws",
					"objectStorage": object{"bucket": "fixture", "prefix": "velero"},
					"config":        object{"s3Url": "https://" + strings.Repeat("a", 32) + ".r2.cloudflarestorage.com"}},
				object{"phase": "Available", "lastValidationTime": now.Add(-time.Minute).Format(time.RFC3339)})
			valueObject(location, "metadata")["annotations"] = object{"meta.helm.sh/release-name": "velero", "meta.helm.sh/release-namespace": "velero"}
			repo := rustFSObject("velero.io/v1", "BackupRepository", "velero", "fixture-repo", 34,
				object{"volumeNamespace": actualBudgetNamespace, "backupStorageLocation": "default", "repositoryType": "kopia"},
				object{"phase": "Ready"})
			valueObject(repo, "metadata")["labels"] = object{"velero.io/volume-namespace": actualBudgetNamespace,
				"velero.io/storage-location": "default", "velero.io/repository-type": "kopia"}
			var err error
			backup.Location, backup.LocationSpec, err = verifySeedBackupLocation(location, now)
			if err != nil {
				t.Fatal(err)
			}
			backup.Repository = benchmarkIdentity(repo)
			backup.RepositorySpec, err = seedSpecDigest(repo)
			if err != nil {
				t.Fatal(err)
			}
			parent := object{"metadata": object{"name": backup.Parent.Name, "namespace": "velero", "uid": backup.Parent.UID, "resourceVersion": "10",
				"labels": object{"velero.io/schedule-name": a.Observation.BackupSchedule}},
				"status": object{"phase": "Completed", "expiration": a.Observation.BackupExpiresAt}}
			transfer := object{"metadata": object{"name": backup.Transfer.Name, "namespace": "velero", "uid": backup.Transfer.UID, "resourceVersion": "11"},
				"status": object{"phase": "Completed", "snapshotID": backup.Snapshot, "completionTimestamp": now.Add(-time.Hour).Format(time.RFC3339)}}
			repos := []any{repo}
			switch drift {
			case "deleting backup":
				valueObject(parent, "status")["phase"] = "Deleting"
			case "changed prefix":
				valueObject(location, "spec", "objectStorage")["prefix"] = "elsewhere"
			case "replaced location":
				valueObject(location, "metadata")["uid"] = rustFSFixtureUID(45)
			case "unavailable location":
				valueObject(location, "status")["phase"] = "Unavailable"
			case "changed repository":
				valueObject(repo, "spec")["maintenanceFrequency"] = "168h0m0s"
			case "replaced repository":
				valueObject(repo, "metadata")["uid"] = rustFSFixtureUID(35)
			case "unready repository":
				valueObject(repo, "status")["phase"] = "NotReady"
			case "terminating repository":
				valueObject(repo, "metadata")["deletionTimestamp"] = now.Format(time.RFC3339)
			case "missing repository":
				repos = []any{}
			}
			c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
				if data != nil || program != "kubectl" || len(args) < 4 || args[2] != "get" {
					t.Fatalf("unexpected archive request %s %v", program, args)
				}
				switch args[3] {
				case "backups.velero.io":
					return json.Marshal(parent)
				case "podvolumebackups.velero.io":
					return json.Marshal(transfer)
				case "backupstoragelocations.velero.io":
					return json.Marshal(location)
				case "backuprepositories.velero.io":
					return json.Marshal(object{"items": repos})
				default:
					t.Fatalf("unexpected archive resource: %s", args[3])
					return nil, nil
				}
			}}
			got, err := (actualBudgetOffsiteJournal{Attempt: a}).readActualBudgetOffsiteArchiveExpiry(t.Context(), c)
			if drift == "" && (err != nil || !got.Equal(expiry)) || drift != "" && (err == nil || !got.IsZero()) {
				t.Fatalf("unexpected deletion permit: expiry=%v, error=%v", got, err)
			}
		})
	}
}

func TestActualBudgetOffsiteReclaimPreservesTheClaimAfterArchiveExpiry(t *testing.T) {
	for _, trial := range []struct {
		name        string
		policy      string
		expireAt    int
		wantPatches []string
	}{
		{name: "expiry before policy change", policy: "Retain", expireAt: 1},
		{name: "expiry after waiting for CSI", policy: "Retain", expireAt: 2, wantPatches: []string{"Delete", "Retain"}},
		{name: "expired retry with previous policy change", policy: "Delete", expireAt: 1, wantPatches: []string{"Retain"}},
		{name: "live archive permits deletion", policy: "Retain", wantPatches: []string{"Delete"}},
	} {
		t.Run(trial.name, func(t *testing.T) {
			attempt := actualBudgetOffsiteRecoveryFixture(t)
			claimID := attempt.asset("claim")
			pvName := "pvc-" + claimID.UID
			storage := filesystemReplayStorage{
				Claim:  claimID,
				PV:     benchmarkResource{Name: pvName, UID: "12345678-9abc-4def-8123-456789012340"},
				Volume: benchmarkResource{Name: pvName, Namespace: "longhorn-system", UID: "12345678-9abc-4def-8123-456789012341"},
			}
			claim := object{"metadata": object{"name": claimID.Name, "namespace": claimID.Namespace, "uid": claimID.UID, "resourceVersion": "1"}}
			claimRef := object{"name": claimID.Name, "namespace": claimID.Namespace, "uid": claimID.UID}
			pv := object{
				"metadata": object{"name": pvName, "uid": storage.PV.UID, "resourceVersion": "2", "finalizers": []any{csiReclaimFinalizer}},
				"spec":     object{"claimRef": claimRef, "persistentVolumeReclaimPolicy": trial.policy},
			}
			expiry := time.Now().Add(time.Hour)
			archiveExpired := errors.New("archive expired in test")
			archiveReads, deletes := 0, 0
			var patches []string
			c := client{context: "admin@prod", run: func(ctx context.Context, input []byte, program string, args ...string) ([]byte, error) {
				if program == "git" {
					return []byte(attempt.Source + "\trefs/heads/main\n"), nil
				}
				if program != "kubectl" {
					t.Fatalf("unexpected command %s", program)
				}
				switch {
				case slices.Contains(args, "patch") && slices.Contains(args, "persistentvolume"):
					var got []object
					if json.Unmarshal(input, &got) != nil || len(got) != 5 {
						t.Fatalf("invalid reclaim policy patch: %s", input)
					}
					next := text(got[4], "value")
					want := append(identityTests(pv),
						object{"op": "test", "path": "/spec/claimRef", "value": claimRef},
						object{"op": "test", "path": "/spec/persistentVolumeReclaimPolicy", "value": text(pv, "spec", "persistentVolumeReclaimPolicy")},
						object{"op": "replace", "path": "/spec/persistentVolumeReclaimPolicy", "value": next})
					if !recoveryJSONEqual(got, want) || next != "Retain" && next != "Delete" {
						t.Fatalf("reclaim policy patch did not bind the exact PV and claim")
					}
					patches = append(patches, next)
					valueObject(pv, "spec")["persistentVolumeReclaimPolicy"] = next
					return nil, nil
				case slices.Contains(args, "delete"):
					if deadline, ok := ctx.Deadline(); !ok || !deadline.Equal(expiry.Add(-time.Minute)) || archiveReads != 2 {
						t.Fatal("PVC deletion was not bounded by the archive deadline and final observation")
					}
					path := "--raw=/api/v1/namespaces/" + claimID.Namespace + "/persistentvolumeclaims/" + claimID.Name
					var got object
					if !slices.Contains(args, path) || json.Unmarshal(input, &got) != nil ||
						text(got, "preconditions", "uid") != claimID.UID || text(got, "preconditions", "resourceVersion") != "1" {
						t.Fatal("delete did not target the exact observed PVC")
					}
					deletes++
					return nil, nil
				case slices.Contains(args, "get") && slices.Contains(args, "persistentvolumeclaim"):
					return json.Marshal(claim)
				case slices.Contains(args, "get") && slices.Contains(args, "persistentvolume"):
					return json.Marshal(pv)
				case slices.Contains(args, "get") && deletes == 1:
					return []byte(`{"items":[]}`), nil
				}
				t.Fatalf("unexpected Kubernetes request %v", args)
				return nil, nil
			}}
			err := reclaimActualBudgetOffsiteScratch(t.Context(), c, attempt.Source, trial.policy, storage,
				func(_ context.Context, policy string) (object, object, error) {
					if text(pv, "spec", "persistentVolumeReclaimPolicy") != policy {
						return nil, nil, errors.New("unexpected reclaim policy")
					}
					return pv, claim, nil
				},
				func(context.Context) (time.Time, error) {
					archiveReads++
					if archiveReads == trial.expireAt {
						return time.Time{}, archiveExpired
					}
					if archiveReads == 2 {
						return expiry.Add(-time.Minute), nil
					}
					return expiry, nil
				})
			if !slices.Equal(patches, trial.wantPatches) {
				t.Fatalf("reclaim policy changed to %v, want %v", patches, trial.wantPatches)
			}
			if trial.expireAt == 0 {
				if err != nil || deletes != 1 {
					t.Fatalf("valid archive could not retire its exact scratch claim: deletes=%d err=%v", deletes, err)
				}
			} else if !errors.Is(err, archiveExpired) || deletes != 0 || text(pv, "spec", "persistentVolumeReclaimPolicy") != "Retain" {
				t.Fatalf("expired archive did not preserve the scratch claim: deletes=%d err=%v", deletes, err)
			}
		})
	}
}

func TestActualBudgetOffsiteRecoveryCannotRecordTheServingBackend(t *testing.T) {
	a := actualBudgetOffsiteRecoveryFixture(t)
	name := "pvc-" + a.asset("claim").UID
	receipt := actualBudgetOffsiteRetirement{
		PV:     benchmarkResource{Name: name, UID: "12345678-9abc-4def-8123-456789012340"},
		Volume: benchmarkResource{Name: name, Namespace: "longhorn-system", UID: "12345678-9abc-4def-8123-456789012341"},
	}
	a.Recovery = &receipt
	if _, err := a.payload(); err != nil {
		t.Fatal(err)
	}
	completed := receipt
	completed.Complete = true
	if !completed.advances(receipt) {
		t.Fatal("exact receipt could not be completed")
	}
	unbound := actualBudgetOffsiteRetirement{Pod: receipt.Pod}
	if !receipt.advances(unbound) || unbound.advances(receipt) || completed.advances(unbound) {
		t.Fatal("journal must record the newly bound identities before completion without forgetting existing ones")
	}
	receipt.PV.UID = a.Observation.PV.UID
	if _, err := a.payload(); err == nil || completed.completes(receipt) {
		t.Fatal("journal admitted the serving PV UID")
	}
}
