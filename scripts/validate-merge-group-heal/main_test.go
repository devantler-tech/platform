package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const validWorkflow = `name: CI

jobs:
  changes:
    runs-on: ubuntu-latest

  deploy-prod:
    name: ${{ needs.changes.outputs.production == 'false' && '🚀 Nothing to deploy to Prod' || '🚀 Deploy to Prod' }}
    runs-on: ubuntu-latest
    concurrency:
      group: prod-deploy
      cancel-in-progress: false
      queue: max
    outputs:
      stopped_before_production: ${{ steps.production-outcome.outputs.stopped_before_production }}
    steps:
      - uses: actions/checkout@example
      - uses: actions/setup-go@example
      - id: queue-preflight
        env:
          GH_TOKEN: ${{ github.token }}
          QUEUE_RECEIPT: ${{ needs.changes.outputs.queue_receipt }}
        run: go run ./scripts/verify-merge-group-queued check
      - id: production-deploy
        if: needs.changes.outputs.production != 'false'
        uses: ./.github/actions/deploy-prod
        with:
          sops-age-key: placeholder
` + productionOutcomeStep + `
  merge-group-queue-membership:
    needs: [changes, deploy-prod]
    if: github.event_name == 'merge_group' && needs.changes.outputs.k8s == 'true' && needs.changes.outputs.production != 'false' && needs.deploy-prod.result == 'success'
    permissions:
      pull-requests: read # read the PR's merge-queue state
      checks: read # prove a newer commit on the target branch deployed
    outputs:
      evicted: ${{ steps.membership.outputs.evicted }}
    steps:
      - name: checkout
        uses: actions/checkout@example
      - name: read
        id: membership
        env:
          EVICTED_HEAD_REF: ${{ github.event.merge_group.head_ref }}
          EVICTED_GROUP_SHA: ${{ github.event.merge_group.head_sha }}
          EVICTED_GROUP_CREATED_AT: ${{ github.event.merge_group.head_commit.timestamp }}
        run: scripts/merge-group-evicted.sh

` + cancellationReceiptFixture + `
  heal-prod-on-failure:
` + healDependencies + `
    concurrency:
      group: prod-deploy
      cancel-in-progress: false
      queue: max
    if: >-
      always() &&
      github.event_name == 'merge_group' &&
      needs.changes.outputs.k8s == 'true' &&
      needs.changes.outputs.production != 'false' &&
      needs.deploy-prod.outputs.stopped_before_production != 'true' &&
      (needs.deploy-prod.result == 'failure' ||
       (needs.deploy-prod.result == 'cancelled' &&
        (github.run_attempt != 1 ||
         needs.classify-cancelled-deploy.result != 'success' ||
         needs.classify-cancelled-deploy.outputs.never_started != 'true')) ||
       (needs.deploy-prod.result == 'success' &&
        needs.merge-group-queue-membership.outputs.evicted == 'true'))
    runs-on: ubuntu-latest
    permissions:
      actions: read
      pull-requests: read
    steps:
      - id: newer-deploy
        timeout-minutes: 5
        shell: bash
        env:
          GH_TOKEN: ${{ github.token }}
        run: read-fixture
      - uses: actions/checkout@example
        with:
          ref: main
` + recoveryBaselineStep + restoreDeployStep + orphanCheckStep + `
  required-checks:
    runs-on: ubuntu-latest
`

const healDependencies = "    needs: [changes, deploy-prod, validate-publication-contract, merge-group-queue-membership, classify-cancelled-deploy]"

const cancellationReceiptFixture = `  classify-cancelled-deploy:
    needs: [changes, deploy-prod]
    if: ` + expectedCancellationCondition + `
    runs-on: ubuntu-24.04-arm
    timeout-minutes: 2
    permissions:
      actions: read
    outputs:
      never_started: ${{ steps.receipt.outputs.never_started }}
    steps:
      - id: receipt
        shell: bash
        env:
          GH_TOKEN: ${{ github.token }}
        run: read-fixture
`

// recoveryBaselineStep records the checked-out commit before the recovery deploy.
const recoveryBaselineStep = `      - name: record the recovery checkout
        id: recovery-baseline
        shell: bash
        run: |
          recovery_sha="$(env -u GIT_DIR -u GIT_WORK_TREE -u GIT_COMMON_DIR \
            git --no-replace-objects -C "${GITHUB_WORKSPACE:?the recovery checkout workspace is required}" \
            rev-parse --verify 'HEAD^{commit}')"
          [[ "${recovery_sha}" =~ ^[0-9a-f]{40}$ ]]
          printf 'sha=%s\n' "${recovery_sha}" >>"${GITHUB_OUTPUT}"

`

const restoreDeployStep = `      - id: restore-main
        uses: ./.github/actions/deploy-prod
        with:
          sops-age-key: placeholder
`

const orphanCheckGuard = `        if: >-
          !cancelled() &&
          (steps.restore-main.outcome == 'success' ||
           steps.restore-main.outputs.flux_revision_ready == 'true')
`

// orphanCheckStep supplies the merge-group boundary and the actual recovery checkout.
const orphanCheckStep = `      - name: verify nothing outlived the failed deploy
` + orphanCheckGuard + `        shell: bash
        env:
          FLUX_ORPHANS_SINCE: ${{ github.event.merge_group.head_commit.timestamp }}
          FLUX_ORPHANS_BASE_SHA: ${{ github.event.merge_group.base_sha }}
          FLUX_ORPHANS_RECOVERY_SHA: ${{ steps.recovery-baseline.outputs.sha }}
        run: |
          : "${FLUX_ORPHANS_SINCE:?the merge group creation time is required}"
          ./scripts/check-flux-orphaned-objects.sh
`

// TestValidateWorkflowContractAcceptsFailClosedHealJob keeps the complete recovery path valid.
func TestHealDependenciesUseYAMLSemantics(t *testing.T) {
	t.Parallel()
	for _, needs := range []string{
		"    needs:\n      [\n        changes,\n        deploy-prod,\n        validate-publication-contract,\n        merge-group-queue-membership,\n        classify-cancelled-deploy,\n      ]",
		"    needs:\n      - changes\n      - deploy-prod\n      - validate-publication-contract\n      - merge-group-queue-membership\n      - classify-cancelled-deploy",
		"    needs: [classify-cancelled-deploy, merge-group-queue-membership, validate-publication-contract, deploy-prod, changes]",
	} {
		candidate := strings.Replace(validWorkflow, healDependencies, needs, 1)
		if candidate == validWorkflow {
			t.Fatal("dependency fixture changed nothing")
		}
		if err := validateWorkflowContract(candidate); err != nil {
			t.Fatalf("equivalent dependencies refused: %v", err)
		}
	}
	for _, needs := range []string{
		"    needs: [changes, deploy-prod, validate-publication-contract, validate-publication-contract]",
		"    needs: [changes, deploy-prod, validate-publication-contract, unrelated-job]",
		"    needs: [changes, deploy-prod, validate-publication-contract, merge-group-queue-membership, extra-job]",
	} {
		candidate := strings.Replace(validWorkflow, healDependencies, needs, 1)
		if err := validateWorkflowContract(candidate); err == nil || !strings.Contains(err.Error(), "missing deploy dependencies") {
			t.Fatalf("invalid dependencies %q: error = %v, want missing deploy dependencies", needs, err)
		}
	}
}

func TestHealDependenciesReportInvalidYAML(t *testing.T) {
	t.Parallel()
	for _, needs := range []string{
		"    needs: {changes: deploy-prod}",
		healDependencies + "\n    needs: []",
		"\tneeds: []",
	} {
		candidate := strings.Replace(validWorkflow, healDependencies, needs, 1)
		if candidate == validWorkflow {
			t.Fatal("malformed dependency fixture changed nothing")
		}
		if err := validateWorkflowContract(candidate); err == nil || !strings.Contains(err.Error(), "invalid YAML") {
			t.Fatalf("malformed dependencies %q: error = %v, want invalid YAML", needs, err)
		}
	}
}

func TestValidateWorkflowContractAcceptsFailClosedHealJob(t *testing.T) {
	t.Parallel()

	if err := validateWorkflowContract(validWorkflow); err != nil {
		t.Fatalf("validateWorkflowContract() error = %v", err)
	}
}

// TestRecoveryBaselineContract rejects missing, aliased and unproduced residue inputs.
func TestRecoveryBaselineContract(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, old, replacement, want string
	}{
		{"missing base", "          FLUX_ORPHANS_BASE_SHA: ${{ github.event.merge_group.base_sha }}\n", "", "merge-group base"},
		{"missing recovery", "          FLUX_ORPHANS_RECOVERY_SHA: ${{ steps.recovery-baseline.outputs.sha }}\n", "", "recovery checkout input"},
		{"recovery aliases base", "${{ steps.recovery-baseline.outputs.sha }}", "${{ github.event.merge_group.base_sha }}", "recovery checkout input"},
		{"base aliases recovery", "FLUX_ORPHANS_BASE_SHA: ${{ github.event.merge_group.base_sha }}", "FLUX_ORPHANS_BASE_SHA: ${{ steps.recovery-baseline.outputs.sha }}", "merge-group base"},
		{"missing producing step", recoveryBaselineStep, "", "recorded recovery checkout step"},
		{"records wrong commit", "rev-parse --verify 'HEAD^{commit}'", "rev-parse --verify 'origin/main^{commit}'", "recorded recovery checkout step"},
		{"drops output", "          printf 'sha=%s\\n' \"${recovery_sha}\" >>\"${GITHUB_OUTPUT}\"\n", "", "recorded recovery checkout step"},
		{"conditional capture", "        id: recovery-baseline\n", "        id: recovery-baseline\n        if: ${{ false }}\n", "recorded recovery checkout step"},
		{"wrong capture shell", "        id: recovery-baseline\n        shell: bash\n", "        id: recovery-baseline\n        shell: sh\n", "recorded recovery checkout step"},
		{"capture directory override", "        id: recovery-baseline\n", "        id: recovery-baseline\n        working-directory: ${{ runner.temp }}/candidate-checkout\n", "recorded recovery checkout step"},
		{"capture environment override", "        id: recovery-baseline\n", "        id: recovery-baseline\n        env:\n          GIT_DIR: ${{ runner.temp }}/candidate.git\n", "recorded recovery checkout step"},
		{"unvalidated commit", "          [[ \"${recovery_sha}\" =~ ^[0-9a-f]{40}$ ]]\n", "", "recorded recovery checkout step"},
		{"capture before checkout", "          ref: main\n" + recoveryBaselineStep, recoveryBaselineStep + "          ref: main\n", "recorded recovery checkout step"},
		{"capture after deploy", recoveryBaselineStep + restoreDeployStep, restoreDeployStep + recoveryBaselineStep, "must follow checkout and precede deployment"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			workflow := strings.Replace(validWorkflow, tt.old, tt.replacement, 1)
			if workflow == validWorkflow {
				t.Fatal("fixture mutation did not change the workflow")
			}
			err := validateWorkflowContract(workflow)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("validateWorkflowContract() = %v, want %q", err, tt.want)
			}
		})
	}
}

// TestActualRecoveryCaptureUsesWorkspace executes the workflow's capture, not a
// copied script, so changing its Git context cannot record another repository.
func TestActualRecoveryCaptureUsesWorkspace(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("../../.github/workflows/ci.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Steps []struct {
				ID  string `yaml:"id"`
				Run string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	var script string
	for _, step := range workflow.Jobs["heal-prod-on-failure"].Steps {
		if step.ID == "recovery-baseline" {
			if script != "" {
				t.Fatal("multiple recovery capture steps")
			}
			script = step.Run
		}
	}
	if script == "" {
		t.Fatal("actual recovery capture script is missing")
	}

	// Ignore the host's Git configuration and environment. These repositories
	// contain only disposable unsigned fixture commits and never have a remote.
	var fixtureEnv []string
	for _, value := range os.Environ() {
		if !strings.HasPrefix(value, "GIT_") && !strings.HasPrefix(value, "GITHUB_WORKSPACE=") && !strings.HasPrefix(value, "GITHUB_OUTPUT=") {
			fixtureEnv = append(fixtureEnv, value)
		}
	}
	fixtureEnv = append(fixtureEnv, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	makeRepository := func(name string) (string, string) {
		dir := filepath.Join(t.TempDir(), name)
		git := func(args ...string) string {
			t.Helper()
			cmd := exec.Command("git", args...)
			cmd.Env = fixtureEnv
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("fixture git %v: %v: %s", args, err, out)
			}
			return strings.TrimSpace(string(out))
		}
		git("init", "--quiet", "--initial-branch=main", "--object-format=sha1", dir)
		git("-C", dir, "-c", "user.name=Recovery Capture Fixture", "-c", "user.email=recovery-capture-fixture@example.invalid", "-c", "commit.gpgsign=false", "commit", "--quiet", "--allow-empty", "-m", name)
		return dir, git("-C", dir, "rev-parse", "HEAD")
	}
	workspace, workspaceSHA := makeRepository("workspace")
	alternate, alternateSHA := makeRepository("alternate")
	if workspaceSHA == alternateSHA {
		t.Fatal("fixture repositories must have different commits")
	}

	for _, tc := range []struct {
		name string
		env  []string
	}{
		{"different cwd", nil},
		{"inherited Git directories", []string{"GIT_DIR=" + filepath.Join(alternate, ".git"), "GIT_WORK_TREE=" + alternate, "GIT_COMMON_DIR=" + filepath.Join(alternate, ".git")}},
		{"inherited common directory", []string{"GIT_COMMON_DIR=" + filepath.Join(alternate, ".git")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output := filepath.Join(t.TempDir(), "capture-output")
			cmd := exec.Command("bash", "--noprofile", "--norc", "-e", "-o", "pipefail", "-c", script)
			cmd.Dir = alternate
			cmd.Env = append(append([]string{}, fixtureEnv...), "GITHUB_WORKSPACE="+workspace, "GITHUB_OUTPUT="+output)
			cmd.Env = append(cmd.Env, tc.env...)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("actual recovery capture failed: %v: %s", err, out)
			}
			got, err := os.ReadFile(output)
			if err != nil || string(got) != "sha="+workspaceSHA+"\n" {
				t.Fatalf("capture must emit workspace commit %s, not alternate %s: got %q, error %v", workspaceSHA, alternateSHA, got, err)
			}
		})
	}
}

// TestValidateWorkflowContractRejectsBrokenHealContracts removes one recovery safeguard per case.
func TestValidateWorkflowContractRejectsBrokenHealContracts(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		old         string
		replacement string
		wantError   string
	}{
		{
			name:        "missing heal job",
			old:         "  heal-prod-on-failure:",
			replacement: "  heal-prod-disabled:",
			wantError:   "missing heal-prod-on-failure job",
		},
		{
			name:        "missing deploy dependencies",
			old:         healDependencies,
			replacement: "    needs: [changes]",
			wantError:   "missing deploy dependencies",
		},
		{
			name:        "missing main checkout",
			old:         "          ref: main",
			replacement: "          ref: merge-group",
			wantError:   "missing current-main checkout",
		},
		{
			name:        "implicit condition",
			old:         "    if: >-",
			replacement: "    if: |",
			wantError:   "must use an explicit multiline condition",
		},
		{
			name:        "condition heals every successful deploy",
			old:         "needs.deploy-prod.result == 'failure'",
			replacement: "needs.deploy-prod.result == 'success'",
			wantError:   "must cover exactly failed, cancelled, and evicted-after-success deploys",
		},
		{
			// Without the evicted branch a successful deploy whose PR already
			// left the queue keeps its unmerged artifact in prod (#3091).
			name:        "condition drops the evicted branch",
			old:         "needs.merge-group-queue-membership.outputs.evicted == 'true'",
			replacement: "needs.merge-group-queue-membership.outputs.evicted == 'false'",
			wantError:   "must cover exactly failed, cancelled, and evicted-after-success deploys",
		},
		{
			name:        "missing queue-membership job",
			old:         "  merge-group-queue-membership:",
			replacement: "  merge-group-queue-check:",
			wantError:   "missing merge-group-queue-membership job",
		},
		{
			name:        "queue-membership job runs after an unsuccessful deploy",
			old:         "needs.deploy-prod.result == 'success'\n",
			replacement: "needs.deploy-prod.result == 'failure'\n",
			wantError:   "queue-membership job is missing successful-deploy condition",
		},
		{
			name:        "queue-membership job does not export its answer",
			old:         "      evicted: ${{ steps.membership.outputs.evicted }}",
			replacement: "      evicted: ${{ steps.other.outputs.evicted }}",
			wantError:   "queue-membership job is missing evicted output",
		},
		{
			name:        "queue-membership job reads the wrong ref",
			old:         "          EVICTED_HEAD_REF: ${{ github.event.merge_group.head_ref }}",
			replacement: "          EVICTED_HEAD_REF: ${{ github.ref }}",
			wantError:   "membership step is missing merge-group head ref input",
		},
		{
			name:        "queue-membership job reads the PR head instead of the deployment commit",
			old:         "          EVICTED_GROUP_SHA: ${{ github.event.merge_group.head_sha }}",
			replacement: "          EVICTED_GROUP_SHA: ${{ github.event.pull_request.head.sha }}",
			wantError:   "membership step is missing merge-group deployment commit input",
		},
		{
			name:        "queue-membership job cannot read deployment checks",
			old:         "      checks: read # prove a newer commit on the target branch deployed",
			replacement: "      checks: none",
			wantError:   "queue-membership job is missing deployment check read permission",
		},
		{
			// Without the group's creation time a re-enqueued PR's replacement entry
			// cannot be told apart from this group's own entry.
			name:        "queue-membership job reads the wrong creation time",
			old:         "          EVICTED_GROUP_CREATED_AT: ${{ github.event.merge_group.head_commit.timestamp }}",
			replacement: "          EVICTED_GROUP_CREATED_AT: ${{ github.event.repository.pushed_at }}",
			wantError:   "membership step is missing merge-group creation time input",
		},
		{
			// The output reads steps.membership, so the id on another step leaves
			// the check's answer unexported even though every line still exists.
			name:        "membership id moved onto another step",
			old:         "      - name: checkout\n        uses: actions/checkout@example\n      - name: read\n        id: membership\n",
			replacement: "      - name: checkout\n        id: membership\n        uses: actions/checkout@example\n      - name: read\n",
			wantError:   "membership step is missing merge-group head ref input",
		},
		{
			name:        "queue-membership job suppresses failure",
			old:         "    permissions:\n      pull-requests: read",
			replacement: "    continue-on-error: true\n    permissions:\n      pull-requests: read",
			wantError:   "must not suppress a failed check with continue-on-error",
		},
		{
			name:        "membership step suppresses failure",
			old:         "        run: scripts/merge-group-evicted.sh",
			replacement: "        continue-on-error: true\n        run: scripts/merge-group-evicted.sh",
			wantError:   "must not suppress a failed check with continue-on-error",
		},
		{
			name:        "membership step can be skipped",
			old:         "        run: scripts/merge-group-evicted.sh",
			replacement: "        if: ${{ false }}\n        run: scripts/merge-group-evicted.sh",
			wantError:   "membership step must not carry a condition that can skip it",
		},
		{
			name:        "queue-membership job cannot read pull requests",
			old:         "      pull-requests: read # read the PR's merge-queue state",
			replacement: "      pull-requests: none",
			wantError:   "queue-membership job is missing pull-request read permission",
		},
		{
			// Without the clause a preflight that refused the entry before production
			// was touched still queues a full restore deploy (#4937).
			name:        "condition heals a deploy that never reached production",
			old:         "      needs.deploy-prod.outputs.stopped_before_production != 'true' &&\n",
			replacement: "",
			wantError:   "must cover exactly failed, cancelled, and evicted-after-success deploys",
		},
		{
			name:        "condition drops cancellation",
			old:         "(needs.deploy-prod.result == 'cancelled' &&",
			replacement: "(needs.deploy-prod.result == 'failure' &&",
			wantError:   "must cover exactly failed, cancelled, and evicted-after-success deploys",
		},
		{
			name: "deploy job does not reach the deploy composite",
			old: `      - id: production-deploy
        if: needs.changes.outputs.production != 'false'
        uses: ./.github/actions/deploy-prod
        with:
          sops-age-key: placeholder`,
			replacement: "      - id: production-deploy\n        run: echo nothing",
			wantError:   "deploy job does not reach the shared deploy composite",
		},
		{
			name:        "missing deploy job",
			old:         "  deploy-prod:",
			replacement: "  deploy-prod-disabled:",
			wantError:   "missing deploy-prod job",
		},
		{
			// Re-deploying main cannot remove what a failed revision applied with
			// prune disabled, so without the check a green heal says nothing about
			// whether prod matches main (#3502).
			name:        "heal job drops the orphaned-object check",
			old:         "          ./scripts/check-flux-orphaned-objects.sh\n",
			replacement: "          echo healed\n",
			wantError:   "heal job does not check for objects the failed deploy left outside every Flux inventory",
		},
		{
			// Before the re-deploy, the check would read the failed revision's
			// state rather than the restored one.
			name:        "orphaned-object check runs before the re-deploy",
			old:         restoreDeployStep + orphanCheckStep,
			replacement: orphanCheckStep + restoreDeployStep,
			wantError:   "orphaned-object check must run after the heal re-deploys main",
		},
		{
			// Any early exit lets the heal pass without the check having run.
			name:        "orphaned-object check exits before it runs",
			old:         "          : \"${FLUX_ORPHANS_SINCE:?the merge group creation time is required}\"\n",
			replacement: "          exit 0\n",
			wantError:   "orphaned-object check must run exactly the pinned script",
		},
		{
			// Without a boundary the check fails on every older orphan, which a
			// retirement leaves on purpose.
			name:        "orphaned-object check tolerates a missing boundary",
			old:         "          : \"${FLUX_ORPHANS_SINCE:?the merge group creation time is required}\"\n",
			replacement: "",
			wantError:   "orphaned-object check must run exactly the pinned script",
		},
		{
			// A later boundary would pass the failed deploy's own residue off as
			// an older orphan, which the check only warns about.
			name:        "orphaned-object check judges residue from the wrong time",
			old:         "          FLUX_ORPHANS_SINCE: ${{ github.event.merge_group.head_commit.timestamp }}",
			replacement: "          FLUX_ORPHANS_SINCE: ${{ github.event.repository.pushed_at }}",
			wantError:   "orphaned-object check is missing the merge-group creation time",
		},
		{
			name:        "orphaned-object check defaults to skipping after a failure",
			old:         orphanCheckGuard,
			replacement: "",
			wantError:   "orphaned-object check must run after a successful restore or confirmed Flux revision unless cancelled",
		},
		{
			name:        "orphaned-object check can be skipped",
			old:         orphanCheckGuard,
			replacement: "        if: ${{ false }}\n",
			wantError:   "orphaned-object check must run after a successful restore or confirmed Flux revision unless cancelled",
		},
		{
			name:        "orphaned-object check can run before Flux confirms a revision",
			old:         orphanCheckGuard,
			replacement: "        if: ${{ !cancelled() }}\n",
			wantError:   "orphaned-object check must run after a successful restore or confirmed Flux revision unless cancelled",
		},
		{
			name:        "orphaned-object check can run during cancellation",
			old:         "          !cancelled() &&\n",
			replacement: "          always() &&\n",
			wantError:   "orphaned-object check must run after a successful restore or confirmed Flux revision unless cancelled",
		},
		{
			name:        "orphaned-object check ignores a confirmed revision after deploy failure",
			old:         orphanCheckGuard,
			replacement: "        if: >-\n          !cancelled() && steps.restore-main.outcome == 'success'\n",
			wantError:   "orphaned-object check must run after a successful restore or confirmed Flux revision unless cancelled",
		},
		{
			name:        "orphaned-object check ignores a successful deploy from an older revision",
			old:         orphanCheckGuard,
			replacement: "        if: >-\n          !cancelled() && steps.restore-main.outputs.flux_revision_ready == 'true'\n",
			wantError:   "orphaned-object check must run after a successful restore or confirmed Flux revision unless cancelled",
		},
		{
			name:        "orphaned-object check reads the wrong step",
			old:         "steps.restore-main.outputs.flux_revision_ready",
			replacement: "steps.unrelated.outputs.flux_revision_ready",
			wantError:   "orphaned-object check must run after a successful restore or confirmed Flux revision unless cancelled",
		},
		{
			name:        "heal deploy has the wrong step id",
			old:         "      - id: restore-main\n",
			replacement: "      - id: restore-other\n",
			wantError:   "heal job must run the shared deploy composite unconditionally with id restore-main",
		},
		{
			name:        "restore id moved onto another step",
			old:         "      - id: restore-main\n        uses: ./.github/actions/deploy-prod\n",
			replacement: "      - id: restore-main\n        run: read-fixture\n      - uses: ./.github/actions/deploy-prod\n",
			wantError:   "heal job must run the shared deploy composite unconditionally with id restore-main",
		},
		{
			name:        "heal deploy can skip both restore and orphaned-object check",
			old:         "      - id: restore-main\n",
			replacement: "      - id: restore-main\n        if: ${{ false }}\n",
			wantError:   "heal job must run the shared deploy composite unconditionally with id restore-main",
		},
		{
			name:        "orphaned-object check suppresses failure",
			old:         orphanCheckGuard,
			replacement: orphanCheckGuard + "        continue-on-error: true\n",
			wantError:   "heal job must not suppress a failed check with continue-on-error",
		},
		{
			name:        "heal job suppresses failure",
			old:         "    permissions:\n      actions: read\n      pull-requests: read\n    steps:\n",
			replacement: "    permissions:\n      actions: read\n      pull-requests: read\n    continue-on-error: true\n    steps:\n",
			wantError:   "heal job must not suppress a failed check with continue-on-error",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			workflow := strings.Replace(validWorkflow, tt.old, tt.replacement, 1)
			if workflow == validWorkflow {
				t.Fatalf("test replacement %q did not change workflow", tt.old)
			}

			err := validateWorkflowContract(workflow)
			if err == nil || !strings.Contains(err.Error(), tt.wantError) {
				t.Fatalf("validateWorkflowContract() error = %v, want containing %q", err, tt.wantError)
			}
		})
	}
}

// TestProductionLocks breaks each part of the lock on the deploy and the heal in turn, in the
// fixture and in the real workflow. Without any one of them two deploys could overlap or a
// waiting one could be dropped.
func TestProductionLocks(t *testing.T) {
	actual, err := os.ReadFile("../../.github/workflows/ci.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for source, workflow := range map[string]string{"fixture": validWorkflow, "ci.yaml": string(actual)} {
		for key, label := range map[string]string{"deploy-prod": "deploy", "heal-prod-on-failure": "heal"} {
			for _, tc := range []struct{ old, replacement, wantError string }{
				{"      group: prod-deploy\n", "      group: other-deploy\n", "missing shared production lock"},
				{"      cancel-in-progress: false\n", "      cancel-in-progress: true\n", "missing non-preempting production lock"},
				{"      cancel-in-progress: false\n", "", "missing non-preempting production lock"},
				{"      queue: max\n", "", "missing queued production lock"},
			} {
				t.Run(source+" "+label+" "+strings.TrimSpace(tc.old)+" to "+strconv.Quote(strings.TrimSpace(tc.replacement)), func(t *testing.T) {
					before, job, found := strings.Cut(workflow, "\n  "+key+":\n")
					broken := strings.Replace(job, tc.old, tc.replacement, 1)
					if !found || broken == job {
						t.Fatalf("%q did not change the %s job", tc.old, label)
					}
					err := validateWorkflowContract(before + "\n  " + key + ":\n" + broken)
					if err == nil || err.Error() != label+" job is "+tc.wantError {
						t.Fatalf("validateWorkflowContract() error = %v, want %s job is %s", err, label, tc.wantError)
					}
				})
			}
		}
	}
}

// TestSharedProductionLockAnchor accepts a deploy that takes its lock from an anchor in another job.
func TestSharedProductionLockAnchor(t *testing.T) {
	const lock = "    concurrency:\n      group: prod-deploy\n      cancel-in-progress: false\n      queue: max\n"
	anchor := strings.Replace(lock, "concurrency:", "concurrency: &prod_lock", 1)
	shared := strings.Replace(validWorkflow, "  changes:\n    runs-on: ubuntu-latest\n", "  changes:\n    runs-on: ubuntu-latest\n"+anchor, 1)
	before, deploy, _ := strings.Cut(shared, "\n  deploy-prod:\n")
	shared = before + "\n  deploy-prod:\n" + strings.Replace(deploy, lock, "    concurrency: *prod_lock\n", 1)
	if strings.Count(shared, "prod_lock") != 2 {
		t.Fatal("fixture does not share the lock")
	}
	if err := validateWorkflowContract(shared); err != nil {
		t.Fatalf("shared lock refused: %v", err)
	}
	if err := validateWorkflowContract(strings.Replace(shared, "group: prod-deploy", "group: other-deploy", 1)); err == nil || err.Error() != "deploy job is missing shared production lock" {
		t.Fatalf("wrong shared lock reported: %v", err)
	}
}

// TestRunReportsValidationResult checks success and failure diagnostics at the command boundary.
func TestRunReportsValidationResult(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		workflow   string
		wantCode   int
		wantStdout string
		wantStderr string
	}{
		{
			name:       "valid contract",
			workflow:   validWorkflow,
			wantCode:   0,
			wantStdout: "Merge-group heal workflow contract passed.\n",
		},
		{
			name:       "invalid contract",
			workflow:   strings.Replace(validWorkflow, "          ref: main", "          ref: merge-group", 1),
			wantCode:   1,
			wantStderr: "merge-group heal contract: heal job is missing current-main checkout\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			workflowPath := filepath.Join(t.TempDir(), "ci.yaml")
			if err := os.WriteFile(workflowPath, []byte(tt.workflow), 0o600); err != nil {
				t.Fatalf("write workflow: %v", err)
			}

			var stdout bytes.Buffer
			var stderr bytes.Buffer
			if got := run(workflowPath, &stdout, &stderr); got != tt.wantCode {
				t.Fatalf("run() code = %d, want %d", got, tt.wantCode)
			}
			if got := stdout.String(); got != tt.wantStdout {
				t.Fatalf("run() stdout = %q, want %q", got, tt.wantStdout)
			}
			if got := stderr.String(); got != tt.wantStderr {
				t.Fatalf("run() stderr = %q, want %q", got, tt.wantStderr)
			}
		})
	}
}

// TestRunReportsWorkflowReadFailure prevents a missing workflow from reporting success.
func TestRunReportsWorkflowReadFailure(t *testing.T) {
	t.Parallel()

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	workflowPath := filepath.Join(t.TempDir(), "missing.yaml")

	if got := run(workflowPath, &stdout, &stderr); got != 1 {
		t.Fatalf("run() code = %d, want 1", got)
	}
	if stdout.Len() != 0 {
		t.Fatalf("run() stdout = %q, want empty", stdout.String())
	}
	if got := stderr.String(); !strings.Contains(got, "merge-group heal contract: read workflow:") {
		t.Fatalf("run() stderr = %q, want read failure", got)
	}
}

// TestRunCLIUsesExplicitWorkflowPathOutsideRepository rejects reliance on the current directory.
func TestRunCLIUsesExplicitWorkflowPathOutsideRepository(t *testing.T) {
	workflowPath := filepath.Join(t.TempDir(), "ci.yaml")
	if err := os.WriteFile(workflowPath, []byte(validWorkflow), 0o600); err != nil {
		t.Fatalf("write workflow: %v", err)
	}
	t.Chdir(t.TempDir())

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	if got := runCLI([]string{workflowPath}, &stdout, &stderr); got != 0 {
		t.Fatalf("runCLI() code = %d, want 0; stderr = %q", got, stderr.String())
	}
	if got := stdout.String(); got != "Merge-group heal workflow contract passed.\n" {
		t.Fatalf("runCLI() stdout = %q", got)
	}
}

// TestRunCLIRequiresOneWorkflowPath rejects absent and ambiguous workflow arguments.
func TestRunCLIRequiresOneWorkflowPath(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		args []string
	}{
		{name: "missing path"},
		{name: "extra path", args: []string{"ci.yaml", "other.yaml"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var stdout bytes.Buffer
			var stderr bytes.Buffer
			if got := runCLI(tt.args, &stdout, &stderr); got != 2 {
				t.Fatalf("runCLI() code = %d, want 2", got)
			}
			if stdout.Len() != 0 {
				t.Fatalf("runCLI() stdout = %q, want empty", stdout.String())
			}
			if got := stderr.String(); got != "usage: validate-merge-group-heal <workflow-path>\n" {
				t.Fatalf("runCLI() stderr = %q", got)
			}
		})
	}
}

// productionOutcomeStep is the deploy job's final step: the only writer of
// the output that lets the heal stand down (#4937).
const productionOutcomeStep = `      - name: record whether production was left untouched
        id: production-outcome
        if: always()
        env:
          PREFLIGHT_OUTCOME: ${{ steps.queue-preflight.outcome }}
          PRODUCTION_OUTCOME: ${{ steps.production-deploy.outcome }}
          SERVERS_STOPPED: ${{ steps.production-deploy.outputs.stopped_before_production }}
        run: |
          if [[ "${GITHUB_RUN_ATTEMPT}" == '1' && ( ( "${PREFLIGHT_OUTCOME}" == 'failure' && "${PRODUCTION_OUTCOME}" == 'skipped' ) ||
            ( "${PREFLIGHT_OUTCOME}" == 'success' && "${PRODUCTION_OUTCOME}" == 'failure' && "${SERVERS_STOPPED}" == 'true' ) ) ]]; then
            printf 'stopped_before_production=true\n' >>"${GITHUB_OUTPUT}"
          fi
`
