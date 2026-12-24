package main

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/google/cel-go/cel"
)

func TestHistoricalRootRetirementRefusesStorageSharedWithTheArchive(t *testing.T) {
	run, source := "9012", strings.Repeat("b", 40)
	ctx := t.Context()
	c := client{run: func(context.Context, []byte, string, ...string) ([]byte, error) {
		t.Fatal("retirement attempted I/O for a conflicting volume identity")
		return nil, errors.New("retirement crossed the archive ownership boundary")
	}}
	archive := historicalRootRestoreFixture(t)
	namespace := historicalRootRestorePrefix + run
	plan := historicalRootRestorePlan{Isolation: storageCopyIsolationScope{Namespace: namespace}}
	verification := benchmarkResource{Name: "historical-root-restored-" + run, Namespace: archive.Destination.Assets.scope(), UID: rustFSFixtureUID(61)}
	archive.Destination.Claim = benchmarkResource{Name: releasedV1ArchiveDestination, Namespace: verification.Namespace, UID: rustFSFixtureUID(62)}
	archive.Destination.PV = benchmarkResource{Name: "pvc-" + rustFSFixtureUID(62), UID: rustFSFixtureUID(63)}
	archive.Destination.V2 = benchmarkResource{Name: archive.Destination.PV.Name, Namespace: "longhorn-system", UID: rustFSFixtureUID(64)}
	const volumeNS = "longhorn-system"
	for _, trial := range []struct {
		name              string
		claim, pv, volume benchmarkResource
	}{
		{"original claim UID", archive.Destination.Claim, benchmarkResource{Name: "scratch-pv", UID: rustFSFixtureUID(65)}, benchmarkResource{Name: "scratch", Namespace: volumeNS, UID: rustFSFixtureUID(66)}},
		{"original PV name", benchmarkResource{UID: rustFSFixtureUID(67)}, benchmarkResource{Name: archive.Destination.PV.Name, UID: rustFSFixtureUID(65)}, benchmarkResource{Name: "scratch", Namespace: volumeNS, UID: rustFSFixtureUID(66)}},
		{"original backend UID", benchmarkResource{UID: rustFSFixtureUID(67)}, benchmarkResource{Name: "scratch-pv", UID: rustFSFixtureUID(65)}, benchmarkResource{Name: "scratch", Namespace: volumeNS, UID: archive.Destination.V2.UID}},
	} {
		t.Run(trial.name, func(t *testing.T) {
			controls := historicalRootRestoreControls{Claim: trial.claim}
			result := historicalRootRestoreResult{PV: trial.pv, Volume: trial.volume}
			if err := retireHistoricalRootRestore(ctx, c, source, run, archive, plan, nil, controls, result, benchmarkResource{}, verification); !errors.Is(err, errHistoricalRootRestore) {
				t.Fatalf("shared storage was not refused: %v", err)
			}
		})
	}
}

func historicalRootRestoreFixture(t *testing.T) historicalRootOffsiteArchive {
	t.Helper()
	a, err := newReleasedV1ArchiveAssets("1234", strings.Repeat("a", 40), historicalRootArchiveWorker, historicalRootArchiveCapacity)
	if err != nil {
		t.Fatal(err)
	}
	proof := historicalRootArchiveProof{Run: "12345", Source: a.source, Job: "67890", Digest: strings.Repeat("b", 64)}
	proof.Binding = historicalCommitment(historicalRootLookup, historicalRootPlan, proof.Run, proof.Source, proof.Job, proof.Digest)
	return historicalRootOffsiteArchive{
		historicalRootPublishedArchive: historicalRootPublishedArchive{
			historicalRootStagedArchive: historicalRootStagedArchive{
				Destination: historicalRootDestination{Assets: a}, Proof: proof,
			},
		},
		Backup: rustFSBackupReceipt{
			Transfer:       benchmarkResource{Name: "root-offsite-fixture-child", Namespace: "velero", UID: rustFSFixtureUID(22)},
			Parent:         benchmarkResource{Name: "longhorn-historical-root-5678", Namespace: "velero", UID: rustFSFixtureUID(21)},
			Repository:     benchmarkResource{Name: "root-offsite-fixture-repo", Namespace: "velero", UID: rustFSFixtureUID(23)},
			Location:       benchmarkResource{Name: "default", Namespace: "velero", UID: rustFSFixtureUID(24)},
			RepositorySpec: strings.Repeat("b", 64), LocationSpec: strings.Repeat("c", 64),
			Snapshot: strings.Repeat("a", 64), Bytes: 2147483800,
		},
		BackupPod: benchmarkResource{Name: historicalRootBackupReader + "-5678", Namespace: a.scope(), UID: rustFSFixtureUID(11)},
		BackupRun: "5678",
	}
}

func TestHistoricalRootRestoreFenceAdmitsOnlyTheScopedReadOnlyVerifier(t *testing.T) {
	archive := historicalRootRestoreFixture(t)
	run, source, executor := "9012", strings.Repeat("b", 40), "maintenance-executor"
	helper := "docker.io/velero/velero@sha256:" + strings.Repeat("b", 64)
	plan, err := historicalRootRestoreAssets(run, source, archive, helper)
	if err != nil {
		t.Fatal(err)
	}
	policy, err := historicalRootRestoreFence(plan, archive, run, source, executor)
	if err != nil {
		t.Fatal(err)
	}
	env, err := cel.NewEnv(cel.Variable("object", cel.DynType), cel.Variable("request", cel.DynType))
	if err != nil {
		t.Fatal(err)
	}
	var rules []cel.Program
	for _, entry := range value(policy, "spec", "validations").([]any) {
		ast, issues := env.Compile(text(entry.(object), "expression"))
		if issues != nil && issues.Err() != nil {
			t.Fatal(issues.Err())
		}
		program, err := env.Program(ast)
		if err != nil {
			t.Fatal(err)
		}
		rules = append(rules, program)
	}
	for _, trial := range []struct {
		name, actor   string
		dryRun, allow bool
		change        func(object)
	}{
		{name: "Velero creates the scoped Pod", actor: openBaoAuditVeleroActor, allow: true},
		{name: "the executor can dry-run the scoped Pod", actor: executor, dryRun: true, allow: true},
		{name: "the executor cannot create the scoped Pod", actor: executor},
		{name: "different service account", actor: "system:serviceaccount:other:velero"},
		{name: "archived hook", actor: openBaoAuditVeleroActor, change: func(pod object) {
			valueObject(pod, "metadata", "annotations")["post.hook.restore.velero.io/command"] = `["/bin/false"]`
		}},
		{name: "foreign claim", actor: openBaoAuditVeleroActor, change: func(pod object) {
			mount := value(pod, "spec", "volumes").([]any)[0].(object)
			valueObject(mount, "persistentVolumeClaim")["claimName"] = releasedV1ArchiveDestination
		}},
		{name: "writable verifier", actor: openBaoAuditVeleroActor, change: func(pod object) {
			reader := value(pod, "spec", "containers").([]any)[0].(object)
			value(reader, "volumeMounts").([]any)[0].(object)["readOnly"] = false
		}},
		{name: "unbound helper", actor: openBaoAuditVeleroActor, change: func(pod object) {
			value(pod, "spec", "initContainers").([]any)[0].(object)["args"] = []any{"unbound"}
		}},
		{name: "different verifier restore UID", actor: openBaoAuditVeleroActor, change: func(pod object) {
			value(pod, "spec", "containers").([]any)[0].(object)["args"] = []any{rustFSFixtureUID(53)}
		}},
	} {
		t.Run(trial.name, func(t *testing.T) {
			pod := historicalRootRestorePod(plan, archive, run, source, rustFSFixtureUID(52))
			valueObject(pod, "spec")["serviceAccountName"] = "default"
			if trial.change != nil {
				trial.change(pod)
			}
			allowed := true
			for i, rule := range rules {
				out, _, err := rule.Eval(object{"object": pod, "request": object{
					"operation": "CREATE", "dryRun": trial.dryRun, "userInfo": object{"username": trial.actor},
				}})
				if err != nil || out.Value() != true {
					allowed = false
					if trial.allow {
						t.Errorf("scoped Pod rejected at expression %d: %v", i, err)
					}
				}
			}
			if allowed != trial.allow {
				t.Fatalf("allowed = %t, want %t", allowed, trial.allow)
			}
		})
	}
}

func TestHistoricalRootRestoreReplacesArchivedExecutionAndStorage(t *testing.T) {
	archive := historicalRootRestoreFixture(t)
	run, source := "9012", strings.Repeat("b", 40)
	helper := "docker.io/velero/velero@sha256:" + strings.Repeat("b", 64)
	plan, err := historicalRootRestoreAssets(run, source, archive, helper)
	if err != nil {
		t.Fatal(err)
	}
	namespace := plan.Isolation.Namespace
	restore := valueObject(plan.Assets.restore, "spec")
	if namespace != historicalRootRestorePrefix+run || namespace == archive.BackupPod.Namespace ||
		text(plan.Assets.claim, "spec", "storageClassName") != "longhorn-v2" ||
		text(plan.Assets.claim, "spec", "resources", "requests", "storage") != historicalRootArchiveCapacity ||
		text(restore, "backupName") != archive.Backup.Parent.Name || text(restore, "namespaceMapping", archive.BackupPod.Namespace) != namespace ||
		!reflect.DeepEqual(value(restore, "includedResources"), []any{"pods"}) ||
		!reflect.DeepEqual(value(restore, "excludedResources"), []any{"persistentvolumes", "persistentvolumeclaims"}) ||
		value(restore, "includeClusterResources") != false || value(restore, "restorePVs") != false {
		t.Fatal("restore can reach resources outside its distinct V2 destination")
	}
	var modifiers object
	if err := json.Unmarshal([]byte(text(plan.Assets.modifiers, "data", "historical-root.json")), &modifiers); err != nil {
		t.Fatal(err)
	}
	rule := value(modifiers, "resourceModifierRules").([]any)[0].(object)
	if text(rule, "conditions", "resourceNameRegex") != "^"+archive.BackupPod.Name+"$" ||
		text(rule, "conditions", "labelSelector", "matchLabels", historicalRootBackupLabel) != archive.BackupRun {
		t.Fatal("restore modifier can select a different archived Pod")
	}
	restoreUID := rustFSFixtureUID(54)
	archivedPod := object{"apiVersion": "v1", "kind": "Pod",
		"metadata": object{"name": archive.BackupPod.Name, "namespace": archive.BackupPod.Namespace, "annotations": object{"original": "true"},
			"labels": object{"foreign": "true"}, "ownerReferences": []any{object{"name": "foreign"}}, "finalizers": []any{"foreign"}},
		"spec": object{"nodeName": "previous-host", "serviceAccountName": "previous-account",
			"initContainers": []any{object{"name": "restore-wait", "command": []any{"/velero-restore-helper"}, "args": []any{restoreUID}}},
			"containers": []any{object{"name": "foreign", "image": "fixture",
				"envFrom": []any{object{"secretRef": object{"name": "source-secret"}}}}},
			"volumes": []any{archiveVolume("data", releasedV1ArchiveDestination, false)}}}
	encoded, err := json.Marshal(archivedPod)
	if err != nil {
		t.Fatal(err)
	}
	patch := filesystemReplayFixturePatch(t, rule)
	result, err := patch.Apply(encoded)
	if err != nil {
		t.Fatal(err)
	}
	var restored object
	if err := json.Unmarshal(result, &restored); err != nil {
		t.Fatal(err)
	}
	want := historicalRootRestorePod(plan, archive, run, source, restoreUID)
	gotSpec, _ := json.Marshal(value(restored, "spec"))
	wantSpec, _ := json.Marshal(value(want, "spec"))
	if string(gotSpec) != string(wantSpec) ||
		!reflect.DeepEqual(value(restored, "metadata", "annotations"), value(want, "metadata", "annotations")) ||
		!reflect.DeepEqual(value(restored, "metadata", "ownerReferences"), []any{}) ||
		!reflect.DeepEqual(value(restored, "metadata", "finalizers"), []any{}) {
		t.Fatal("archived Pod execution, identity or resource references survived")
	}
	volumes := value(restored, "spec", "volumes").([]any)
	container := value(restored, "spec", "containers").([]any)[0].(object)
	if !reflect.DeepEqual(container["args"], []any{restoreUID}) {
		t.Fatal("the verifier did not receive Velero's restore UID")
	}
	mounts := value(container, "volumeMounts").([]any)
	if len(volumes) != 1 || text(volumes[0].(object), "persistentVolumeClaim", "claimName") != historicalRootReplayClaim ||
		len(mounts) != 1 || value(mounts[0].(object), "readOnly") != true ||
		text(mounts[0].(object), "mountPath") != "/archive" {
		t.Fatal("the verifier can write to the replay volume")
	}
	if _, err := patch.Apply([]byte(strings.Replace(string(encoded), "/velero-restore-helper", "/foreign", 1))); err == nil {
		t.Fatal("a foreign restore helper passed the modifier")
	}
}

func TestHistoricalRootRestoreRefusesChangedBackupEvidence(t *testing.T) {
	archive := historicalRootRestoreFixture(t)
	raw, err := json.Marshal(archive.Backup)
	if err != nil {
		t.Fatal(err)
	}
	record := object{"data": object{"reader-name": archive.BackupPod.Name, "reader-uid": archive.BackupPod.UID,
		"intent-uid": rustFSFixtureUID(75), "backup": string(raw)}}
	a := archive.Destination.Assets
	if got, pod, err := bindHistoricalRootOffsiteRecord(record, a, archive.BackupRun); err != nil || got != archive.Backup || pod != archive.BackupPod {
		t.Fatalf("exact backup rejected: %v", err)
	}
	for _, changed := range []string{
		" " + string(raw), strings.Replace(string(raw), "longhorn-historical-root-5678", "foreign", 1),
		strings.Replace(string(raw), "2147483800", "99999999999999", 1),
	} {
		valueObject(record, "data")["backup"] = changed
		if _, _, err := bindHistoricalRootOffsiteRecord(record, a, archive.BackupRun); err == nil {
			t.Fatal("inconsistent offsite evidence was accepted")
		}
	}
}
