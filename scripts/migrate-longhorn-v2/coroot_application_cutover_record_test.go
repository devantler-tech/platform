package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

func corootApplicationCutoverPlanFixture(t *testing.T) corootApplicationCutoverRecord {
	t.Helper()
	binding, _, _, _ := corootApplicationRebindFixture(t)
	ns := corootApplicationNamespace
	stage := binding.Stage
	stage.Before.Members[0].Pod = benchmarkResource{Name: corootApplication + "-0", Namespace: ns, UID: rustFSFixtureUID(61)}
	digest, err := corootApplicationScope(stage.Before)
	if err != nil {
		t.Fatal(err)
	}
	stage.Confirmation = digest
	backupID := func(name string, uid int) benchmarkResource {
		return benchmarkResource{Name: name, Namespace: "velero", UID: rustFSFixtureUID(uid)}
	}
	member := stage.Before.Members[0]
	backup := corootApplicationBackup{Transfer: backupID("transfer", 121), Parent: backupID("parent", 122), Repository: backupID("repo", 123),
		Location: backupID("default", 124), Claim: corootApplicationProviderDisk(member.Source).Claim, Pod: member.Pod,
		RepositorySpec: strings.Repeat("a", 64), LocationSpec: strings.Repeat("b", 64), Snapshot: strings.Repeat("c", 32),
		Bytes: 123, Completed: time.Date(2026, 12, 12, 2, 24, 23, 0, time.UTC)}
	return corootApplicationCutoverRecord{Run: binding.Run, Source: binding.Source, AttemptRun: binding.Run, AttemptSource: binding.Source,
		Phase: "planned", Executor: "coroot-storage-executor", Stage: stage, Backup: backup, Owner: binding.Owner,
		Peer: benchmarkResource{Name: corootApplication + "-1", Namespace: ns, UID: rustFSFixtureUID(62)},
		Process: corootClickHouseProcess{Container: "containerd://" + strings.Repeat("a", 64),
			StartedAt: "2026-12-12T18:00:00Z"},
	}
}

func TestCorootApplicationCutoverJournalCannotSkipStorageAndPeerProof(t *testing.T) {
	plan := corootApplicationCutoverPlanFixture(t)
	ns, stage := corootApplicationNamespace, plan.Stage
	podPolicyIntent := plan
	podPolicyIntent.Creating = "pod-policy-created"
	podPolicy := plan
	podPolicy.Phase, podPolicy.PodFence.PolicyUID = "pod-policy-created", rustFSFixtureUID(63)
	podBindingIntent := podPolicy
	podBindingIntent.Creating = "pod-binding-created"
	podBound := podPolicy
	podBound.Phase, podBound.PodFence.BindingUID = "pod-binding-created", rustFSFixtureUID(64)
	claimPolicyIntent := podBound
	claimPolicyIntent.Creating = "claim-policy-created"
	claimPolicy := podBound
	claimPolicy.Phase, claimPolicy.ClaimFence.PolicyUID = "claim-policy-created", rustFSFixtureUID(65)
	claimBindingIntent := claimPolicy
	claimBindingIntent.Creating = "claim-binding-created"
	claimBound := claimPolicy
	claimBound.Phase, claimBound.ClaimFence.BindingUID = "claim-binding-created", rustFSFixtureUID(66)
	fenced := claimBound
	fenced.Phase = "fences-ready"
	evicting := fenced
	evicting.Phase, evicting.StopRequestedAt = "eviction-requested", "2026-12-12T18:10:00Z"
	stopped := evicting
	stopped.Phase = "original-stopped"
	policyIntent := stopped
	policyIntent.Creating = "copy-policy-created"
	isolated := stopped
	isolated.Phase = "copy-policy-created"
	isolated.CopyPolicy = benchmarkResource{Name: corootApplicationCopyIsolation.Prefix + plan.Run, Namespace: ns, UID: rustFSFixtureUID(68)}
	gateIntent := isolated
	gateIntent.Creating = "copy-gate-created"
	held := isolated
	held.Phase = "copy-gate-created"
	held.CopyGate = benchmarkResource{Name: corootApplicationCopyGatePrefix + plan.Run, Namespace: ns, UID: rustFSFixtureUID(69)}
	podIntent := held
	podIntent.Creating = "copy-pod-created"
	copying := held
	copying.Phase = "copy-pod-created"
	copying.CopyPod = benchmarkResource{Name: corootApplicationCopyPodPrefix + plan.Run, Namespace: ns, UID: rustFSFixtureUID(67)}
	permitted := copying
	permitted.Phase = "copy-permitted"
	permitted.Isolation = corootClickHouseIsolationReceipt{Datapath: strings.Repeat("a", 64), PolicyRevision: 20, EndpointRevision: 19}
	copied := permitted
	copied.Phase, copied.Checksum = "copy-verified", strings.Repeat("b", 64)
	retired := copied
	retired.Phase = "copy-retired"
	releasing := retired
	releasing.Phase = "release-requested"
	released := releasing
	released.Phase = "storage-released"
	requested := released
	requested.Phase = "replacement-requested"
	replacement := requested
	replacement.Phase = "replacement-created"
	replacement.Replacement = benchmarkResource{Name: stage.Before.Members[0].Source.Claim, Namespace: ns, UID: rustFSFixtureUID(70)}
	bound := replacement
	bound.Phase = "destination-bound"
	activating := bound
	activating.Phase = "activation-requested"
	activated := activating
	activated.Phase = "activation-released"
	verified := activated
	verified.Phase = "replacement-verified"
	verified.Serving = benchmarkResource{Name: corootApplication + "-0", Namespace: ns, UID: rustFSFixtureUID(71)}
	serving := verified
	serving.Phase = "serving-v2"
	sequence := []corootApplicationCutoverRecord{plan, podPolicyIntent, podPolicy, podBindingIntent, podBound,
		claimPolicyIntent, claimPolicy, claimBindingIntent, claimBound, fenced,
		evicting, stopped, policyIntent, isolated, gateIntent, held, podIntent, copying, permitted, copied,
		retired, releasing, released, requested, replacement, bound, activating, activated, verified, serving}
	for i := 1; i < len(sequence); i++ {
		if !sequence[i-1].canAdvance(sequence[i]) {
			t.Fatalf("the verified %s phase could not advance to %s", sequence[i-1].Phase, sequence[i].Phase)
		}
		if i >= 2 && sequence[i-2].canAdvance(sequence[i]) {
			t.Fatalf("the journal skipped the required %s phase", sequence[i-1].Phase)
		}
	}
	changed := copied
	changed.Peer.UID = rustFSFixtureUID(72)
	if permitted.canAdvance(changed) {
		t.Fatal("the recorded serving peer can change during proof")
	}
	changed = copied
	changed.Checksum = ""
	if permitted.canAdvance(changed) {
		t.Fatal("a copy advanced without the authenticated checksum")
	}
	wrongGate := held
	wrongGate.CopyGate.UID = isolated.CopyPolicy.UID
	if gateIntent.canAdvance(wrongGate) {
		t.Fatal("the copy gate accepted the policy's UID")
	}
	rollback := copied
	rollback.Rollback = "requested"
	if !copied.canRollback(rollback) || rollback.canAdvance(retired) {
		t.Fatal("an early rollback must prevent further forward mutation")
	}
	tooLate := releasing
	tooLate.Rollback = "requested"
	if releasing.canRollback(tooLate) {
		t.Fatal("the original claim release prevents the pre-release rollback")
	}
	unknownAsset := podIntent
	unknownAsset.Rollback = "requested"
	if podIntent.canRollback(unknownAsset) {
		t.Fatal("rollback accepted unresolved creation intent")
	}
	changed = serving
	changed.Replacement.UID = stage.Before.Members[0].Source.ClaimUID
	if verified.canAdvance(changed) {
		t.Fatal("the original provider claim was accepted as the V2 replacement")
	}
	raw, err := json.Marshal(copied)
	if err != nil {
		t.Fatal(err)
	}
	cm := object{"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": object{"name": copied.name(), "namespace": "longhorn-system", "uid": rustFSFixtureUID(73), "resourceVersion": "8",
			"annotations": object{corootApplicationCopyOwner: copied.Run + ":" + copied.Source}},
		"data": object{"record": string(raw)}}
	observed, err := readCorootApplicationCutoverRecord(cm, 0)
	if err != nil || observed != copied {
		t.Fatalf("the durable cutover record did not round-trip: %v", err)
	}
	if _, err := readCorootApplicationCutoverRecord(cm, 1); err == nil {
		t.Fatal("the record for one ordinal was accepted for its peer")
	}
}

func TestCorootApplicationCutoverConfirmationBindsBackupAndProcess(t *testing.T) {
	plan := corootApplicationCutoverPlanFixture(t)
	digest, err := corootApplicationCutoverConfirmation(plan)
	if err != nil || !retentionDigest.MatchString(digest) {
		t.Fatalf("the confirmed scope was refused: %v", err)
	}
	observer := plan
	observer.Run, observer.AttemptRun = "71234598765", "71234598765"
	if next, err := corootApplicationCutoverConfirmation(observer); err != nil || next != digest {
		t.Fatal("observer and executor did not confirm the same native scope")
	}
	observer.Backup.Snapshot = strings.Repeat("d", 32)
	if next, err := corootApplicationCutoverConfirmation(observer); err != nil || next == digest {
		t.Fatal("the original confirmation could be reused for another snapshot")
	}
	observer = plan
	observer.Process.Container = "containerd://" + strings.Repeat("b", 64)
	if next, err := corootApplicationCutoverConfirmation(observer); err != nil || next == digest {
		t.Fatal("the original confirmation could be reused for another process")
	}
	observer = plan
	observer.Backup.Pod.UID = rustFSFixtureUID(125)
	if _, err := corootApplicationCutoverConfirmation(observer); err == nil {
		t.Fatal("a foreign backup Pod was accepted")
	}
}

func TestCorootApplicationCopyAssetReadbackRejectsReplacedOrReleasedControls(t *testing.T) {
	r := corootApplicationCutoverPlanFixture(t)
	r.Phase, r.Creating = "original-stopped", "copy-policy-created"
	r.PodFence = benchmarkFenceReceipt{PolicyUID: rustFSFixtureUID(63), BindingUID: rustFSFixtureUID(64)}
	r.ClaimFence = benchmarkFenceReceipt{PolicyUID: rustFSFixtureUID(65), BindingUID: rustFSFixtureUID(66)}
	r.StopRequestedAt = "2026-12-12T18:10:00Z"
	_, policy, err := r.creationAsset()
	if err != nil {
		t.Fatal(err)
	}
	_, observed, err := r.creationAsset()
	if err != nil {
		t.Fatal(err)
	}
	valueObject(observed, "metadata")["uid"] = rustFSFixtureUID(67)
	valueObject(observed, "metadata")["resourceVersion"] = "42"
	isolation, err := r.withCreatedAsset(policy, observed)
	if err != nil || isolation.CopyPolicy.UID != rustFSFixtureUID(67) || isolation.Creating != "" {
		t.Fatalf("the intended deny policy was refused: %v", err)
	}
	valueObject(observed, "metadata", "annotations")[corootApplicationCopyOwner] = "another-run"
	if _, err := r.withCreatedAsset(policy, observed); err == nil {
		t.Fatal("an unrelated policy was accepted under the creation intent")
	}
	isolation.Creating = "copy-gate-created"
	gate := corootApplicationCopyGate(r.Run, r.Source)
	valueObject(gate, "metadata")["uid"] = rustFSFixtureUID(68)
	valueObject(gate, "metadata")["resourceVersion"] = "43"
	if _, err := isolation.withCreatedAsset(corootApplicationCopyGate(r.Run, r.Source), gate); err != nil {
		t.Fatalf("the intended held gate was refused: %v", err)
	}
	valueObject(gate, "data")["state"] = r.Run + ":" + r.Source
	if _, err := isolation.withCreatedAsset(corootApplicationCopyGate(r.Run, r.Source), gate); err == nil {
		t.Fatal("a gate that could already allow copying was accepted")
	}
}

func TestCorootApplicationCutoverJournalRequiresNativeCompareAndSwap(t *testing.T) {
	plan := corootApplicationCutoverPlanFixture(t)
	next := plan
	next.Creating = "pod-policy-created"
	for _, trial := range []struct {
		name                string
		stale, replaceUID   bool
		conflict, lostReply bool
		wantPatches         int
	}{
		{name: "committed and read back", wantPatches: 1},
		{name: "changed plan", stale: true},
		{name: "different receipt UID", replaceUID: true},
		{name: "resourceVersion conflict", conflict: true, wantPatches: 1},
		{name: "write missing from readback", lostReply: true, wantPatches: 1},
	} {
		t.Run(trial.name, func(t *testing.T) {
			uid, otherUID := rustFSFixtureUID(77), rustFSFixtureUID(78)
			var cm object
			patches := 0
			fake := client{context: "admin@prod", run: func(_ context.Context, input []byte, executable string, args ...string) ([]byte, error) {
				if executable == "git" {
					return []byte(plan.Source + "\trefs/heads/main\n"), nil
				}
				if executable != "kubectl" || len(args) < 3 {
					t.Fatalf("unexpected command %s %v", executable, args)
				}
				switch {
				case slices.Contains(args, "create"):
					if cm != nil || json.Unmarshal(input, &cm) != nil {
						t.Fatalf("unexpected journal creation: %s", input)
					}
					metadata := valueObject(cm, "metadata")
					metadata["uid"], metadata["resourceVersion"] = uid, "8"
					return json.Marshal(cm)
				case slices.Contains(args, "get"):
					return json.Marshal(cm)
				case slices.Contains(args, "patch"):
					patches++
					var changes []object
					if json.Unmarshal(input, &changes) != nil || len(changes) != 4 ||
						text(changes[0], "path") != "/metadata/uid" || text(changes[0], "value") != uid ||
						text(changes[1], "path") != "/metadata/resourceVersion" || text(changes[1], "value") != "8" ||
						text(changes[2], "path") != "/data/record" || text(changes[2], "op") != "test" ||
						text(changes[2], "value") != text(cm, "data", "record") ||
						text(changes[3], "path") != "/data/record" || text(changes[3], "op") != "replace" {
						t.Fatalf("the journal advance was not conditional: %s", input)
					}
					if trial.conflict {
						return nil, errors.New("resourceVersion changed")
					}
					if !trial.lostReply {
						valueObject(cm, "data")["record"] = text(changes[3], "value")
						valueObject(cm, "metadata")["resourceVersion"] = "9"
					}
					return nil, nil
				default:
					t.Fatalf("unexpected journal operation: %v", args)
					return nil, nil
				}
			}}
			journal, err := beginCorootApplicationCutoverJournal(t.Context(), fake, plan)
			if err != nil {
				t.Fatal(err)
			}
			if trial.replaceUID {
				valueObject(cm, "metadata")["uid"] = otherUID
			}
			if trial.stale {
				current, err := json.Marshal(next)
				if err != nil {
					t.Fatal(err)
				}
				valueObject(cm, "data")["record"] = string(current)
			}
			err = journal.advance(t.Context(), next)
			wantSuccess := !trial.stale && !trial.replaceUID && !trial.conflict && !trial.lostReply
			if (err == nil) != wantSuccess || patches != trial.wantPatches ||
				(wantSuccess && journal.record != next || !wantSuccess && journal.record != plan) {
				t.Fatalf("journal advance error=%v, patches=%d, phase=%s", err, patches, journal.record.Phase)
			}
		})
	}
}
