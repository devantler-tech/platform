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
	transfer := value(spec, "initContainers").([]any)
	if len(volumes) != 3 || len(containers) != 1 || len(transfer) != 1 ||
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
	container := transfer[0].(object)
	mounts := value(container, "volumeMounts").([]any)
	command := value(container, "command").([]any)
	if value(mounts[0].(object), "readOnly") != true || value(mounts[2].(object), "readOnly") != true ||
		!strings.Contains(command[2].(string), "[[ $(< /gate/state) == \"$1\" ]]") || command[4] != cutover+":"+source {
		t.Fatal("neither mounting the source nor the stage probe is permission to write data")
	}
	observer := containers[0].(object)
	if text(observer, "name") != "verify" || value(observer, "volumeMounts") != nil {
		t.Fatal("the isolated Pod must remain alive for readback without another data reader")
	}
	copyGate := corootApplicationCopyGate(cutover, source)
	deny := corootApplicationCopyIsolation.denyPolicy(cutover, source, corootApplicationCopyOwner)
	if text(copyGate, "metadata", "name") != text(gate, "name") || text(copyGate, "data", "state") != "hold" ||
		text(copyGate, "metadata", "annotations", corootApplicationCopyOwner) != cutover+":"+source ||
		text(deny, "spec", "endpointSelector", "matchLabels", corootApplicationCopyLabel) != cutover ||
		!recoveryJSONEqual(value(deny, "spec", "ingressDeny"), []any{object{"fromEntities": []any{"all"}}}) ||
		!recoveryJSONEqual(value(deny, "spec", "egressDeny"), []any{object{"toEntities": []any{"all"}}}) {
		t.Fatal("the copy gate and default deny must bind the same attempt as the copy Pod")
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

func TestCorootApplicationCopyReceiptRequiresTheIsolatedInitExit(t *testing.T) {
	checksum := strings.Repeat("a", 64)
	for _, trial := range []struct {
		name   string
		change func(pod, transfer, exit object)
	}{
		{name: "verified receipt"},
		{name: "observer no longer running", change: func(pod, _, _ object) {
			valueObject(pod, "status")["phase"] = "Succeeded"
		}},
		{name: "different transfer image", change: func(_, transfer, _ object) { transfer["imageID"] = "foreign" }},
		{name: "interrupted copy", change: func(_, _, exit object) { exit["exitCode"] = float64(137) }},
		{name: "partial receipt", change: func(_, _, exit object) { exit["message"] = checksum }},
		{name: "additional output", change: func(_, _, exit object) {
			exit["message"] = text(exit, "message") + "\nextra"
		}},
	} {
		t.Run(trial.name, func(t *testing.T) {
			exit := object{"exitCode": float64(0), "reason": "Completed",
				"message": "COROOT_APPLICATION_OFFLINE_COPY=VERIFIED checksum=" + checksum + "\n"}
			transfer := object{"name": "copy", "imageID": corootKeeperImageID, "restartCount": float64(0),
				"state": object{"terminated": exit}}
			status := object{"phase": "Running", "conditions": []any{object{"type": "Ready", "status": "True"}},
				"initContainerStatuses": []any{transfer}}
			pod := object{"status": status}
			if trial.change != nil {
				trial.change(pod, transfer, exit)
			}
			got := corootApplicationCopyChecksum(pod)
			if (trial.change == nil && got != checksum) || (trial.change != nil && got != "") {
				t.Fatal("unexpected checksum qualification")
			}
		})
	}
}
