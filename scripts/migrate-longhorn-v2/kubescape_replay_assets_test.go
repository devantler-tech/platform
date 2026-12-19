package main

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

const kubescapeReplayTestRun = "12345678901"
const kubescapeReplayTestExecutor = "maintenance-executor"

func kubescapeReplayAssetsFixture() (benchmarkResource, rustFSBackupReceipt, string, string, []kubescapeReplaySample) {
	pod := benchmarkResource{
		Name: "storage-696cfbb9d5-sr99l", Namespace: kubescapeReplayNamespace,
		UID: "5f906c53-29b6-46ce-be09-13f92d2e6856",
	}
	velero := func(name string, i int) benchmarkResource {
		return benchmarkResource{Name: name, Namespace: "velero", UID: prometheusTestIdentity("", i).UID}
	}
	backup := rustFSBackupReceipt{
		Parent: velero("daily-offsite-123", 60), Transfer: velero("offsite-transfer", 61),
		Repository: velero("offsite-repo", 62), Location: velero("default", 63),
		LocationSpec: strings.Repeat("b", 64), RepositorySpec: strings.Repeat("c", 64),
		Snapshot: strings.Repeat("d", 32), Bytes: recoveryGiB + (2 << 20),
	}
	samples := []kubescapeReplaySample{
		{Namespace: "demo", Name: "demo-scan", UID: "0171a200-e9d7-4630-9110-e8c89f4bb494", SpecHash: strings.Repeat("f", 64)},
	}
	return pod, backup, "docker.io/velero/velero@sha256:" + strings.Repeat("a", 64),
		kubescapeReplayImage + strings.Repeat("e", 64), samples
}

func TestKubescapeReplayRestoresOnlyIntoBlankArchiveAndRunsTheVerifier(t *testing.T) {
	pod, backup, helper, verifier, samples := kubescapeReplayAssetsFixture()
	assets, err := makeKubescapeReplayAssets(kubescapeReplayTestRun, pod, backup, helper, verifier, kubescapeReplayTestExecutor, samples)
	if err != nil {
		t.Fatal(err)
	}
	scope := kubescapeReplayPrefix + kubescapeReplayTestRun
	if text(assets.Restore.claim, "spec", "resources", "requests", "storage") != "4Gi" ||
		text(assets.Restore.claim, "spec", "storageClassName") != "longhorn-v2" ||
		text(assets.Restore.restore, "spec", "backupName") != backup.Parent.Name ||
		text(assets.Restore.restore, "spec", "namespaceMapping", pod.Namespace) != scope ||
		value(assets.Restore.restore, "spec", "includeClusterResources") != false ||
		value(assets.Restore.restore, "spec", "restorePVs") != false ||
		!reflect.DeepEqual(value(assets.Restore.restore, "spec", "includedResources"), []any{"pods"}) ||
		!reflect.DeepEqual(value(assets.Restore.restore, "spec", "excludedResources"), []any{"persistentvolumes", "persistentvolumeclaims"}) ||
		text(assets.Witness, "metadata", "namespace") != scope || value(assets.Witness, "immutable") != true {
		t.Fatal("restore would not be isolated to the run's blank V2 storage and immutable witness")
	}
	var projected []kubescapeReplaySample
	if json.Unmarshal([]byte(text(assets.Witness, "data", "samples.json")), &projected) != nil || !reflect.DeepEqual(projected, samples) {
		t.Fatal("native verifier would receive a different witness")
	}
	var modifier object
	if err := json.Unmarshal([]byte(text(assets.Restore.modifiers, "data", "kubescape-restore.json")), &modifier); err != nil {
		t.Fatal(err)
	}
	rules := value(modifier, "resourceModifierRules").([]any)
	if len(rules) != 1 {
		t.Fatal("expected a single archived Pod")
	}
	rule := rules[0].(object)
	if text(rule, "conditions", "resourceNameRegex") != "^"+pod.Name+"$" ||
		!reflect.DeepEqual(value(rule, "conditions", "namespaces"), []any{pod.Namespace}) ||
		!reflect.DeepEqual(value(rule, "conditions", "labelSelector"), value(assets.Restore.restore, "spec", "labelSelector")) {
		t.Fatal("archived Pod selector is not identical to the restore scope")
	}
	patch := filesystemReplayFixturePatch(t, rule)
	const restoreUID = "0171a201-a2ad-4447-8cb6-9aaacdb186be"
	archived := `{"metadata":{"name":"` + pod.Name + `","ownerReferences":[{"name":"storage"}],
		"labels":{"workload":"storage"},"annotations":{"sidecar-injection":"enabled"},"finalizers":["example.com/hold"]},
		"spec":{"serviceAccountName":"production","hostNetwork":true,"nodeName":"original",
		"containers":[{"name":"apiserver","image":"original"}],
		"volumes":[{"name":"data","persistentVolumeClaim":{"claimName":"kubescape-storage-v2"}},{"name":"host","hostPath":{"path":"/"}}],
		"initContainers":[{"name":"restore-wait","command":["/velero-restore-helper"],"args":["` + restoreUID + `"]}]}}`
	raw, err := patch.Apply([]byte(archived))
	if err != nil {
		t.Fatal(err)
	}
	var restored object
	if err := json.Unmarshal(raw, &restored); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "kubescape-storage-v2") || strings.Contains(string(raw), "hostPath") ||
		strings.Contains(string(raw), "sidecar-injection") || strings.Contains(string(raw), "serviceAccountName") ||
		!reflect.DeepEqual(value(restored, "metadata", "ownerReferences"), []any{}) {
		t.Fatal("the replay Pod inherited access to original resources")
	}
	want := kubescapeReplayPodSpec(helper, verifier, scope+"-witness")
	value(want, "initContainers").([]any)[0].(object)["args"] = []any{restoreUID}
	expected, err := json.Marshal(want)
	actual, actualErr := json.Marshal(value(restored, "spec"))
	if err != nil || actualErr != nil || string(actual) != string(expected) ||
		value(restored, "spec", "automountServiceAccountToken") != false ||
		!strings.Contains(string(actual), `"mountPath":"/restore","name":"data","readOnly":true`) {
		t.Fatal("restored Pod deviates from the restricted verifier")
	}
	if _, err := patch.Apply([]byte(strings.Replace(archived, "/velero-restore-helper", "/foreign", 1))); err == nil {
		t.Fatal("a foreign archive helper passed the guarded transform")
	}
}

func TestKubescapeReplayRejectsUnboundInputs(t *testing.T) {
	pod, backup, helper, verifier, samples := kubescapeReplayAssetsFixture()
	for _, exam := range []struct {
		name, run, verifier string
		pod                 benchmarkResource
		samples             []kubescapeReplaySample
	}{
		{"untagged-run", "bad-run", verifier, pod, samples},
		{"tag-instead-of-digest", kubescapeReplayTestRun, "ghcr.io/devantler-tech/platform-kubescape-storage:latest", pod, samples},
		{"foreign-pod", kubescapeReplayTestRun, verifier, benchmarkResource{Name: "other-696cfbb9d5-sr99l", UID: pod.UID, Namespace: pod.Namespace}, samples},
		{"empty-witness", kubescapeReplayTestRun, verifier, pod, nil},
		{"duplicate-sample", kubescapeReplayTestRun, verifier, pod, []kubescapeReplaySample{samples[0], samples[0]}},
	} {
		t.Run(exam.name, func(t *testing.T) {
			if _, err := makeKubescapeReplayAssets(exam.run, exam.pod, backup, helper, exam.verifier, kubescapeReplayTestExecutor, exam.samples); err == nil {
				t.Fatal("unbound source or witness was accepted")
			}
		})
	}
	if _, err := makeKubescapeReplayAssets(kubescapeReplayTestRun, pod, backup, helper, verifier, openBaoAuditVeleroActor, samples); err == nil {
		t.Fatal("the executor must be distinct from the Velero actor")
	}
}
