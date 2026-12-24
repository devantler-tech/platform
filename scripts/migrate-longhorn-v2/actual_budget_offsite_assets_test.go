package main

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/google/cel-go/cel"
)

const actualBudgetReplayFixtureUID = "12345678-9abc-4def-8123-456789abcdef"

func actualBudgetOffsiteFixture() (actualBudgetArchivedPod, rustFSBackupReceipt) {
	const hash = "b9c9b9797f"
	ref := func(name, namespace string, number int) benchmarkResource {
		return benchmarkResource{Name: name, Namespace: namespace, UID: fmt.Sprintf("22345678-9abc-4def-8123-%012d", number)}
	}
	replicaSet := actualBudgetDeployment + "-" + hash
	source := actualBudgetArchivedPod{
		Pod: ref(replicaSet+"-4rxnd", actualBudgetNamespace, 1), ReplicaSet: ref(replicaSet, actualBudgetNamespace, 2), TemplateHash: hash,
	}
	backup := rustFSBackupReceipt{
		Parent: ref("daily-archive", "velero", 3), Transfer: ref("daily-transfer", "velero", 4),
		Repository: ref("actual-budget-offsite", "velero", 5), Location: ref("default", "velero", 6),
		RepositorySpec: strings.Repeat("a", 64), LocationSpec: strings.Repeat("b", 64),
		Snapshot: strings.Repeat("c", 32), Bytes: 43201850,
	}
	return source, backup
}

func TestActualBudgetOffsiteReplayDiscardsTheArchivedPodRuntime(t *testing.T) {
	const run = "12345678901"
	const restoreUID = actualBudgetReplayFixtureUID
	source, backup := actualBudgetOffsiteFixture()
	helper := "docker.io/velero/velero@sha256:" + strings.Repeat("d", 64)
	assets, err := actualBudgetOffsiteReplayAssets(run, source, backup, helper)
	if err != nil {
		t.Fatal(err)
	}
	namespace := actualBudgetReplayNamespacePrefix + run
	if text(assets.namespace, "metadata", "name") != namespace ||
		text(assets.claim, "spec", "storageClassName") != "longhorn-v2" ||
		text(assets.claim, "spec", "resources", "requests", "storage") != "3Gi" ||
		text(assets.restore, "spec", "namespaceMapping", actualBudgetNamespace) != namespace ||
		!reflect.DeepEqual(value(assets.restore, "spec", "includedResources"), []any{"pods"}) ||
		!reflect.DeepEqual(value(assets.restore, "spec", "excludedResources"), []any{"persistentvolumes", "persistentvolumeclaims"}) ||
		value(assets.restore, "spec", "restorePVs") != false || value(assets.restore, "spec", "includeClusterResources") != false {
		t.Fatal("snapshot replay does not have an isolated V2 destination")
	}
	var modifier object
	if err := json.Unmarshal([]byte(text(assets.modifiers, "data", "actual-budget-restore.json")), &modifier); err != nil {
		t.Fatal(err)
	}
	rules, _ := value(modifier, "resourceModifierRules").([]any)
	if len(rules) != 1 {
		t.Fatal("expected one scoped archive transform")
	}
	rule := rules[0].(object)
	if text(rule, "conditions", "resourceNameRegex") != "^"+source.Pod.Name+"$" ||
		text(rule, "conditions", "labelSelector", "matchLabels", "pod-template-hash") != source.TemplateHash {
		t.Fatal("archive transform is not bound to the exact archived Pod")
	}
	archived := `{
		"apiVersion":"v1","kind":"Pod","metadata":{
			"name":"` + source.Pod.Name + `","namespace":"` + source.Pod.Namespace + `",
			"labels":{"app.kubernetes.io/instance":"actual-budget","app.kubernetes.io/name":"actualbudget","pod-template-hash":"` + source.TemplateHash + `"},
			"annotations":{"fixture.example/example":"value"},
			"ownerReferences":[{"kind":"ReplicaSet","name":"archive-owner"}],"finalizers":["fixture.example/finalizer"]
		},
		"spec":{
			"serviceAccountName":"archive-account","nodeName":"archived-node",
			"initContainers":[{"name":"restore-wait","command":["/velero-restore-helper"],"args":["` + restoreUID + `"]}],
			"containers":[{"name":"actualbudget","image":"fixture","envFrom":[{"secretRef":{"name":"archive-secret"}}]}],
			"volumes":[{"name":"data","persistentVolumeClaim":{"claimName":"actual-budget-data-v2"}}]
		}
	}`
	var archivedPod object
	if err := json.Unmarshal([]byte(archived), &archivedPod); err != nil {
		t.Fatal(err)
	}
	conditions := valueObject(rule, "conditions")
	selector := valueObject(conditions, "labelSelector", "matchLabels")
	if text(conditions, "groupResource") != "pods" ||
		text(conditions, "resourceNameRegex") != "^"+text(archivedPod, "metadata", "name")+"$" ||
		!reflect.DeepEqual(value(conditions, "namespaces"), []any{text(archivedPod, "metadata", "namespace")}) ||
		!reflect.DeepEqual(selector, valueObject(archivedPod, "metadata", "labels")) ||
		!reflect.DeepEqual(valueObject(assets.restore, "spec", "labelSelector"), valueObject(conditions, "labelSelector")) {
		t.Fatal("the restore and modifier must agree on the archived Pod's original identity and full label selector")
	}
	patch := filesystemReplayFixturePatch(t, rule)
	result, err := patch.Apply([]byte(archived))
	if err != nil {
		t.Fatal(err)
	}
	var restored object
	if err := json.Unmarshal(result, &restored); err != nil {
		t.Fatal(err)
	}
	spec := valueObject(restored, "spec")
	containers := spec["containers"].([]any)
	verifier := containers[0].(object)
	init := spec["initContainers"].([]any)[0].(object)
	data := verifier["volumeMounts"].([]any)[0].(object)
	if len(containers) != 1 || text(verifier, "image") != actualBudgetProofImage || value(verifier, "envFrom") != nil ||
		text(data, "name") != "data" || text(data, "mountPath") != "/data" || value(data, "readOnly") != true ||
		text(init, "image") != helper || !reflect.DeepEqual(value(init, "args"), []any{restoreUID}) ||
		value(spec, "serviceAccountName") != nil || value(spec, "automountServiceAccountToken") != false ||
		value(spec, "nodeName") != nil || !reflect.DeepEqual(value(restored, "metadata", "annotations"), object{}) ||
		!reflect.DeepEqual(value(restored, "metadata", "ownerReferences"), []any{}) {
		t.Fatal("an archived credential, host, or executable survived the replay transform")
	}
	dataVolume := spec["volumes"].([]any)[0].(object)
	if text(dataVolume, "persistentVolumeClaim", "claimName") != actualBudgetReplayClaim {
		t.Fatal("archive restore can write to the serving PVC")
	}
	if _, err := patch.Apply([]byte(strings.Replace(archived, "/velero-restore-helper", "/foreign", 1))); err == nil {
		t.Fatal("archive transform accepted an unrecognized restore helper")
	}
}

func TestActualBudgetOffsiteReplayFenceRejectsUnmodifiedArchivePods(t *testing.T) {
	const run = "12345678901"
	const executor = "maintenance-executor"
	helper := "docker.io/velero/velero@sha256:" + strings.Repeat("d", 64)
	source, backup := actualBudgetOffsiteFixture()
	policy, err := actualBudgetOffsiteReplayFence(run, source, backup, helper, executor)
	if err != nil {
		t.Fatal(err)
	}
	namespace := actualBudgetReplayNamespacePrefix + run
	match := value(policy, "spec", "matchConditions").([]any)[0].(object)
	if text(policy, "spec", "failurePolicy") != "Fail" ||
		text(match, "expression") != `request.namespace == "`+namespace+`"` {
		t.Fatal("admission fence is not scoped to the isolated recovery namespace")
	}
	env, err := cel.NewEnv(cel.Variable("object", cel.DynType), cel.Variable("request", cel.DynType))
	if err != nil {
		t.Fatal(err)
	}
	var programs []cel.Program
	for _, entry := range value(policy, "spec", "validations").([]any) {
		ast, issues := env.Compile(text(entry.(object), "expression"))
		if issues != nil && issues.Err() != nil {
			t.Fatal(issues.Err())
		}
		program, err := env.Program(ast)
		if err != nil {
			t.Fatal(err)
		}
		programs = append(programs, program)
	}

	for _, test := range []struct {
		name, actor string
		dryRun      bool
		mutate      func(object)
		admitted    bool
	}{
		{name: "scoped Velero Pod", actor: openBaoAuditVeleroActor, admitted: true},
		{name: "executor dry run", actor: executor, dryRun: true, admitted: true},
		{name: "executor cannot start a real Pod", actor: executor},
		{name: "archived workload cannot run", actor: openBaoAuditVeleroActor, mutate: func(pod object) {
			valueObject(pod, "spec")["containers"] = []any{object{"name": "actualbudget", "image": actualBudgetProofImage}}
		}},
		{name: "serving claim is refused", actor: openBaoAuditVeleroActor, mutate: func(pod object) {
			volume := value(pod, "spec", "volumes").([]any)[0].(object)
			valueObject(volume, "persistentVolumeClaim")["claimName"] = actualBudgetV2Claim
		}},
		{name: "verifier cannot write to restored data", actor: openBaoAuditVeleroActor, mutate: func(pod object) {
			container := value(pod, "spec", "containers").([]any)[0].(object)
			container["volumeMounts"].([]any)[0].(object)["readOnly"] = false
		}},
		{name: "archived restore hook is refused", actor: openBaoAuditVeleroActor, mutate: func(pod object) {
			valueObject(pod, "metadata")["annotations"] = object{"post.hook.restore.velero.io/command": "[\"fixture\"]"}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			spec := actualBudgetOffsiteReplayPodSpec(helper)
			spec["initContainers"].([]any)[0].(object)["args"] = []any{actualBudgetReplayFixtureUID}
			spec["serviceAccountName"] = "default"
			pod := object{"spec": spec, "metadata": object{"name": source.Pod.Name, "labels": object{
				actualBudgetReplayOwner: run, "velero.io/backup-name": backup.Parent.Name,
				"velero.io/restore-name": namespace, "velero.io/exclude-from-backup": "true",
			}}}
			if test.mutate != nil {
				test.mutate(pod)
			}
			request := object{"operation": "CREATE", "dryRun": test.dryRun, "userInfo": object{"username": test.actor}}
			for index, program := range programs {
				result, _, err := program.Eval(object{"object": pod, "request": request})
				if err != nil || result.Value() != true {
					if test.admitted {
						t.Fatalf("expression %d rejected the scoped verifier: %v", index, err)
					}
					return
				}
			}
			if !test.admitted {
				t.Fatal("unsafe archive Pod passed the admission fence")
			}
		})
	}
}

func TestActualBudgetOffsiteProcessRequiresPinnedDigest(t *testing.T) {
	helper := "docker.io/velero/velero@sha256:" + strings.Repeat("a", 64)
	_, digest, _ := strings.Cut(actualBudgetProofImage, "@")
	const started = "2026-12-15T00:00:00Z"
	id := "containerd://" + strings.Repeat("b", 64)
	verify := object{"name": "verify", "imageID": "actualbudget/actual-server@" + digest, "containerID": id,
		"ready": true, "restartCount": float64(0), "state": object{"running": object{"startedAt": started}}}
	pod := object{"spec": object{"serviceAccountName": "default"}, "status": object{
		"phase": "Running", "conditions": []any{object{"type": "Ready", "status": "True"}},
		"initContainerStatuses": []any{object{"name": "restore-wait", "imageID": helper, "restartCount": float64(0),
			"state": object{"terminated": object{"finishedAt": started, "reason": "Completed", "exitCode": float64(0)}}}},
		"containerStatuses": []any{verify},
	}}
	if actualBudgetOffsiteProcess(pod, helper) != id {
		t.Fatal("the runtime's repository spelling hid the pinned image digest")
	}
	verify["imageID"] = "docker.io/actualbudget/actual-server@sha256:" + strings.Repeat("c", 64)
	if actualBudgetOffsiteProcess(pod, helper) != "" {
		t.Fatal("a different verifier image digest was accepted")
	}
}
