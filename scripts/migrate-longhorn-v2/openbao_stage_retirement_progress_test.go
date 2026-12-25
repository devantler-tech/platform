package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestOpenBaoStageRetirementEntersTheProtectedHandler(t *testing.T) {
	const child = "OPENBAO_STAGE_RETIREMENT_MAIN_TEST"
	if os.Getenv(child) == "1" {
		os.Args = os.Args[:1]
		main()
		return
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestOpenBaoStageRetirementEntersTheProtectedHandler$")
	cmd.Dir = "../.."
	cmd.Env = []string{child + "=1"}
	env := dispatchFixture()
	env["LONGHORN_V2_NODE"] = ""
	env["LONGHORN_V2_OPERATION"] = openBaoStageRetirementOperation
	env["LONGHORN_V2_CONFIRM"] = "retire-openbao-stage:openbao-0:101:audit"
	for name, value := range env {
		cmd.Env = append(cmd.Env, name+"="+value)
	}
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "OpenBao stage retirement held:") {
		t.Fatalf("the no-credential fixture must reach the protected handler and hold: %v (%s)", err, out)
	}
}

func TestOpenBaoStageRetirementRequiresOneConfirmedArchiveAndDisk(t *testing.T) {
	const confirm = "retire-openbao-stage:openbao-0:101:audit"
	for _, tt := range []struct {
		name, key, value string
		want             bool
	}{
		{name: "one archived staging disk", want: true},
		{name: "unscoped pair", key: "LONGHORN_V2_CONFIRM", value: "retire-openbao-stage:openbao-0:101"},
		{name: "dispatch run cannot be the original", key: "GITHUB_RUN_ID", value: "101"},
		{name: "branch dispatch", key: "GITHUB_REF", value: "refs/heads/another"},
		{name: "rerun", key: "GITHUB_RUN_ATTEMPT", value: "2"},
		{name: "node scope", key: "LONGHORN_V2_NODE", value: "prod-worker-1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := dispatchFixture()
			env["LONGHORN_V2_NODE"] = ""
			env["LONGHORN_V2_OPERATION"] = openBaoStageRetirementOperation
			env["LONGHORN_V2_CONFIRM"] = confirm
			if tt.key != "" {
				env[tt.key] = tt.value
			}
			input, err := authorizeOpenBaoStageRetirement(func(key string) string { return env[key] })
			if (err == nil) != tt.want || (tt.want && input != (openBaoStageRetirementInput{member: "openbao-0", archivedRun: "101", disk: 1})) {
				t.Fatalf("authorized=%v, want %v", err == nil, tt.want)
			}
		})
	}
}

func TestOpenBaoStageRetirementCannotMoveBackwardOrChangeAssets(t *testing.T) {
	record := openBaoStageRetirementFixture(t, "101", 100, false)
	ready := openBaoStageRetirementFixture(t, "202", 500, true)
	start := openBaoStageRetirementProgress{
		ArchiveRun: record.Plan.Run, ServingRun: ready.Plan.Run,
		Target: record.Destinations[1], Phase: openBaoStageRetirementGuarded,
	}
	for _, tt := range []struct {
		name   string
		change func(*openBaoStageRetirementProgress)
		want   bool
	}{
		{name: "change reclaim policy", change: func(p *openBaoStageRetirementProgress) { p.Phase = openBaoStageReclaimRequested }, want: true},
		{name: "skip directly to removal", change: func(p *openBaoStageRetirementProgress) { p.Phase = openBaoStageRemovalRequested }},
		{name: "change the backend", change: func(p *openBaoStageRetirementProgress) {
			p.Phase, p.Target = openBaoStageReclaimRequested, record.Destinations[0]
		}},
		{name: "change recovered member journal", change: func(p *openBaoStageRetirementProgress) {
			p.Phase, p.ServingRun = openBaoStageReclaimRequested, "303"
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			next := start
			tt.change(&next)
			if accepted := canAdvanceOpenBaoStageRetirement(start, next); accepted != tt.want {
				t.Fatalf("advanced=%v, want %v", accepted, tt.want)
			}
		})
	}
}

func TestOpenBaoStageRetirementInterruptionRequiresTheRecordedRemovalPhase(t *testing.T) {
	record := openBaoStageRetirementFixture(t, "101", 100, false)
	expected := record.Destinations[1].StagingClaim
	terminating := object{"metadata": object{
		"name": expected.Name, "namespace": expected.Namespace, "uid": expected.UID,
		"deletionTimestamp": "2026-12-01T10:00:00Z",
	}}
	for _, tt := range []struct {
		name  string
		phase openBaoStageRetirementPhase
		claim object
		want  bool
	}{
		{"original is terminating", openBaoStageRemovalRequested, terminating, true},
		{"original has gone", openBaoStageRemovalRequested, nil, true},
		{"unconfirmed loss", openBaoStageReclaimRequested, nil, false},
		{"replacement is terminating", openBaoStageRemovalRequested, object{"metadata": object{
			"name": expected.Name, "namespace": expected.Namespace, "uid": record.Destinations[0].StagingClaim.UID,
			"deletionTimestamp": "2026-12-01T10:00:00Z",
		}}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := openBaoStageRemovalInProgress(tt.phase, tt.claim, expected); got != tt.want {
				t.Fatalf("resumed=%v, want %v", got, tt.want)
			}
		})
	}
}
