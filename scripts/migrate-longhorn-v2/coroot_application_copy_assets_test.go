package main

import "testing"

func TestCorootApplicationCopyPodKeepsOwnershipOffTheSource(t *testing.T) {
	const run = "71234567890"
	const stageRun = "71234567889"
	const source = "c60e4d96307e31ac98acb5c4efaee46df1bcacbf"
	stage := corootApplicationStagePod(stageRun, source, stageRun, "prod-worker-1")
	if value(stage, "spec", "securityContext", "fsGroup") != float64(65534) ||
		len(value(stage, "spec", "volumes").([]any)) != 1 {
		t.Fatal("the initializer must only change destination ownership")
	}
	pod, err := corootApplicationCopyPod(run, source, stageRun, 1, "prod-worker-1")
	if err != nil {
		t.Fatal(err)
	}
	if value(pod, "spec", "securityContext", "fsGroup") != nil ||
		value(pod, "spec", "securityContext", "fsGroupChangePolicy") != nil ||
		value(pod, "spec", "hostUsers") != false || value(pod, "spec", "automountServiceAccountToken") != false {
		t.Fatal("the copy requests privileges or could change ownership on the original")
	}
	volumes := value(pod, "spec", "volumes").([]any)
	if len(volumes) != 3 || text(volumes[0].(object), "persistentVolumeClaim", "claimName") != corootApplicationStageClaimPrefix+stageRun ||
		text(volumes[1].(object), "persistentVolumeClaim", "claimName") != "data-coroot-coroot-1" ||
		value(volumes[1].(object), "persistentVolumeClaim", "readOnly") != true {
		t.Fatal("the volume pod does not bind precisely its two claims and gate")
	}
	init := value(pod, "spec", "initContainers").([]any)[0].(object)
	mounts := value(init, "volumeMounts").([]any)
	args := value(init, "command").([]any)
	if len(mounts) != 3 || text(mounts[1].(object), "mountPath") != "/original" || value(mounts[1].(object), "readOnly") != true ||
		text(mounts[2].(object), "mountPath") != "/gate" || value(mounts[2].(object), "readOnly") != true || args[4] != run+":"+source {
		t.Fatal("the checked copy must wait for the attempt's isolation gate and mount its source read-only")
	}
	if _, err := corootApplicationCopyPod(run, source, stageRun, 2, "prod-worker-1"); err == nil {
		t.Fatal("an unrelated ordinal could be mounted")
	}
}
