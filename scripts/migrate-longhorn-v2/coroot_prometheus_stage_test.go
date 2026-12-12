package main

import (
	"os/exec"
	"strings"
	"testing"
)

func TestCorootPrometheusStageMarkerSurvivesDelayedCapacityRead(t *testing.T) {
	pod := corootPrometheusStageProbe("7100001", strings.Repeat("a", 40), "prod-worker-1")
	container := value(pod, "spec", "containers").([]any)[0].(object)
	command := value(container, "command").([]any)[2].(string)
	_, afterMarker, found := strings.Cut(command, "'PROMETHEUS_V2_DESTINATION=READY\\n'\n")
	if !found {
		t.Fatal("the staging proof marker is missing")
	}
	const clock = `elapsed=0
sleep() {
	elapsed=$((elapsed + $1))
	if [ "$elapsed" -gt 300 ]; then
		printf 'probe still running\n'
		exit 0
	fi
}
`
	output, err := exec.CommandContext(t.Context(), "/bin/sh", "-ec", clock+afterMarker).Output()
	if err != nil || strings.TrimSpace(string(output)) != "probe still running" ||
		value(pod, "spec", "activeDeadlineSeconds") != float64(720) {
		t.Fatalf("the staging marker expired before the delayed proof: %q, %v", output, err)
	}
}

func TestCorootPrometheusStageRequiresProtectedTimestampAndConfirmation(t *testing.T) {
	digest := strings.Repeat("a", 64)
	env := map[string]string{
		"GITHUB_ACTIONS": "true", "GITHUB_EVENT_NAME": "workflow_dispatch", "GITHUB_REF": "refs/heads/main",
		"GITHUB_REPOSITORY": "devantler-tech/platform", "GITHUB_RUN_ATTEMPT": "1", "RUNNER_ENVIRONMENT": "github-hosted",
		"GITHUB_WORKFLOW_REF": "devantler-tech/platform/.github/workflows/prepare-longhorn-v2-node.yaml@refs/heads/main",
		"GITHUB_SHA":          strings.Repeat("b", 40), "GITHUB_RUN_ID": "7100001",
		"LONGHORN_V2_OPERATION": corootPrometheusStageOperation,
		"LONGHORN_V2_CONFIRM":   corootPrometheusStageOperation + ":1796345000:" + digest,
	}
	get := func(key string) string { return env[key] }
	if at, scope, err := authorizeCorootPrometheusStage(get); err != nil || at != 1796345000 || scope != digest {
		t.Fatal("the controlled timestamp and confirmation should be accepted")
	}
	for _, invalid := range []struct{ key, value string }{
		{"GITHUB_REF", "refs/heads/staging"},
		{"GITHUB_RUN_ATTEMPT", "2"},
		{"LONGHORN_V2_NODE", "prod-worker-1"},
		{"LONGHORN_V2_DATABASE", "coroot-db"},
		{"LONGHORN_V2_OPERATION", observeCorootPrometheusOperation},
		{"LONGHORN_V2_CONFIRM", corootPrometheusStageOperation + ":01796345000:" + digest},
		{"LONGHORN_V2_CONFIRM", corootPrometheusStageOperation + ":1796345000:" + digest + ":extra"},
	} {
		original := env[invalid.key]
		env[invalid.key] = invalid.value
		if _, _, err := authorizeCorootPrometheusStage(get); err == nil {
			t.Errorf("accepted a different protected input in %s", invalid.key)
		}
		env[invalid.key] = original
	}
}

func TestCorootPrometheusStageOwnsOnlyTheEmptyDestination(t *testing.T) {
	run, source := "7100001", strings.Repeat("a", 40)
	claim := corootPrometheusStageClaim(run, source)
	valueObject(claim, "metadata")["uid"] = "94ebec25-77de-4a46-8b10-a06a258ff6af"
	valueObject(claim, "metadata")["resourceVersion"] = "121"
	if !matchesCorootPrometheusStageClaim(claim, run, source) {
		t.Fatal("the intended destination is not recognized")
	}
	spec := valueObject(claim, "spec")
	spec["dataSourceRef"] = object{"kind": "PersistentVolumeClaim", "name": corootPrometheusClaim}
	if matchesCorootPrometheusStageClaim(claim, run, source) {
		t.Fatal("a clone or restored destination was accepted as an empty mount")
	}
	delete(spec, "dataSourceRef")
	if matchesCorootPrometheusStageClaim(claim, run+"1", source) {
		t.Fatal("a claim owned by another run was accepted")
	}
	pod := corootPrometheusStageProbe(run, source, "prod-worker-1")
	volumes := value(pod, "spec", "volumes").([]any)
	onlyVolume := volumes[0].(object)
	if len(volumes) != 1 || text(onlyVolume, "persistentVolumeClaim", "claimName") != text(claim, "metadata", "name") ||
		value(pod, "spec", "automountServiceAccountToken") != false {
		t.Fatal("the probe must mount only its V2 destination and have no API token")
	}
	required := value(pod, "spec", "affinity", "nodeAffinity", "requiredDuringSchedulingIgnoredDuringExecution")
	if required == nil {
		t.Fatal("the probe must declare node affinity before production admission can add a preference")
	}
}

func TestCorootPrometheusStageRecordKeepsIdentityAcrossAttempts(t *testing.T) {
	run, source := "7100001", strings.Repeat("a", 40)
	r := corootPrometheusStageRecord{
		Run: run, Source: source, AttemptRun: run, AttemptSource: source,
		At: 1796345000, Confirmation: strings.Repeat("b", 64), Node: "prod-worker-1",
	}
	next := r
	next.Claim = benchmarkResource{
		Namespace: corootPrometheusNamespace, Name: corootPrometheusStageClaimStem + run,
		UID: "94ebec25-77de-4a46-8b10-a06a258ff6af",
	}
	if !r.accepts(next) || next.accepts(r) {
		t.Fatal("staging must pin claim identity before later transitions")
	}
	retry := next
	retry.AttemptRun, retry.AttemptSource = "7100002", strings.Repeat("c", 40)
	if !next.accepts(retry) {
		t.Fatal("a later attempt must be able to keep the exact claim")
	}
	retry.Claim.UID = "e5012fb4-3648-4994-8463-1d35fd3919e2"
	if next.accepts(retry) {
		t.Fatal("a later attempt must not replace the claim")
	}
	pending := next
	pending.ProbeAttempt = pending.AttemptRun
	returned := pending
	returned.AttemptRun, returned.AttemptSource = "7100002", strings.Repeat("c", 40)
	adopted := returned
	adopted.Probe = benchmarkResource{
		Namespace: corootPrometheusNamespace, Name: corootPrometheusStageProbeStem + run,
		UID: "d65de365-918f-40c7-8cb6-660a260837a4",
	}
	retired := adopted
	retired.Probe, retired.ProbeAttempt = benchmarkResource{}, ""
	if next.accepts(adopted) || !next.accepts(pending) || !pending.accepts(returned) ||
		!returned.accepts(adopted) || !adopted.accepts(retired) {
		t.Fatal("probe creation, terminal adoption and retirement must each advance the stored intent")
	}
	active := adopted
	active.ProbeAttempt = active.AttemptRun
	if returned.accepts(active) || active.accepts(retired) {
		t.Fatal("an active attempt cannot claim the earlier probe or retire its own unverified probe")
	}
}
