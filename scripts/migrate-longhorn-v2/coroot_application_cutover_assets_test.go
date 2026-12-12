package main

import (
	"fmt"
	"strings"
	"testing"
)

func TestCorootApplicationCopyPodBindsTheOriginalAndStagedClaims(t *testing.T) {
	const cutover = "71234567892"
	const source = "c60e4d96307e31ac98acb5c4efaee46df1bcacbf"
	const stageRun = "71234567891"
	const original = "data-coroot-coroot-0"
	const namespace = corootApplicationNamespace
	uid := func(n int) string { return fmt.Sprintf("a0000000-0000-0000-0000-%012d", n) }
	stageID := benchmarkResource{Name: corootApplicationStageClaimPrefix + stageRun, Namespace: namespace, UID: uid(4)}
	pv := benchmarkResource{Name: "pvc-" + stageID.UID, UID: uid(5)}
	base := corootApplicationSources{
		Controller: benchmarkResource{Name: corootApplication, Namespace: namespace, UID: uid(1)},
		Budget:     benchmarkResource{Name: corootApplication, Namespace: namespace, UID: uid(2)},
		Service:    benchmarkResource{Name: corootApplication, Namespace: namespace, UID: uid(3)},
		Members: [2]corootApplicationMember{{Node: benchmarkResource{Name: "prod-worker-1"}, Source: providerVolumeClaim{
			Claim: original, ClaimUID: uid(6), Namespace: namespace, PV: "pvc-" + uid(6), PVUID: uid(7), RequestedBytes: 2 * recoveryGiB,
		}}},
	}
	build := func(before corootApplicationSources) corootApplicationStageRecord {
		t.Helper()
		confirmation, err := corootApplicationScope(before)
		if err != nil {
			t.Fatal(err)
		}
		return corootApplicationStageRecord{
			Run: stageRun, Source: source, AttemptRun: stageRun, AttemptSource: source, Phase: "staged-detached",
			Before: before, Confirmation: confirmation, Claim: stageID, FreeBytes: 9 * recoveryGiB,
			Pod: benchmarkResource{Name: "coroot-app-stage-" + stageRun, Namespace: namespace, UID: uid(8)},
			PV:  pv, Volume: benchmarkResource{Name: pv.Name, Namespace: "longhorn-system", UID: uid(9)},
		}
	}
	stage := build(base)
	pod, err := corootApplicationCopyPod(stage, cutover, source)
	if err != nil {
		t.Fatal(err)
	}
	spec := valueObject(pod, "spec")
	volumes := value(spec, "volumes").([]any)
	containers := value(spec, "containers").([]any)
	if len(volumes) != 3 || len(containers) != 1 ||
		text(pod, "metadata", "annotations", corootApplicationCopyOwner) != cutover+":"+source ||
		value(spec, "securityContext", "fsGroup") != nil || value(spec, "automountServiceAccountToken") != false {
		t.Fatal("the copy Pod does not preserve the stage's exact restricted identity")
	}
	sourceClaim := valueObject(volumes[1].(object), "persistentVolumeClaim")
	destination := volumes[0].(object)
	gate := valueObject(volumes[2].(object), "configMap")
	if text(sourceClaim, "claimName") != original || value(sourceClaim, "readOnly") != true ||
		text(destination, "persistentVolumeClaim", "claimName") != stageID.Name ||
		text(gate, "name") != corootApplicationCopyGatePrefix+cutover {
		t.Fatal("the copy must use the exact source read-only, the owned V2 destination and the same attempt gate")
	}
	container := containers[0].(object)
	mounts := value(container, "volumeMounts").([]any)
	command := value(container, "command").([]any)
	if value(mounts[0].(object), "readOnly") != true || value(mounts[2].(object), "readOnly") != true ||
		!strings.Contains(command[2].(string), "[[ $(< /gate/state) == \"$1\" ]]") || command[4] != cutover+":"+source {
		t.Fatal("neither mounting the source nor the stage probe is permission to write data")
	}
	const executor = "platform-storage-fixture"
	podPolicy, claimPolicy, err := corootApplicationCutoverFences(stage, cutover, source, executor)
	if err != nil {
		t.Fatal(err)
	}
	for _, scoped := range []struct {
		policy   object
		resource string
	}{
		{podPolicy, "pods"},
		{claimPolicy, "persistentvolumeclaims"},
	} {
		spec := valueObject(scoped.policy, "spec")
		rule := value(spec, "matchConstraints", "resourceRules").([]any)[0].(object)
		namespaceMatch := value(spec, "matchConditions").([]any)[0].(object)
		if text(scoped.policy, "metadata", "annotations", corootApplicationCopyOwner) != cutover+":"+source ||
			text(spec, "failurePolicy") != "Fail" ||
			text(namespaceMatch, "expression") != `request.namespace == "observability"` ||
			rule["resources"].([]any)[0] != scoped.resource || rule["operations"].([]any)[0] != "CREATE" {
			t.Fatal("the admission policy must affect only creates in the Coroot namespace")
		}
	}
	podExpression := text(value(podPolicy, "spec", "validations").([]any)[0].(object), "expression")
	claimExpression := text(value(claimPolicy, "spec", "validations").([]any)[0].(object), "expression")
	for _, name := range []string{original, stageID.Name, executor, corootApplicationCopyPodPrefix + cutover} {
		if !strings.Contains(podExpression, name) {
			t.Fatalf("the copy Pod fence lost its exact binding to %s", name)
		}
	}
	if strings.Contains(podExpression, "coroot-coroot-1") ||
		!strings.Contains(claimExpression, pv.Name) ||
		!strings.Contains(claimExpression, executor) ||
		!strings.Contains(claimExpression, `object.spec.storageClassName == "longhorn-v2"`) {
		t.Fatal("the peer must remain available while only the selected claim can bind to V2")
	}
	if podPolicy, claimPolicy, err := corootApplicationCutoverFences(stage, cutover, source, ""); err == nil ||
		podPolicy != nil || claimPolicy != nil {
		t.Fatal("an unknown workflow executor cannot establish a cutover policy")
	}
	unverified := stage
	unverified.Phase = "reservation-verified"
	wrong := base
	wrong.Members[0].Source.Claim = "any-other-claim"
	sameVolume := base
	sameVolume.Members[0].Source.PVUID = stage.PV.UID
	for _, test := range []struct {
		name, run string
		record    corootApplicationStageRecord
	}{
		{"stage not detached", cutover, unverified},
		{"another source claim", cutover, build(wrong)},
		{"same PV on both sides", cutover, build(sameVolume)},
		{"same attempt as staging", stageRun, stage},
	} {
		t.Run(test.name, func(t *testing.T) {
			if pod, err := corootApplicationCopyPod(test.record, test.run, source); err == nil || pod != nil {
				t.Fatal("a copy asset was created without the qualified stage and source")
			}
		})
	}
}
