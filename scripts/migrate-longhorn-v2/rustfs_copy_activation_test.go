package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestRustFSRechecksNativeDiskRegistration(t *testing.T) {
	storage := cnpgStorageEnvironment{Activation: benchmarkResource{UID: rustFSFixtureUID(25)}}
	var nodes []object
	for i, selection := range temporaryV2Selections {
		name := "test-node-" + selection
		node := rustFSObject("longhorn.io/v1beta2", "Node", "longhorn-system", name, i+30, nil, nil)
		metadata := valueObject(node, "metadata")
		disk := cnpgRecoveryDiskBinding{Node: name, Selection: selection, NodeUID: benchmarkIdentity(node).UID,
			DiskUUID: rustFSFixtureUID(i + 40), InstanceManager: "instance-manager-v2"}
		metadata["annotations"] = object{temporaryActivationOwner: storage.Activation.UID}
		metadata["labels"] = object{migrationEnabledLabel: "true"}
		node["spec"] = object{"allowScheduling": true, "evictionRequested": false, "disks": blockDisksFor(temporaryRawID(selection))}
		node["status"] = object{"diskStatus": object{"longhorn-v2": object{
			"diskUUID": disk.DiskUUID, "instanceManagerName": disk.InstanceManager,
			"conditions": []any{object{"type": "Ready", "status": "True"}},
		}}}
		nodes = append(nodes, node)
		storage.Disks = append(storage.Disks, disk)
	}
	c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
		if program != "kubectl" || data != nil || strings.Join(args[2:], " ") != "get nodes.longhorn.io --output=json --namespace=longhorn-system" {
			t.Fatalf("unexpected command: %s %v", program, args)
		}
		return json.Marshal(object{"items": nodes})
	}}
	if err := c.verifyRustFSRegisteredDisks(t.Context(), storage); err != nil {
		t.Fatal(err)
	}
	t.Run("attached disk on its own worker", func(t *testing.T) {
		withAttached := storage
		const index = 1
		disk := storage.Disks[index]
		if attachedTemporaryPoolRole(disk.Selection) != "v1" {
			t.Fatal("fixture requires an attached-capacity worker")
		}
		disk.DiskName, disk.DiskUUID = temporaryAttachedDiskName, rustFSFixtureUID(52)
		withAttached.Disks = append(withAttached.Disks, disk)
		node := nodes[index]
		spec := valueObject(node, "spec", "disks")
		status := valueObject(node, "status", "diskStatus")
		annotations := valueObject(node, "metadata", "annotations")
		spec[disk.DiskName] = attachedRegistrationDiskSpec(true)
		status[disk.DiskName] = object{"diskUUID": disk.DiskUUID, "instanceManagerName": disk.InstanceManager,
			"conditions": []any{object{"type": "Ready", "status": "True"}}}
		annotations[attachedRegistrationOwner] = rustFSFixtureUID(54)
		defer func() {
			delete(spec, disk.DiskName)
			delete(status, disk.DiskName)
			delete(annotations, attachedRegistrationOwner)
		}()
		if err := c.verifyRustFSRegisteredDisks(t.Context(), withAttached); err != nil {
			t.Fatal(err)
		}
		delete(annotations, attachedRegistrationOwner)
		if err := c.verifyRustFSRegisteredDisks(t.Context(), withAttached); err == nil {
			t.Fatal("the additional disk without its own registration must be refused")
		}
	})
	delete(valueObject(nodes[0], "spec", "disks"), "longhorn-v2")
	if err := c.verifyRustFSRegisteredDisks(t.Context(), storage); err == nil {
		t.Fatal("a stale Replica disk ID must not replace a live registration")
	}
}

func TestRustFSTerminalCannotConfirmADeletedOriginalFence(t *testing.T) {
	_, r := rustFSActivationFixture(t)
	r.RetainedClaimFence = benchmarkFenceReceipt{PolicyUID: rustFSFixtureUID(30), BindingUID: rustFSFixtureUID(31)}
	policy := rustFSRetainedClaimFence(r)
	metadata := valueObject(policy, "metadata")
	metadata["uid"], metadata["resourceVersion"] = r.RetainedClaimFence.PolicyUID, "41"
	bindingChecked := false
	source := strings.Repeat("c", 40)
	c := client{context: "admin@prod", run: func(_ context.Context, data []byte, program string, args ...string) ([]byte, error) {
		if program == "git" {
			return []byte(source + "\trefs/heads/main\n"), nil
		}
		if program != "kubectl" || data != nil {
			t.Fatalf("unexpected command: %s %v", program, args)
		}
		name := text(policy, "metadata", "name")
		switch strings.Join(args[2:], " ") {
		case "get " + reclaimPolicyKind + " " + name + " --output=json":
			return json.Marshal(policy)
		case "get " + reclaimBindingKind + " " + name + " --output=json":
			bindingChecked = true
			return nil, errRustFSCopy
		default:
			t.Fatalf("completion continued past the missing original fence: %v", args)
			return nil, nil
		}
	}}
	if err := c.confirmRustFSV2Serving(t.Context(), r, source); err == nil || !bindingChecked {
		t.Fatalf("missing binding must block completion: checked=%t, error=%v", bindingChecked, err)
	}
}

func TestRustFSRepointPreservesTheStoppedWriterBoundary(t *testing.T) {
	tests := []struct {
		name   string
		change func(object, *rustFSCopyRecord)
	}{
		{name: "owned zero-replica writer"},
		{name: "prior phase", change: func(_ object, r *rustFSCopyRecord) { r.Phase = "copy-verified" }},
		{name: "another Deployment", change: func(dep object, _ *rustFSCopyRecord) {
			valueObject(dep, "metadata")["uid"] = rustFSFixtureUID(25)
		}},
		{name: "original still terminating", change: func(dep object, _ *rustFSCopyRecord) {
			valueObject(dep, "status")["terminatingReplicas"] = float64(1)
		}},
		{name: "another owner on the template", change: func(dep object, _ *rustFSCopyRecord) {
			valueObject(dep, "spec", "template", "metadata", "annotations")[rustFSCopyOwner] = "different"
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dep, record := rustFSActivationFixture(t)
			if tt.change != nil {
				tt.change(dep, &record)
			}
			changes, err := rustFSRepointDeploymentChanges(dep, record)
			if tt.change != nil {
				if err == nil || len(changes) != 0 {
					t.Fatal("an unsafe writer admitted a repoint")
				}
				return
			}
			if err != nil || len(changes) != 6 || text(changes[0], "op") != "test" ||
				text(changes[0], "path") != "/spec/replicas" || value(changes[0], "value") != 0 ||
				text(changes[3], "value") != rustFSTarget || text(changes[4], "value", "type") != "Recreate" ||
				text(changes[5], "value", "example.test/preserve") != "yes" {
				t.Fatalf("the patch must repoint only the exact stopped writer: %v", err)
			}
		})
	}
}

func TestRustFSCopyJournalRequiresAnOwnedWriterBeforeV2Start(t *testing.T) {
	_, current := rustFSActivationFixture(t)
	start := current
	start.Phase = "v2-start-requested"
	if current.accepts(start) {
		t.Fatal("the target must not start before the exact writer and fence are recorded")
	}
	writer := current
	writer.ActivationReplicaSet = benchmarkResource{Name: "rustfs-new-template", UID: rustFSFixtureUID(25), Namespace: rustFSNamespace}
	if !current.accepts(writer) {
		t.Fatal("the exact new ReplicaSet should be recordable")
	}
	policy := writer
	policy.ActivationFence.PolicyUID = rustFSFixtureUID(26)
	bound := policy
	bound.ActivationFence.BindingUID = rustFSFixtureUID(27)
	start = bound
	start.Phase = "v2-start-requested"
	if !writer.accepts(policy) || !policy.accepts(bound) || !bound.accepts(start) {
		t.Fatal("record the owner, policy and binding before the first V2 write")
	}
	verified := start
	verified.Phase = "v2-verified"
	verified.ServingPod = benchmarkResource{Name: "rustfs-new-template-abcde", UID: rustFSFixtureUID(28), Namespace: rustFSNamespace}
	verified.ServingContainer = "containerd://" + strings.Repeat("d", 64)
	verified.V2ObjectWitness = strings.Repeat("e", 64)
	retainedPolicy := verified
	retainedPolicy.RetainedClaimFence.PolicyUID = rustFSFixtureUID(30)
	retained := retainedPolicy
	retained.RetainedClaimFence.BindingUID = rustFSFixtureUID(31)
	serving := retained
	serving.Phase = "serving-v2"
	if bound.accepts(verified) || !start.accepts(verified) || start.accepts(serving) || verified.accepts(serving) ||
		!verified.accepts(retainedPolicy) || !retainedPolicy.accepts(retained) || !retained.accepts(serving) {
		t.Fatal("start intent and verified data must both precede opening the Service")
	}
	replacement := retained
	replacement.ServingPod = benchmarkResource{Name: "rustfs-new-template-replacement", UID: rustFSFixtureUID(32), Namespace: rustFSNamespace}
	replacement.ServingContainer = "containerd://" + strings.Repeat("e", 64)
	replacement.V2ObjectWitness = strings.Repeat("f", 64)
	if verified.accepts(replacement) || !retained.accepts(replacement) {
		t.Fatal("renewing the held writer proof requires the retained source fence")
	}
	replacement.Digest = strings.Repeat("f", 64)
	if retained.accepts(replacement) {
		t.Fatal("renewing the writer proof cannot change the verified copy")
	}
	restore := bound
	restore.Restore.Requested = true
	if !bound.accepts(restore) {
		t.Fatal("the stopped original may be restored before the V2 start receipt")
	}
	restore = start
	restore.Restore.Requested = true
	if rustFSCanRestoreStoppedOriginal(start) || start.accepts(restore) {
		t.Fatal("an uncertain or completed first V2 write must forbid original activation")
	}
	rebind := start
	rebind.ActivationReplacement = benchmarkResource{Name: start.ActivationReplicaSet.Name, UID: rustFSFixtureUID(33), Namespace: rustFSNamespace}
	rebound := start
	rebound.ActivationReplicaSet = rebind.ActivationReplacement
	if start.accepts(rebound) || !start.accepts(rebind) || !rebind.accepts(rebound) ||
		rebind.accepts(verified) || rustFSCanRestoreStoppedOriginal(rebound) {
		t.Fatal("an interrupted activation must rebind exactly the recorded replacement V2 writer")
	}
	otherAttempt := serving
	otherAttempt.AttemptRun = "12345678908"
	if serving.accepts(otherAttempt) {
		t.Fatal("a terminal serving receipt must not be rearmed")
	}
}

func TestRustFSOriginalRecoveryCannotRepointAnActiveWriter(t *testing.T) {
	dep, record := rustFSActivationFixture(t)
	record.Restore.Requested = true
	changes, err := rustFSOriginalRestoreTemplateChanges(dep, record)
	if err != nil || len(changes) != 5 || text(changes[2], "value") != rustFSClaim ||
		text(changes[4], "value", rustFSOriginalRestoreOwner) != record.Run+":"+record.Source {
		t.Fatalf("the stopped original must target only its retained claim: %v", err)
	}
	valueObject(dep, "spec")["replicas"] = float64(1)
	if _, err := rustFSOriginalRestoreTemplateChanges(dep, record); err == nil {
		t.Fatal("a running writer must block original recovery repointing")
	}
}

func TestRustFSEarlyRollbackIntentBlocksShutdown(t *testing.T) {
	_, current := rustFSActivationFixture(t)
	current.Phase, current.StopRequested, current.Exited = "marker-observed", 0, 0
	current.Copy, current.Digest = benchmarkResource{}, ""
	rollback := current
	rollback.EarlyRestore = true
	if !current.accepts(rollback) {
		t.Fatal("the current attempt must be able to record early rollback intent")
	}
	stop := rollback
	stop.Phase, stop.StopRequested = "source-stop-requested", rollback.MarkerTime+1
	if rollback.accepts(stop) {
		t.Fatal("the pending rollback cannot advance toward source shutdown")
	}
	intent := stop
	intent.EarlyRestore = false
	if !current.accepts(intent) || !intent.accepts(stop) {
		t.Fatal("a recorded stop intent must permit recovery while the original is still running")
	}
	terminal := rollback
	terminal.Phase = "original-serving"
	cleaned := rollback
	cleaned.EarlyCleanupComplete = true
	terminalAfterCleanup := cleaned
	terminalAfterCleanup.Phase = "original-serving"
	if current.accepts(terminal) || rollback.accepts(terminal) || !rollback.accepts(cleaned) ||
		!cleaned.accepts(terminalAfterCleanup) {
		t.Fatal("a rollback must record cleanup before certifying the original writer")
	}
	cleaned = stop
	cleaned.EarlyCleanupComplete = true
	terminalAfterCleanup = cleaned
	terminalAfterCleanup.Phase = "original-serving"
	if !stop.accepts(cleaned) || !cleaned.accepts(terminalAfterCleanup) {
		t.Fatal("the rollback must preserve the recorded but unexercised stop intent")
	}
}

func TestRustFSEarlyRollbackCanReverseTheOwnedScaleBeforeDeletion(t *testing.T) {
	for _, trial := range []string{"still running", "restarted", "deleting", "replaced", "foreign hold", "different deployment generation", "missing intent"} {
		t.Run(trial, func(t *testing.T) {
			deployment, r := rustFSActivationFixture(t)
			r.Phase, r.Exited, r.EarlyRestore = "source-stop-requested", 0, true
			r.Copy, r.Digest = benchmarkResource{}, ""
			pod := rustFSServingFixture().pods[0]
			valueObject(pod, "metadata")["finalizers"] = []any{rustFSCopyExitHold}
			valueObject(pod, "metadata")["annotations"] = object{rustFSCopyOwner: r.Run + ":" + r.Source}
			switch trial {
			case "restarted":
				value(pod, "status", "containerStatuses").([]any)[0].(object)["containerID"] = "containerd://" + strings.Repeat("d", 64)
			case "deleting":
				valueObject(pod, "metadata")["deletionTimestamp"] = "2026-12-04T20:00:02Z"
			case "replaced":
				valueObject(pod, "metadata")["uid"] = rustFSFixtureUID(52)
			case "foreign hold":
				valueObject(pod, "metadata", "annotations")[rustFSCopyOwner] = "foreign"
			case "different deployment generation":
				valueObject(deployment, "metadata")["generation"] = float64(3)
			case "missing intent":
				r.EarlyRestore = false
			}
			changes, err := rustFSReverseStopChanges(deployment, pod, r)
			allowed := trial == "still running" || trial == "restarted"
			if (err == nil) != allowed {
				t.Fatalf("allowed=%t, changes=%v, error=%v", allowed, changes, err)
			}
			if allowed && (len(changes) != 4 || text(changes[1], "path") != rustFSDeploymentOwnerPath ||
				text(changes[1], "value") != r.Run+":"+r.Source || value(changes[2], "value") != 1 ||
				text(changes[3], "op") != "remove") {
				t.Fatalf("reversing scale must compare and remove only the owned Deployment marker: %v", changes)
			}
		})
	}
}

func TestRustFSCopyRetryCannotReplaceVerifiedData(t *testing.T) {
	_, current := rustFSActivationFixture(t)
	current.AttemptRun = "12345678908"
	retry := current
	retry.Copy, retry.CopyRetryRun = benchmarkResource{}, current.AttemptRun
	if current.accepts(retry) {
		t.Fatal("a verified V2 copy cannot be reset")
	}
	current.Phase, current.Digest = "copy-requested", ""
	retry.Phase, retry.Digest = current.Phase, current.Digest
	if !current.accepts(retry) {
		t.Fatal("a later protected attempt can record one reset of an incomplete copy")
	}
	replacement := retry
	replacement.Copy = current.Copy
	if !retry.accepts(replacement) || replacement.accepts(retry) {
		t.Fatal("a single protected attempt cannot rearm its own retry")
	}
}

func rustFSActivationFixture(t *testing.T) (object, rustFSCopyRecord) {
	t.Helper()
	fixture := rustFSServingFixture()
	original, err := rustFSSourceIdentity(fixture)
	if err != nil {
		t.Fatal(err)
	}
	run, source := "12345678907", strings.Repeat("c", 40)
	stage := rustFSStageFixture()
	stage.Claim = benchmarkResource{Name: rustFSTarget, Namespace: rustFSNamespace, UID: rustFSFixtureUID(11)}
	stage.Probe = benchmarkResource{Name: stage.probeName(), Namespace: rustFSNamespace, UID: rustFSFixtureUID(12)}
	stage.ProbeRun = stage.AttemptRun
	volume := "pvc-" + stage.Claim.UID
	stage.PV = benchmarkResource{Name: volume, UID: rustFSFixtureUID(13)}
	stage.Volume = benchmarkResource{Name: volume, Namespace: "longhorn-system", UID: rustFSFixtureUID(14)}
	stage.Detached = true
	epoch, err := time.Parse(time.RFC3339, original.StartedAt)
	if err != nil {
		t.Fatal(err)
	}
	record := rustFSCopyRecord{
		Run: run, Source: source, AttemptRun: run, AttemptSource: source, Stage: stage, Original: original,
		StageID:    benchmarkResource{Name: rustFSStageRecordName, Namespace: "longhorn-system", UID: rustFSFixtureUID(15)},
		Service:    benchmarkResource{Name: rustFSWorkload, Namespace: rustFSNamespace, UID: rustFSFixtureUID(29)},
		Marker:     benchmarkResource{Name: "rustfs-v2-marker-" + run, Namespace: rustFSNamespace, UID: rustFSFixtureUID(16)},
		Copy:       benchmarkResource{Name: "rustfs-v2-copy-" + run, Namespace: rustFSNamespace, UID: rustFSFixtureUID(17)},
		MarkerTime: epoch.Unix(), StopRequested: epoch.Unix() + 1, Exited: epoch.Unix() + 2,
		ShutdownFence: benchmarkFenceReceipt{PolicyUID: rustFSFixtureUID(18), BindingUID: rustFSFixtureUID(19)},
		ConsumerFence: benchmarkFenceReceipt{PolicyUID: rustFSFixtureUID(20), BindingUID: rustFSFixtureUID(21)},
		PVFence:       benchmarkFenceReceipt{PolicyUID: rustFSFixtureUID(32), BindingUID: rustFSFixtureUID(33)},
		HelmFence:     benchmarkFenceReceipt{PolicyUID: rustFSFixtureUID(34), BindingUID: rustFSFixtureUID(35)},
		Digest:        strings.Repeat("d", 64), ObjectWitness: strings.Repeat("e", 64), Phase: "activation-requested",
		ReleaseSpec: strings.Repeat("f", 64),
		Backup: rustFSBackupReceipt{
			Transfer:   benchmarkResource{Name: "rustfs-transfer", UID: rustFSFixtureUID(22), Namespace: "velero"},
			Parent:     benchmarkResource{Name: "rustfs-backup", UID: rustFSFixtureUID(23), Namespace: "velero"},
			Repository: benchmarkResource{Name: "rustfs-repository", UID: rustFSFixtureUID(24), Namespace: "velero"},
			Location:   benchmarkResource{Name: "default", UID: rustFSFixtureUID(44), Namespace: "velero"}, LocationSpec: strings.Repeat("c", 64),
			RepositorySpec: strings.Repeat("b", 64), Snapshot: strings.Repeat("a", 64), Bytes: 4096,
		},
	}
	if !record.valid() {
		t.Fatal("the test requires a complete, verified copy receipt")
	}
	dep := fixture.deployment
	valueObject(dep, "metadata")["annotations"] = rustFSCopyAnnotations(dep, run, source)
	valueObject(dep, "metadata")["generation"] = float64(2)
	dep["status"] = object{"observedGeneration": float64(2)}
	spec := valueObject(dep, "spec")
	spec["replicas"] = float64(0)
	spec["strategy"] = object{"type": "RollingUpdate", "rollingUpdate": object{"maxSurge": float64(1)}}
	valueObject(spec, "template")["metadata"] = object{"annotations": object{"example.test/preserve": "yes"}}
	return dep, record
}
