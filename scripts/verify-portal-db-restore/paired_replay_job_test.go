package main

import (
	"reflect"
	"strings"
	"testing"
)

func TestPairedReplayJobUsesTheRestrictedRunIdentity(t *testing.T) {
	image := "ghcr.io/devantler-tech/business-site@sha256:" + strings.Repeat("a", 64)
	job, err := pairedReplayJobPlan("1234", image)
	if err != nil {
		t.Fatal(err)
	}
	if str(job, "apiVersion") != "batch/v1" || str(job, "kind") != "Job" ||
		str(job, "metadata", "name") != "replay-customer-removals" ||
		str(job, "metadata", "namespace") != "portal-recovery-1234" ||
		str(job, "metadata", "labels", ownerKey) != "1234" || value(job, "spec", "backoffLimit") != 0 ||
		value(job, "spec", "activeDeadlineSeconds") != 540 {
		t.Fatal("the replay job is not bound to a single bounded attempt in the restore namespace")
	}
	template := value(job, "spec", "template").(object)
	if str(template, "metadata", "labels", ownerKey) != "1234" ||
		str(template, "metadata", "labels", "app.kubernetes.io/component") != "customer-removal-replay" {
		t.Fatal("the replay job lacks its run-scoped network identity")
	}
	pod := value(template, "spec").(object)
	if str(pod, "serviceAccountName") != "removal-replay" || str(pod, "restartPolicy") != "Never" ||
		pod["automountServiceAccountToken"] != false || pod["enableServiceLinks"] != false {
		t.Fatal("the replay job can inherit unwanted authority or restart")
	}
	if value(pod, "securityContext", "runAsNonRoot") != true ||
		value(pod, "securityContext", "fsGroup") != 65532 ||
		str(pod, "securityContext", "seccompProfile", "type") != "RuntimeDefault" {
		t.Fatal("the replay job does not use the packaged nonroot runtime")
	}
	containers, ok := pod["containers"].([]any)
	if !ok || len(containers) != 1 || pod["initContainers"] != nil {
		t.Fatal("the recovery job must execute only the scoped replay process")
	}
	replay := containers[0].(object)
	if str(replay, "image") != image ||
		!reflect.DeepEqual(replay["args"], []any{"--replay-customer-removals-projection", "/run/customer-removal/replay.json"}) ||
		replay["env"] != nil || replay["envFrom"] != nil || replay["ports"] != nil || replay["command"] != nil {
		t.Fatal("the replay container does not invoke only the packaged recovery operation")
	}
	if value(replay, "securityContext", "allowPrivilegeEscalation") != false ||
		value(replay, "securityContext", "readOnlyRootFilesystem") != true ||
		!reflect.DeepEqual(value(replay, "securityContext", "capabilities", "drop"), []any{"ALL"}) {
		t.Fatal("the replay container retained more process authority than it needs")
	}
	volumes := pod["volumes"].([]any)
	if len(volumes) != 2 || len(replay["volumeMounts"].([]any)) != 2 {
		t.Fatal("only the recovery inputs and bounded cluster credentials should be mounted")
	}
	control, inputs := volumes[0].(object), volumes[1].(object)
	sources := value(control, "projected", "sources").([]any)
	if len(sources) != 3 || !reflect.DeepEqual(sources[0], object{"serviceAccountToken": object{"path": "token", "expirationSeconds": 600}}) ||
		value(control, "projected", "defaultMode") != 0440 || value(inputs, "secret", "defaultMode") != 0440 ||
		str(inputs, "secret", "secretName") != "customer-removal-replay" {
		t.Fatal("the replay job does not get the exact bounded credential and private input mounts")
	}
	wantInputs := []string{"replay.json", "database.dsn", "database-ca.crt", "provider-ca.crt", "provider-guard.json", "provider-writer.json", "journal.json"}
	items := value(inputs, "secret", "items").([]any)
	if len(items) != len(wantInputs) {
		t.Fatal("the replay job has unexpected input material")
	}
	for i, name := range wantInputs {
		item := items[i].(object)
		if str(item, "key") != name || str(item, "path") != name {
			t.Fatalf("the replay job does not project the exact %s file", name)
		}
	}
}

func TestPairedReplayJobRefusesMutableOrUnrelatedImages(t *testing.T) {
	for _, trial := range []struct{ run, image string }{
		{"../production", "ghcr.io/devantler-tech/business-site@sha256:" + strings.Repeat("a", 64)},
		{"1234", "ghcr.io/devantler-tech/business-site:latest"},
		{"1234", "ghcr.io/devantler-tech/unrelated@sha256:" + strings.Repeat("a", 64)},
		{"1234", "ghcr.io/devantler-tech/business-site@sha256:" + strings.Repeat("z", 64)},
	} {
		if job, err := pairedReplayJobPlan(trial.run, trial.image); job != nil || err == nil {
			t.Fatal("an unsafe image or run acquired a replay job")
		}
	}
}
