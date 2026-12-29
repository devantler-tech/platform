package main

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

func TestKeeperStageWorkflowConfirmation(t *testing.T) {
	const op = "observe-coroot-keeper-stage-retirement"
	const uid = "b5e7cc19-14cb-41aa-8d49-980285af0bed"
	commitment := historicalCommitment(op, uid)
	confirmation := op + ":0:431:" + strings.Repeat("a", 40) + ":" + commitment
	workflow := migrationDispatchWorkflow(t)
	step := migrationDispatchStep(t, valueObject(workflow, "jobs", "prepare"), "Require confirmed first attempt on main")
	for _, trial := range []struct {
		name, confirmation, ref, attempt, node, database string
		allow                                            bool
	}{
		{"confirmed observer", confirmation, "refs/heads/main", "1", "", "", true},
		{"raw archive UID", strings.Replace(confirmation, commitment, uid, 1), "refs/heads/main", "1", "", "", false},
		{"invalid archive commitment", strings.Replace(confirmation, commitment, "wrong", 1), "refs/heads/main", "1", "", "", false},
		{"invalid ordinal", strings.Replace(confirmation, ":0:", ":3:", 1), "refs/heads/main", "1", "", "", false},
		{"reuse of another operation's input", strings.Replace(confirmation, op, "migrate-coroot-keeper-v2", 1), "refs/heads/main", "1", "", "", false},
		{"branch dispatch", confirmation, "refs/heads/feature", "1", "", "", false},
		{"second attempt", confirmation, "refs/heads/main", "2", "", "", false},
		{"different node target", confirmation, "refs/heads/main", "1", "fixture-node", "", false},
		{"different database target", confirmation, "refs/heads/main", "1", "", "fixture-db", false},
	} {
		t.Run(trial.name, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), "bash", "-c", text(step, "run"))
			cmd.Env = []string{
				"DISPATCH_REF=" + trial.ref, "GITHUB_RUN_ATTEMPT=" + trial.attempt, "LONGHORN_V2_OPERATION=" + op,
				"LONGHORN_V2_NODE=" + trial.node, "LONGHORN_V2_DATABASE=" + trial.database, "LONGHORN_V2_CONFIRM=" + trial.confirmation,
			}
			output, err := cmd.CombinedOutput()
			if trial.allow {
				if err != nil {
					t.Fatalf("the workflow rejected its own Keeper confirmation: %v: %s", err, output)
				}
				return
			}
			var rejected *exec.ExitError
			if !errors.As(err, &rejected) || rejected.ExitCode() != 1 || len(output) != 0 {
				t.Fatalf("expected rejection by the confirmation guard: %v: %s", err, output)
			}
		})
	}
}

func TestManualMigrationValidationSharesTheProductionTurnWithoutNestedLocks(t *testing.T) {
	workflow := migrationDispatchWorkflow(t)
	for _, validate := range []func(object) error{validateMigrationDispatchConcurrency, validateMigrationDispatchDependencies, validateMigrationDispatchBoundarySteps, validateMigrationDispatchSourceSteps} {
		if err := validate(workflow); err != nil {
			t.Fatal(err)
		}
	}
}

func migrationDispatchWorkflow(t *testing.T) object {
	t.Helper()
	raw, err := os.ReadFile("../../.github/workflows/prepare-longhorn-v2-node.yaml")
	if err != nil {
		t.Fatal(err)
	}
	data, err := yaml.YAMLToJSONStrict(raw)
	var workflow object
	if err != nil || json.Unmarshal(data, &workflow) != nil {
		t.Fatal("workflow is not strict YAML")
	}
	return workflow
}

func validateMigrationDispatchConcurrency(workflow object) error {
	group := "${{ github.event_name == 'workflow_dispatch' && github.ref == 'refs/heads/main' && github.run_attempt == 1 && 'prod-deploy' || format('longhorn-v2-validation-{0}-{1}', github.run_id, github.run_attempt) }}"
	if text(workflow, "concurrency", "group") != group || value(workflow, "concurrency", "cancel-in-progress") != false || text(workflow, "concurrency", "queue") != "max" {
		return errors.New("manual validation can be overtaken, cancelled, or share the production lock with PR validation")
	}
	jobs := valueObject(workflow, "jobs")
	for name, raw := range jobs {
		job, ok := raw.(object)
		if !ok || value(job, "concurrency") != nil {
			return errors.New("nested job lock can block its own workflow: " + name)
		}
	}
	return nil
}

func validateMigrationDispatchDependencies(workflow object) error {
	if !migrationDispatchMustRun(valueObject(workflow, "jobs", "tests")) || !migrationDispatchMustSucceed(valueObject(workflow, "jobs", "prepare")) {
		return errors.New("migration safety jobs can be skipped or tolerate failure")
	}
	if len(valueObject(workflow, "permissions")) != 0 || text(workflow, "jobs", "tests", "permissions", "contents") != "read" ||
		text(workflow, "jobs", "prepare", "needs") != "tests" || text(workflow, "jobs", "prepare", "if") != "${{ github.event_name == 'workflow_dispatch' }}" ||
		text(workflow, "jobs", "prepare", "environment") != "prod" {
		return errors.New("moving the lock changed the protected operation dependency or permission boundary")
	}
	return nil
}

func validateMigrationDispatchBoundarySteps(workflow object) error {
	tests, _ := value(workflow, "jobs", "tests", "steps").([]any)
	required := map[string]bool{
		"bash scripts/tests/test-longhorn-runtime-inventory-source.sh":                                                                                             false,
		"go test -race -count=1 -timeout=7m ./scripts/migrate-longhorn-v2 ./internal/longhornmigration ./internal/longhorninventory ./internal/namespaceinventory": false,
	}
	for _, raw := range tests {
		step := raw.(object)
		command := text(step, "run")
		if _, safetyTest := required[command]; safetyTest {
			if !migrationDispatchMustRun(step) {
				return errors.New("boundary tests can be skipped or tolerate failure")
			}
			required[command] = true
		}
	}
	for command, tested := range required {
		if !tested {
			return errors.New("required pre-operation test is missing: " + command)
		}
	}
	return nil
}

func TestMigrationDispatchRequiresEveryBoundaryPackage(t *testing.T) {
	for _, pkg := range []string{"./scripts/migrate-longhorn-v2", "./internal/longhornmigration", "./internal/longhorninventory", "./internal/namespaceinventory"} {
		workflow := migrationDispatchWorkflow(t)
		step := migrationDispatchStep(t, valueObject(workflow, "jobs", "tests"), "Test complete observations and interrupted recovery")
		step["run"] = strings.ReplaceAll(text(step, "run"), " "+pkg, "")
		if validateMigrationDispatchBoundarySteps(workflow) == nil {
			t.Fatal("an omitted boundary package was admitted:", pkg)
		}
	}
}

const migrationDispatchFreshness = `set -euo pipefail
if [[ "${LONGHORN_V2_OPERATION}" == inventory-v1-runtime ||
      "${LONGHORN_V2_OPERATION}" == observe-fleetdm-mysql-v2 ||
      "${LONGHORN_V2_OPERATION}" == observe-cnpg-proof-retirement ||
      "${LONGHORN_V2_OPERATION}" == observe-absent-provider-metadata ||
      "${LONGHORN_V2_OPERATION}" == observe-retained-v2-capacity ||
      "${LONGHORN_V2_OPERATION}" == observe-attached-v2-capacity ||
      "${LONGHORN_V2_OPERATION}" =~ ^(retire-unstarted-v2-database-stream|observe-v2-database-stream-recovery|backup-v2-database-stream)$ ||
      "${LONGHORN_V2_OPERATION}" == stage-rustfs-v2 ||
      "${LONGHORN_V2_OPERATION}" == observe-rustfs-v2 ||
      "${LONGHORN_V2_OPERATION}" == resume-coroot-clickhouse-v2 ||
      "${LONGHORN_V2_OPERATION}" == resume-fleetdm-mysql-v2 ]]; then
  source_sha="$(bash .github/scripts/select-longhorn-runtime-inventory-source.sh)"
  ./scripts/verify-prod-recovery-source.sh "${source_sha}"
  printf 'sha=%s\n' "${source_sha}" >>"${GITHUB_OUTPUT}"
  if [[ "${LONGHORN_V2_OPERATION}" == inventory-v1-runtime ]]; then
    printf 'LONGHORN_RUNTIME_INVENTORY_SOURCE=BOUND sha=%s\n' "${source_sha}"
  elif [[ "${LONGHORN_V2_OPERATION}" == observe-cnpg-proof-retirement ]]; then
    printf 'LONGHORN_CNPG_PROOF_OBSERVATION_SOURCE=BOUND dispatch=%s runtime=%s\n' "${GITHUB_SHA}" "${source_sha}"
  elif [[ "${LONGHORN_V2_OPERATION}" == observe-absent-provider-metadata ]]; then
    printf 'LONGHORN_ABSENT_PROVIDER_OBSERVATION_SOURCE=BOUND dispatch=%s runtime=%s\n' "${GITHUB_SHA}" "${source_sha}"
  elif [[ "${LONGHORN_V2_OPERATION}" == observe-retained-v2-capacity ]]; then
    printf 'LONGHORN_RETAINED_CAPACITY_SOURCE=BOUND dispatch=%s runtime=%s\n' "${GITHUB_SHA}" "${source_sha}"
  elif [[ "${LONGHORN_V2_OPERATION}" == observe-attached-v2-capacity ]]; then
    printf 'LONGHORN_ATTACHED_CAPACITY_SOURCE=BOUND dispatch=%s runtime=%s\n' "${GITHUB_SHA}" "${source_sha}"
  elif [[ "${LONGHORN_V2_OPERATION}" =~ ^(retire-unstarted-v2-database-stream|observe-v2-database-stream-recovery|backup-v2-database-stream)$ ]]; then
    printf 'LONGHORN_CNPG_STREAM_SOURCE=BOUND dispatch=%s runtime=%s\n' "${GITHUB_SHA}" "${source_sha}"
  elif [[ "${LONGHORN_V2_OPERATION}" == stage-rustfs-v2 ]]; then
    printf 'LONGHORN_RUSTFS_STAGE_SOURCE=BOUND dispatch=%s runtime=%s\n' "${GITHUB_SHA}" "${source_sha}"
  elif [[ "${LONGHORN_V2_OPERATION}" == observe-rustfs-v2 ]]; then
    printf 'LONGHORN_RUSTFS_OBSERVATION_SOURCE=BOUND dispatch=%s runtime=%s\n' "${GITHUB_SHA}" "${source_sha}"
  elif [[ "${LONGHORN_V2_OPERATION}" == resume-coroot-clickhouse-v2 ]]; then
    printf 'LONGHORN_CLICKHOUSE_RESUME_SOURCE=BOUND dispatch=%s runtime=%s\n' "${GITHUB_SHA}" "${source_sha}"
  elif [[ "${LONGHORN_V2_OPERATION}" == resume-fleetdm-mysql-v2 ]]; then
    printf 'LONGHORN_FLEETDM_RESUME_SOURCE=BOUND dispatch=%s runtime=%s\n' "${GITHUB_SHA}" "${source_sha}"
  else
    printf 'LONGHORN_FLEETDM_OBSERVATION_SOURCE=BOUND sha=%s\n' "${source_sha}"
  fi
else
  ./scripts/verify-prod-recovery-source.sh "${GITHUB_SHA}"
  if [[ "${LONGHORN_V2_OPERATION}" == release-fleetdm-mysql-v2-template ||
        "${LONGHORN_V2_OPERATION}" == attach-v2-capacity ||
        "${LONGHORN_V2_OPERATION}" == prepare-attached-v2-capacity ||
        "${LONGHORN_V2_OPERATION}" == register-attached-v2-capacity ||
        "${LONGHORN_V2_OPERATION}" == observe-prepared-attached-v2-capacity ||
        "${LONGHORN_V2_OPERATION}" == enable-attached-v2-capacity ||
        "${LONGHORN_V2_OPERATION}" == withdraw-attached-v2-capacity ||
        "${LONGHORN_V2_OPERATION}" == adopt-rustfs-v2 ||
        "${LONGHORN_V2_OPERATION}" == replay-coroot-prometheus-offsite ||
        "${LONGHORN_V2_OPERATION}" == replay-actual-budget-offsite ||
        "${LONGHORN_V2_OPERATION}" == recover-actual-budget-offsite ||
        "${LONGHORN_V2_OPERATION}" == recover-coroot-prometheus-offsite ||
        "${LONGHORN_V2_OPERATION}" == observe-rustfs-v2-replay ||
        "${LONGHORN_V2_OPERATION}" == replay-rustfs-v2 ||
        "${LONGHORN_V2_OPERATION}" == recover-rustfs-v2-replay ]]; then
    printf 'sha=%s\n' "${GITHUB_SHA}" >>"${GITHUB_OUTPUT}"
  fi
fi`

var rustFSReplayGuardedSteps = [...]struct{ name, operation string }{
	{"Observe the confirmed RustFS V2 offsite backup", rustFSReplayObserveOperation},
	{"Replay the confirmed RustFS V2 offsite backup", rustFSReplayOperation},
	{"Finish retiring the verified RustFS replay scratch", rustFSReplayRecoveryOperation},
}

var actualBudgetOffsiteWriterSteps = [...]struct{ name, operation string }{
	{"Verify the exact Actual Budget archive on disposable V2 storage", actualBudgetOffsiteReplayOperation},
	{"Retire the exact interrupted Actual Budget replay", recoverActualBudgetOffsiteOperation},
}

func validateMigrationDispatchSourceSteps(workflow object) error {
	steps, _ := value(workflow, "jobs", "prepare", "steps").([]any)
	positions := map[string]int{}
	for i, raw := range steps {
		step := raw.(object)
		positions[text(step, "name")] = i + 1
		switch text(step, "name") {
		case "Require confirmed first attempt on main", "Checkout reviewed source", "Require current main":
			if !migrationDispatchMustRun(step) {
				return errors.New("authorization or source gate can be skipped or tolerate failure")
			}
		}
		switch text(step, "name") {
		case "Require current main":
			if strings.TrimSpace(text(step, "run")) != migrationDispatchFreshness || text(step, "id") != "recovery-source" || text(step, "env", "GH_TOKEN") != "${{ github.token }}" {
				return errors.New("the scoped operations must select a successor before the main freshness gate")
			}
		case "Verify the confirmed absent Hetzner storage metadata":
			if !migrationDispatchMustSucceed(step) ||
				text(step, "env", absentProviderObservationSource) != "${{ steps.recovery-source.outputs.sha }}" {
				return errors.New("the absent-provider reader must use the source selected by the freshness gate")
			}
		case "Checkout reviewed source":
			const history = "${{ (inputs.operation == 'resume-coroot-clickhouse-v2' || inputs.operation == 'resume-fleetdm-mysql-v2' || " +
				"inputs.operation == 'observe-cnpg-proof-retirement' || inputs.operation == 'observe-absent-provider-metadata' || " +
				"inputs.operation == 'observe-retained-v2-capacity' || inputs.operation == 'observe-attached-v2-capacity' || inputs.operation == 'attach-v2-capacity' || inputs.operation == 'prepare-attached-v2-capacity' || inputs.operation == 'register-attached-v2-capacity' || inputs.operation == 'observe-prepared-attached-v2-capacity' || inputs.operation == 'enable-attached-v2-capacity' || inputs.operation == 'withdraw-attached-v2-capacity' || inputs.operation == 'release-fleetdm-mysql-v2-template' || " +
				"inputs.operation == 'stage-rustfs-v2' || inputs.operation == 'observe-rustfs-v2' || " +
				"inputs.operation == 'adopt-rustfs-v2' || inputs.operation == 'observe-rustfs-v2-replay' || " +
				"inputs.operation == 'replay-rustfs-v2' || inputs.operation == 'recover-rustfs-v2-replay' || " +
				"inputs.operation == 'retire-unstarted-v2-database-stream' || inputs.operation == 'observe-v2-database-stream-recovery' || " +
				"inputs.operation == 'backup-v2-database-stream' || " +
				"inputs.operation == 'replay-coroot-prometheus-offsite' || inputs.operation == 'replay-actual-budget-offsite' || " +
				"inputs.operation == 'recover-actual-budget-offsite' || inputs.operation == 'recover-coroot-prometheus-offsite' || " +
				"inputs.operation == 'observe-kubescape-offsite-replay' || inputs.operation == 'replay-kubescape-offsite' || " +
				"inputs.operation == 'observe-kubescape-offsite-resume' || inputs.operation == 'resume-kubescape-offsite' || " +
				"inputs.operation == 'resume-coroot-application-v2' || inputs.operation == 'rollback-coroot-application-v2') && 64 || 1 }}"
			if text(step, "with", "ref") != "${{ github.sha }}" || value(step, "with", "persist-credentials") != false ||
				strings.Join(strings.Fields(text(step, "with", "fetch-depth")), " ") != history {
				return errors.New("the dispatch must check out its original reviewed source")
			}
		case "Run the confirmed migration preparation":
			if text(step, "env", "HCLOUD_TOKEN") != "${{ (inputs.operation == 'replace-cnpg-v1-standby' || inputs.operation == 'resume-cnpg-v1-standby') && secrets.HCLOUD_TOKEN || '' }}" {
				return errors.New("only the database member replacements may receive the provider credential in the generic step")
			}
			for _, operation := range []string{observeKubescapeReplayOperation, kubescapeReplayRestoreOperation, observeKubescapeResumeOperation, resumeKubescapeReplayOperation} {
				if !strings.Contains(text(step, "if"), "inputs.operation != '"+operation+"'") {
					return errors.New("Kubescape replay can bypass its dedicated artifact-bound step")
				}
			}
			if !strings.Contains(text(step, "if"), "inputs.operation != 'release-fleetdm-mysql-v2-template'") ||
				!strings.Contains(text(step, "if"), "inputs.operation != 'observe-attached-v2-capacity'") ||
				!strings.Contains(text(step, "if"), "inputs.operation != 'attach-v2-capacity'") ||
				!strings.Contains(text(step, "if"), "inputs.operation != 'prepare-attached-v2-capacity'") ||
				!strings.Contains(text(step, "if"), "inputs.operation != 'register-attached-v2-capacity'") ||
				!strings.Contains(text(step, "if"), "inputs.operation != 'observe-prepared-attached-v2-capacity'") ||
				!strings.Contains(text(step, "if"), "inputs.operation != 'enable-attached-v2-capacity'") ||
				!strings.Contains(text(step, "if"), "inputs.operation != 'withdraw-attached-v2-capacity'") ||
				!strings.Contains(text(step, "if"), "inputs.operation != 'adopt-rustfs-v2'") ||
				!strings.Contains(text(step, "if"), "inputs.operation != 'replay-coroot-prometheus-offsite'") ||
				!strings.Contains(text(step, "if"), "inputs.operation != 'observe-coroot-prometheus-offsite-replay'") ||
				!strings.Contains(text(step, "if"), "inputs.operation != 'recover-coroot-prometheus-offsite'") ||
				!strings.Contains(text(step, "if"), "inputs.operation != 'observe-actual-budget-offsite-replay'") {
				return errors.New("a dedicated migration operation also reaches the generic step")
			}
			for _, binding := range []string{"LONGHORN_RUNTIME_INVENTORY_SOURCE", "LONGHORN_FLEETDM_OBSERVATION_SOURCE", "LONGHORN_CNPG_PROOF_OBSERVATION_SOURCE", "LONGHORN_RETAINED_CAPACITY_SOURCE", "LONGHORN_RUSTFS_STAGE_SOURCE", "LONGHORN_RUSTFS_OBSERVATION_SOURCE"} {
				if text(step, "env", binding) != "${{ steps.recovery-source.outputs.sha }}" {
					return errors.New("the operation must use the source selected by the freshness gate: " + binding)
				}
			}
			if text(step, "env", "LONGHORN_RUSTFS_STAGE_DIGEST") != "${{ steps.recovery-release.outputs.digest }}" {
				return errors.New("RustFS staging must receive the verified production digest")
			}
			if text(step, "env", "LONGHORN_CNPG_STREAM_SOURCE") != "${{ steps.recovery-source.outputs.sha }}" ||
				text(step, "env", "LONGHORN_CNPG_STREAM_DIGEST") != "${{ steps.recovery-release.outputs.digest }}" ||
				!strings.Contains(text(step, "if"), "inputs.operation != 'backup-v2-database-stream'") {
				return errors.New("database streaming recovery requires the selected source and authenticated artifact")
			}
			for _, replay := range rustFSReplayGuardedSteps {
				if !strings.Contains(text(step, "if"), "inputs.operation != '"+replay.operation+"'") {
					return errors.New("RustFS replay bypasses the dedicated artifact-bound step: " + replay.operation)
				}
			}
			for _, replay := range actualBudgetOffsiteWriterSteps {
				if !strings.Contains(text(step, "if"), "inputs.operation != '"+replay.operation+"'") {
					return errors.New("Actual Budget replay bypasses the dedicated artifact-bound step: " + replay.operation)
				}
			}
		case "Authenticate the active production artifact for the selected source":
			if !migrationDispatchMustSucceed(step) || text(step, "id") != "recovery-release" ||
				strings.Join(strings.Fields(text(step, "if")), " ") != "${{ inputs.operation == 'resume-coroot-clickhouse-v2' || inputs.operation == 'resume-fleetdm-mysql-v2' || inputs.operation == 'observe-cnpg-proof-retirement' || inputs.operation == 'observe-retained-v2-capacity' || inputs.operation == 'observe-attached-v2-capacity' || inputs.operation == 'attach-v2-capacity' || inputs.operation == 'prepare-attached-v2-capacity' || inputs.operation == 'register-attached-v2-capacity' || inputs.operation == 'observe-prepared-attached-v2-capacity' || inputs.operation == 'enable-attached-v2-capacity' || inputs.operation == 'withdraw-attached-v2-capacity' || inputs.operation == 'release-fleetdm-mysql-v2-template' || inputs.operation == 'stage-rustfs-v2' || inputs.operation == 'observe-rustfs-v2' || inputs.operation == 'adopt-rustfs-v2' || inputs.operation == 'observe-rustfs-v2-replay' || inputs.operation == 'replay-rustfs-v2' || inputs.operation == 'recover-rustfs-v2-replay' || inputs.operation == 'retire-unstarted-v2-database-stream' || inputs.operation == 'observe-v2-database-stream-recovery' || inputs.operation == 'backup-v2-database-stream' || inputs.operation == 'replay-coroot-prometheus-offsite' || inputs.operation == 'recover-coroot-prometheus-offsite' || inputs.operation == 'replay-actual-budget-offsite' || inputs.operation == 'recover-actual-budget-offsite' || inputs.operation == 'observe-kubescape-offsite-replay' || inputs.operation == 'replay-kubescape-offsite' || inputs.operation == 'observe-kubescape-offsite-resume' || inputs.operation == 'resume-kubescape-offsite' }}" ||
				text(step, "env", "ARTIFACT_SOURCE") != "${{ steps.recovery-source.outputs.sha }}" ||
				!strings.Contains(text(step, "run"), `go run ./scripts/resolve-prod-convergence --digest "${digest}" --main-ref "${ARTIFACT_SOURCE}"`) {
				return errors.New("the queued operation must authenticate the selected production release")
			}
		case "Observe or restore the exact Kubescape archive":
			if !migrationDispatchMustSucceed(step) ||
				strings.Join(strings.Fields(text(step, "if")), " ") != "${{ inputs.operation == 'observe-kubescape-offsite-replay' || inputs.operation == 'replay-kubescape-offsite' || inputs.operation == 'observe-kubescape-offsite-resume' || inputs.operation == 'resume-kubescape-offsite' }}" ||
				text(step, "env", "GH_TOKEN") != "${{ github.token }}" ||
				text(step, "env", "LONGHORN_KUBESCAPE_PLATFORM_DIGEST") != "${{ steps.recovery-release.outputs.digest }}" ||
				text(step, "env", "HCLOUD_TOKEN") != "${{ (inputs.operation == 'replay-kubescape-offsite' || inputs.operation == 'resume-kubescape-offsite') && secrets.HCLOUD_TOKEN || '' }}" ||
				!strings.Contains(text(step, "run"), "go run ./scripts/migrate-longhorn-v2") {
				return errors.New("Kubescape replay must use the authenticated release and fixed confirmation")
			}
		case "Observe the confirmed attached V2 backing device":
			if !migrationDispatchMustSucceed(step) || text(step, "if") != "${{ inputs.operation == 'observe-attached-v2-capacity' }}" ||
				text(step, "env", "GH_TOKEN") != "${{ github.token }}" ||
				text(step, "env", "HCLOUD_TOKEN") != "${{ secrets.HCLOUD_TOKEN }}" ||
				text(step, "env", "LONGHORN_ATTACHED_DEVICE_DIGEST") != "${{ steps.recovery-release.outputs.digest }}" ||
				text(step, "env", "LONGHORN_ATTACHED_DEVICE_SOURCE") != "${{ steps.recovery-source.outputs.sha }}" ||
				text(step, "run") != "go run ./scripts/migrate-longhorn-v2" {
				return errors.New("attached capacity observation must use the authenticated production artifact")
			}
		case "Acquire the confirmed temporary V2 backing device", "Encrypt the confirmed blank V2 backing device",
			"Read back the exact attached V2 disk preparation",
			"Register the confirmed encrypted V2 disk with scheduling disabled", "Enable the confirmed V2 disk after checking recovery capacity":
			operations := map[string]string{
				"Acquire the confirmed temporary V2 backing device":                 acquireAttachedV2Capacity,
				"Encrypt the confirmed blank V2 backing device":                     prepareAttachedV2Capacity,
				"Read back the exact attached V2 disk preparation":                  observePreparedAttachedV2Capacity,
				"Register the confirmed encrypted V2 disk with scheduling disabled": registerAttachedV2Capacity,
				"Enable the confirmed V2 disk after checking recovery capacity":     enableAttachedV2Capacity,
			}
			operation := operations[text(step, "name")]
			if !migrationDispatchMustSucceed(step) || text(step, "if") != "${{ inputs.operation == '"+operation+"' }}" ||
				text(step, "env", "GH_TOKEN") != "${{ github.token }}" ||
				text(step, "env", "HCLOUD_TOKEN") != "${{ secrets.HCLOUD_TOKEN }}" ||
				text(step, "env", "LONGHORN_ATTACHED_DEVICE_DIGEST") != "${{ steps.recovery-release.outputs.digest }}" ||
				text(step, "run") != "go run ./scripts/migrate-longhorn-v2" {
				return errors.New("temporary capacity changes must use the authenticated production artifact")
			}
		case "Withdraw the confirmed empty attached V2 registration":
			if !migrationDispatchMustSucceed(step) || text(step, "if") != "${{ inputs.operation == 'withdraw-attached-v2-capacity' }}" ||
				text(step, "env", "GH_TOKEN") != "${{ github.token }}" ||
				text(step, "env", "LONGHORN_ATTACHED_DEVICE_DIGEST") != "${{ steps.recovery-release.outputs.digest }}" ||
				text(step, "env", "HCLOUD_TOKEN") != "" || text(step, "run") != "go run ./scripts/migrate-longhorn-v2" {
				return errors.New("attached registration withdrawal requires the authenticated production artifact")
			}
		case "Back up and replay the confirmed V2 database stream":
			if !migrationDispatchMustSucceed(step) || text(step, "if") != "${{ inputs.operation == 'backup-v2-database-stream' }}" ||
				text(step, "env", "LONGHORN_CNPG_STREAM_SOURCE") != "${{ steps.recovery-source.outputs.sha }}" ||
				text(step, "env", "LONGHORN_CNPG_STREAM_DIGEST") != "${{ steps.recovery-release.outputs.digest }}" {
				return errors.New("the database backup must use the authenticated production artifact")
			}
		case "Migrate or recover the confirmed Coroot ClickHouse member":
			if !migrationDispatchMustSucceed(step) ||
				strings.Join(strings.Fields(text(step, "if")), " ") != "${{ inputs.operation == 'migrate-coroot-clickhouse-v2' || inputs.operation == 'resume-coroot-clickhouse-v2' || inputs.operation == 'rollback-coroot-clickhouse-v2' }}" ||
				text(step, "env", "LONGHORN_CLICKHOUSE_RESUME_SOURCE") != "${{ steps.recovery-source.outputs.sha }}" ||
				text(step, "env", "LONGHORN_CLICKHOUSE_RESUME_DIGEST") != "${{ steps.recovery-release.outputs.digest }}" {
				return errors.New("ClickHouse recovery must receive its verified source and production digest")
			}
		case "Run the confirmed Fleet MySQL migration or recovery":
			if !migrationDispatchMustSucceed(step) ||
				text(step, "env", "LONGHORN_FLEETDM_RESUME_SOURCE") != "${{ steps.recovery-source.outputs.sha }}" ||
				text(step, "env", "LONGHORN_FLEETDM_RESUME_DIGEST") != "${{ steps.recovery-release.outputs.digest }}" {
				return errors.New("the FleetDM writer must receive its verified source and production digest")
			}
		case "Hand back FleetDM MySQL reconciliation":
			if !migrationDispatchMustSucceed(step) ||
				text(step, "if") != "${{ inputs.operation == 'release-fleetdm-mysql-v2-template' }}" ||
				text(step, "env", "GH_TOKEN") != "${{ github.token }}" ||
				text(step, "env", "LONGHORN_FLEETDM_RESUME_DIGEST") != "${{ steps.recovery-release.outputs.digest }}" ||
				text(step, "run") != "go run ./scripts/migrate-longhorn-v2" {
				return errors.New("FleetDM handback must use the authenticated production artifact")
			}
		case "Return the verified RustFS V2 writer to GitOps":
			if !migrationDispatchMustSucceed(step) ||
				text(step, "if") != "${{ inputs.operation == 'adopt-rustfs-v2' }}" ||
				text(step, "env", "GH_TOKEN") != "${{ github.token }}" ||
				text(step, "env", "HCLOUD_TOKEN") != "${{ secrets.HCLOUD_TOKEN }}" ||
				text(step, "env", "LONGHORN_RUSTFS_ADOPTION_DIGEST") != "${{ steps.recovery-release.outputs.digest }}" ||
				text(step, "run") != "go run ./scripts/migrate-longhorn-v2" {
				return errors.New("RustFS handback must authenticate the production artifact and serving API peers")
			}
		case "Observe the exact Coroot Prometheus archive":
			if !migrationDispatchMustSucceed(step) ||
				text(step, "if") != "${{ inputs.operation == 'observe-coroot-prometheus-offsite-replay' }}" ||
				text(step, "env", "GH_TOKEN") != "${{ github.token }}" ||
				len(valueObject(step, "env")) != 1 || text(step, "run") != "go run ./scripts/migrate-longhorn-v2" {
				return errors.New("Prometheus archive observation must use its dedicated read scope")
			}
		case "Observe the exact Actual Budget V2 archive":
			if !migrationDispatchMustSucceed(step) ||
				text(step, "if") != "${{ inputs.operation == '"+observeActualBudgetOffsiteOperation+"' }}" ||
				text(step, "env", "GH_TOKEN") != "${{ github.token }}" ||
				len(valueObject(step, "env")) != 1 || text(step, "run") != "go run ./scripts/migrate-longhorn-v2" {
				return errors.New("Actual Budget archive observation must use its dedicated read scope")
			}
		case "Retire the exact interrupted Coroot Prometheus replay":
			if !migrationDispatchMustSucceed(step) ||
				text(step, "if") != "${{ inputs.operation == 'recover-coroot-prometheus-offsite' }}" ||
				text(step, "env", "GH_TOKEN") != "${{ github.token }}" ||
				text(step, "env", "HCLOUD_TOKEN") != "${{ secrets.HCLOUD_TOKEN }}" ||
				text(step, "env", "LONGHORN_PROMETHEUS_REPLAY_ARTIFACT") != "${{ steps.recovery-release.outputs.digest }}" ||
				text(step, "run") != "go run ./scripts/migrate-longhorn-v2" {
				return errors.New("Prometheus replay recovery must authenticate the production artifact and serving API peers")
			}
		case "Restore and verify the exact Coroot Prometheus archive on V2":
			if !migrationDispatchMustSucceed(step) ||
				text(step, "if") != "${{ inputs.operation == 'replay-coroot-prometheus-offsite' }}" ||
				text(step, "env", "GH_TOKEN") != "${{ github.token }}" ||
				text(step, "env", "HCLOUD_TOKEN") != "${{ secrets.HCLOUD_TOKEN }}" ||
				text(step, "env", "LONGHORN_PROMETHEUS_REPLAY_ARTIFACT") != "${{ steps.recovery-release.outputs.digest }}" ||
				text(step, "run") != "go run ./scripts/migrate-longhorn-v2" {
				return errors.New("Prometheus replay must authenticate the production artifact and serving API peers")
			}
		}
		for _, replay := range rustFSReplayGuardedSteps {
			if text(step, "name") != replay.name {
				continue
			}
			if !migrationDispatchMustSucceed(step) ||
				text(step, "if") != "${{ inputs.operation == '"+replay.operation+"' }}" ||
				text(step, "env", "GH_TOKEN") != "${{ github.token }}" ||
				text(step, "env", "LONGHORN_RUSTFS_REPLAY_DIGEST") != "${{ steps.recovery-release.outputs.digest }}" ||
				text(step, "run") != "go run ./scripts/migrate-longhorn-v2" {
				return errors.New("RustFS recovery must use the authenticated production artifact: " + replay.operation)
			}
		}
		for _, replay := range actualBudgetOffsiteWriterSteps {
			if text(step, "name") != replay.name {
				continue
			}
			if !migrationDispatchMustSucceed(step) ||
				text(step, "if") != "${{ inputs.operation == '"+replay.operation+"' }}" ||
				text(step, "env", "GH_TOKEN") != "${{ github.token }}" ||
				text(step, "env", "HCLOUD_TOKEN") != "${{ secrets.HCLOUD_TOKEN }}" ||
				text(step, "env", "LONGHORN_ACTUAL_BUDGET_REPLAY_ARTIFACT") != "${{ steps.recovery-release.outputs.digest }}" ||
				text(step, "run") != "go run ./scripts/migrate-longhorn-v2" {
				return errors.New("Actual Budget recovery must use the authenticated production artifact: " + replay.operation)
			}
		}
	}
	credentials := positions["Restore production credentials in memory"]
	for _, gate := range []string{"Require confirmed first attempt on main", "Checkout reviewed source", "Require current main"} {
		if positions[gate] == 0 || credentials == 0 || positions[gate] >= credentials {
			return errors.New("credentials preceded the original authorization or freshness gate: " + gate)
		}
	}
	if positions["Run the confirmed migration preparation"] <= credentials ||
		positions["Observe the exact Coroot Prometheus archive"] <= credentials ||
		positions["Observe the exact Actual Budget V2 archive"] <= credentials {
		return errors.New("the confirmed operation must follow credential setup")
	}
	artifact := positions["Authenticate the active production artifact for the selected source"]
	if artifact <= credentials || positions["Run the confirmed Fleet MySQL migration or recovery"] <= artifact ||
		positions["Observe the confirmed attached V2 backing device"] <= artifact ||
		positions["Acquire the confirmed temporary V2 backing device"] <= artifact ||
		positions["Encrypt the confirmed blank V2 backing device"] <= artifact ||
		positions["Read back the exact attached V2 disk preparation"] <= artifact ||
		positions["Register the confirmed encrypted V2 disk with scheduling disabled"] <= artifact ||
		positions["Enable the confirmed V2 disk after checking recovery capacity"] <= artifact ||
		positions["Withdraw the confirmed empty attached V2 registration"] <= artifact ||
		positions["Run the confirmed migration preparation"] <= artifact ||
		positions["Back up and replay the confirmed V2 database stream"] <= artifact ||
		positions["Hand back FleetDM MySQL reconciliation"] <= artifact ||
		positions["Return the verified RustFS V2 writer to GitOps"] <= artifact ||
		positions["Restore and verify the exact Coroot Prometheus archive on V2"] <= artifact ||
		positions["Retire the exact interrupted Coroot Prometheus replay"] <= artifact ||
		positions["Migrate or recover the confirmed Coroot ClickHouse member"] <= artifact {
		return errors.New("the protected writers must follow live production artifact authentication")
	}
	for _, replay := range rustFSReplayGuardedSteps {
		if positions[replay.name] <= artifact {
			return errors.New("RustFS recovery must follow live production artifact authentication: " + replay.operation)
		}
	}
	for _, replay := range actualBudgetOffsiteWriterSteps {
		if positions[replay.name] <= artifact {
			return errors.New("Actual Budget recovery must follow live production artifact authentication: " + replay.operation)
		}
	}
	tools := positions["Install verified tools for Kubescape recovery"]
	if tools <= credentials || tools >= artifact || positions["Observe or restore the exact Kubescape archive"] <= artifact {
		return errors.New("Kubescape recovery must follow verified tools and authenticated production artifact")
	}
	return nil
}

func migrationDispatchMustRun(scope object) bool {
	return value(scope, "if") == nil && migrationDispatchMustSucceed(scope)
}

func migrationDispatchMustSucceed(scope object) bool {
	policy := value(scope, "continue-on-error")
	return policy == nil || policy == false
}

func TestMigrationDispatchAllowsExplicitFailureIntolerance(t *testing.T) {
	workflow := migrationDispatchWorkflow(t)
	for _, job := range []string{"tests", "prepare"} {
		scope := valueObject(workflow, "jobs", job)
		scope["continue-on-error"] = false
		steps, _ := scope["steps"].([]any)
		for _, raw := range steps {
			raw.(object)["continue-on-error"] = false
		}
	}
	for _, validate := range []func(object) error{validateMigrationDispatchDependencies, validateMigrationDispatchBoundarySteps, validateMigrationDispatchSourceSteps} {
		if err := validate(workflow); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMigrationDispatchRejectsSkippedOrFailureTolerantSafetyChecks(t *testing.T) {
	base, err := json.Marshal(migrationDispatchWorkflow(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, scope := range []struct{ job, step string }{
		{"tests", ""}, {"prepare", ""},
		{"tests", "Test queued read-only source selection"},
		{"tests", "Test complete observations and interrupted recovery"},
		{"prepare", "Require confirmed first attempt on main"},
		{"prepare", "Checkout reviewed source"},
		{"prepare", "Require current main"},
	} {
		for _, override := range []struct {
			field string
			value any
		}{
			{"if", false}, {"if", "${{ false }}"},
			{"continue-on-error", true}, {"continue-on-error", "${{ true }}"},
		} {
			t.Run(scope.job+"/"+scope.step+"/"+override.field+"/"+stringifyDispatchOverride(override.value), func(t *testing.T) {
				var workflow object
				if json.Unmarshal(base, &workflow) != nil {
					t.Fatal("fixture decode")
				}
				target := valueObject(workflow, "jobs", scope.job)
				if scope.step != "" {
					target = migrationDispatchStep(t, target, scope.step)
				}
				target[override.field] = override.value
				if validateMigrationDispatchDependencies(workflow) == nil && validateMigrationDispatchBoundarySteps(workflow) == nil && validateMigrationDispatchSourceSteps(workflow) == nil {
					t.Fatal("disabled or failure-tolerant safety check was accepted")
				}
			})
		}
	}
}

func TestMigrationDispatchRejectsUnboundReadersAndReboundWriters(t *testing.T) {
	workflow := migrationDispatchWorkflow(t)
	prepare := valueObject(workflow, "jobs", "prepare")
	gate := migrationDispatchStep(t, prepare, "Require current main")
	for reader, writer := range map[string]string{
		"inventory-v1-runtime":           "retain-provider-source",
		"observe-fleetdm-mysql-v2":       "resume-fleetdm-mysql-v2",
		"observe-cnpg-proof-retirement":  "retire-cnpg-proof",
		observeAbsentProviderOperation:   retireAbsentProviderOperation,
		"observe-retained-v2-capacity":   "register-retained-v2-capacity",
		"stage-rustfs-v2":                "migrate-fleetdm-mysql-v2",
		"observe-rustfs-v2":              "migrate-rustfs-v2",
		"resume-coroot-clickhouse-v2 ||": "rollback-coroot-clickhouse-v2 ||",
		"resume-fleetdm-mysql-v2 ]];":    "release-fleetdm-mysql-v2-template ]];",
	} {
		gate["run"] = strings.Replace(migrationDispatchFreshness, reader, writer, 1)
		if validateMigrationDispatchSourceSteps(workflow) == nil {
			t.Fatal("a storage mutation was allowed to rebind its dispatch source: " + writer)
		}
	}
	gate["run"] = migrationDispatchFreshness
	absentSource := valueObject(migrationDispatchStep(t, prepare, "Verify the confirmed absent Hetzner storage metadata"), "env")
	bound := absentSource[absentProviderObservationSource]
	absentSource[absentProviderObservationSource] = "${{ github.sha }}"
	if validateMigrationDispatchSourceSteps(workflow) == nil {
		t.Fatal("the absent-provider reader was allowed to ignore the selected source")
	}
	absentSource[absentProviderObservationSource] = bound
	artifact := migrationDispatchStep(t, prepare, "Authenticate the active production artifact for the selected source")
	condition := artifact["if"]
	artifact["if"] = "${{ inputs.operation == 'resume-fleetdm-mysql-v2' }}"
	if validateMigrationDispatchSourceSteps(workflow) == nil {
		t.Fatal("the queued database reader was allowed to skip checking the active artifact")
	}
	artifact["if"] = "${{ inputs.operation == 'resume-fleetdm-mysql-v2' || inputs.operation == 'observe-cnpg-proof-retirement' }}"
	if validateMigrationDispatchSourceSteps(workflow) == nil {
		t.Fatal("RustFS staging was allowed to skip checking the active artifact")
	}
	artifact["if"] = "${{ inputs.operation == 'resume-fleetdm-mysql-v2' || inputs.operation == 'observe-cnpg-proof-retirement' || inputs.operation == 'stage-rustfs-v2' }}"
	if validateMigrationDispatchSourceSteps(workflow) == nil {
		t.Fatal("RustFS observation was allowed to skip checking the active artifact")
	}
	artifact["if"] = strings.Replace(condition.(string), "inputs.operation == 'resume-coroot-clickhouse-v2' || ", "", 1)
	if validateMigrationDispatchSourceSteps(workflow) == nil {
		t.Fatal("ClickHouse recovery was allowed to skip checking the active artifact")
	}
	artifact["if"] = strings.Replace(condition.(string), "inputs.operation == 'observe-retained-v2-capacity'", "false", 1)
	if validateMigrationDispatchSourceSteps(workflow) == nil {
		t.Fatal("the retained disk observation was allowed to skip checking the active artifact")
	}
	for _, replay := range rustFSReplayGuardedSteps {
		artifact["if"] = strings.Replace(condition.(string), "inputs.operation == '"+replay.operation+"'", "false", 1)
		if validateMigrationDispatchSourceSteps(workflow) == nil {
			t.Fatal("RustFS recovery was allowed to skip checking the active artifact: " + replay.operation)
		}
	}
	for _, replay := range actualBudgetOffsiteWriterSteps {
		artifact["if"] = strings.Replace(condition.(string), "inputs.operation == '"+replay.operation+"'", "false", 1)
		if validateMigrationDispatchSourceSteps(workflow) == nil {
			t.Fatal("Actual Budget recovery was allowed to skip checking the active artifact: " + replay.operation)
		}
	}
	artifact["if"] = condition
	for _, replay := range rustFSReplayGuardedSteps {
		execution := migrationDispatchStep(t, prepare, replay.name)
		env := valueObject(execution, "env")
		digest := env["LONGHORN_RUSTFS_REPLAY_DIGEST"]
		env["LONGHORN_RUSTFS_REPLAY_DIGEST"] = "${{ github.sha }}"
		if validateMigrationDispatchSourceSteps(workflow) == nil {
			t.Fatal("RustFS recovery was allowed to ignore the authenticated digest: " + replay.operation)
		}
		env["LONGHORN_RUSTFS_REPLAY_DIGEST"] = digest
	}
	for _, replay := range actualBudgetOffsiteWriterSteps {
		execution := migrationDispatchStep(t, prepare, replay.name)
		env := valueObject(execution, "env")
		digest := env["LONGHORN_ACTUAL_BUDGET_REPLAY_ARTIFACT"]
		env["LONGHORN_ACTUAL_BUDGET_REPLAY_ARTIFACT"] = "${{ github.sha }}"
		if validateMigrationDispatchSourceSteps(workflow) == nil {
			t.Fatal("Actual Budget recovery was allowed to ignore the authenticated digest: " + replay.operation)
		}
		env["LONGHORN_ACTUAL_BUDGET_REPLAY_ARTIFACT"] = digest
	}
	clickhouse := migrationDispatchStep(t, prepare, "Migrate or recover the confirmed Coroot ClickHouse member")
	clickhouseEnv := valueObject(clickhouse, "env")
	for _, binding := range []string{"LONGHORN_CLICKHOUSE_RESUME_SOURCE", "LONGHORN_CLICKHOUSE_RESUME_DIGEST"} {
		original := clickhouseEnv[binding]
		delete(clickhouseEnv, binding)
		if validateMigrationDispatchSourceSteps(workflow) == nil {
			t.Fatal("ClickHouse recovery was allowed to ignore the verified binding: " + binding)
		}
		clickhouseEnv[binding] = original
	}
	run := migrationDispatchStep(t, prepare, "Run the confirmed migration preparation")
	env := valueObject(run, "env")
	backup := migrationDispatchStep(t, prepare, "Back up and replay the confirmed V2 database stream")
	for _, step := range []object{run, backup} {
		bound := valueObject(step, "env")
		for _, binding := range []string{"LONGHORN_CNPG_STREAM_SOURCE", "LONGHORN_CNPG_STREAM_DIGEST"} {
			original := bound[binding]
			delete(bound, binding)
			if validateMigrationDispatchSourceSteps(workflow) == nil {
				t.Fatal("database streaming recovery was allowed to ignore the authenticated binding: " + binding)
			}
			bound[binding] = original
		}
	}
	for _, binding := range []string{"LONGHORN_RUNTIME_INVENTORY_SOURCE", "LONGHORN_FLEETDM_OBSERVATION_SOURCE", "LONGHORN_CNPG_PROOF_OBSERVATION_SOURCE", "LONGHORN_RUSTFS_STAGE_SOURCE", "LONGHORN_RUSTFS_OBSERVATION_SOURCE", "LONGHORN_RUSTFS_STAGE_DIGEST", "HCLOUD_TOKEN"} {
		original := env[binding]
		env[binding] = "${{ github.sha }}"
		if validateMigrationDispatchSourceSteps(workflow) == nil {
			t.Fatal("the reader was allowed to ignore the verified source: " + binding)
		}
		env[binding] = original
	}
}

func stringifyDispatchOverride(value any) string {
	raw, _ := json.Marshal(value)
	return string(raw)
}

func migrationDispatchStep(t *testing.T, job object, name string) object {
	t.Helper()
	steps, _ := job["steps"].([]any)
	for _, raw := range steps {
		step := raw.(object)
		if text(step, "name") == name {
			return step
		}
	}
	t.Fatal("required fixture step missing", name)
	return nil
}
