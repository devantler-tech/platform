// Command validate-merge-group-heal checks that the prod-healing job in a
// workflow can still do its job.
//
// The heal job restores main after a merge-group deploy fails. It must fire on a failed or cancelled
// merge-group deploy that actually touched k8s, or on a successful one whose
// PR had already left the queue (#3091), and on nothing else — not even a
// failed deploy whose queue preflight refused the entry before production was
// touched, which a pinned outcome step reports (#4937); it must
// hold the shared prod-deploy lock; that lock must not be preemptible, or the
// heal is cancelled by the next deploy midway through; it must check out
// main, or it restores the wrong revision; it must re-deploy through the
// shared deploy composite; and it must then check for objects the failed deploy left outside every Flux
// inventory, or its success does not mean prod matches main (#3502).
//
// Each is a line or a step of workflow YAML, and none of them fails loudly when
// it is wrong — the damage shows up later, during an incident, when the heal
// either does not run or restores the wrong thing. Pinning all of them here turns
// that into a CI failure on the pull request that breaks one.
package main

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

const expectedHealCondition = "always() && " +
	"github.event_name == 'merge_group' && " +
	"needs.changes.outputs.k8s == 'true' && " +
	"needs.changes.outputs.production != 'false' && " +
	"needs.deploy-prod.outputs.stopped_before_production != 'true' && " +
	"(needs.deploy-prod.result == 'failure' || " +
	"(needs.deploy-prod.result == 'cancelled' && " +
	"(github.run_attempt != 1 || needs.classify-cancelled-deploy.result != 'success' || " +
	"needs.classify-cancelled-deploy.outputs.never_started != 'true')) || " +
	"(needs.deploy-prod.result == 'success' && " +
	"needs.merge-group-queue-membership.outputs.evicted == 'true'))"

// The shared composite both prod-deploy paths call.
const deployCompositePath = "./.github/actions/deploy-prod"

// Re-deploying main restores what main declares, but an object the failed
// revision applied with `prune: disabled` stays behind outside every Flux
// inventory, and the heal used to report success over it (#3502). This check
// is what makes a green heal mean prod matches main.
const (
	restoreDeployStepID = "restore-main"
	// A successful restore covers revisions of main that predate the output.
	orphanCheckCondition = "!cancelled() && (steps." + restoreDeployStepID + ".outcome == 'success' || " +
		"steps." + restoreDeployStepID + ".outputs.flux_revision_ready == 'true')"
	orphanCheckCommand  = "./scripts/check-flux-orphaned-objects.sh"
	orphanCheckSince    = "          FLUX_ORPHANS_SINCE: ${{ github.event.merge_group.head_commit.timestamp }}"
	orphanCheckBase     = "          FLUX_ORPHANS_BASE_SHA: ${{ github.event.merge_group.base_sha }}"
	orphanCheckRecovery = "          FLUX_ORPHANS_RECOVERY_SHA: ${{ steps.recovery-baseline.outputs.sha }}"
	recoveryBaselineRun = `        run: |
          recovery_sha="$(env -u GIT_DIR -u GIT_WORK_TREE -u GIT_COMMON_DIR \
            git --no-replace-objects -C "${GITHUB_WORKSPACE:?the recovery checkout workspace is required}" \
            rev-parse --verify 'HEAD^{commit}')"
          [[ "${recovery_sha}" =~ ^[0-9a-f]{40}$ ]]
          printf 'sha=%s\n' "${recovery_sha}" >>"${GITHUB_OUTPUT}"`
	// The whole script of the step. Pinning it stops an early exit, which would
	// skip the check in a heal that reports success, and a missing boundary from
	// silently failing every older orphan. A missing check script fails the step.
	orphanCheckRun = `        run: |
          : "${FLUX_ORPHANS_SINCE:?the merge group creation time is required}"
          ./scripts/check-flux-orphaned-objects.sh`
)

// validateWorkflowContract checks the complete CI recovery path without executing it.
func validateWorkflowContract(workflow string) error {
	healJob, ok := extractJob(workflow, "heal-prod-on-failure")
	if !ok {
		return errors.New("missing heal-prod-on-failure job")
	}
	// Dependency order and flow/block formatting do not change GitHub's wait
	// graph. Require the exact distinct dependencies from parsed YAML.
	var parsed struct {
		Needs []string `yaml:"needs"`
	}
	expected := map[string]bool{
		"changes": true, "deploy-prod": true,
		"validate-publication-contract": true, "merge-group-queue-membership": true,
		"classify-cancelled-deploy": true,
	}
	if err := yaml.Unmarshal([]byte(healJob), &parsed); err != nil {
		return fmt.Errorf("heal job has invalid YAML: %w", err)
	}
	if len(parsed.Needs) != len(expected) {
		return errors.New("heal job is missing deploy dependencies")
	}
	for _, dependency := range parsed.Needs {
		if !expected[dependency] {
			return errors.New("heal job is missing deploy dependencies")
		}
		delete(expected, dependency)
	}

	requirements := []struct {
		line        string
		description string
	}{
		{line: "          ref: main", description: "current-main checkout"},
	}
	for _, requirement := range requirements {
		if !containsExactLine(healJob, requirement.line) {
			return fmt.Errorf("heal job is missing %s", requirement.description)
		}
	}

	condition, ok := extractMultilineCondition(healJob)
	if !ok {
		return errors.New("heal job must use an explicit multiline condition")
	}
	if strings.Join(strings.Fields(condition), " ") != expectedHealCondition {
		return errors.New(
			"heal condition must cover exactly failed, cancelled, and evicted-after-success deploys",
		)
	}

	// The heal's result is what says prod was restored, so nothing in it may let
	// a failed step pass.
	if hasKey(healJob, "continue-on-error") {
		return errors.New("heal job must not suppress a failed check with continue-on-error")
	}

	if err := validateMembershipJob(workflow); err != nil {
		return err
	}
	if err := validateCancellationJob(workflow); err != nil {
		return err
	}

	// Both jobs must reach the same shared composite: the heal is only a heal
	// if it re-deploys main through the path the failed deploy took.
	for _, target := range []struct{ key, label string }{
		{"deploy-prod", "deploy"},
		{"heal-prod-on-failure", "heal"},
	} {
		if err := validateReachesDeploy(workflow, target.key, target.label); err != nil {
			return err
		}
		if err := validateProductionLock(workflow, target.key, target.label); err != nil {
			return err
		}
	}

	if err := validateProductionOutcome(workflow); err != nil {
		return err
	}
	if err := validateNewerDeploy(workflow); err != nil {
		return err
	}

	return validateOrphanCheck(healJob)
}

const cancellationJobKey = "classify-cancelled-deploy"

const expectedCancellationCondition = "always() && github.event_name == 'merge_group' && " +
	"github.run_attempt == 1 && needs.changes.outputs.k8s == 'true' && " +
	"needs.changes.outputs.production != 'false' && needs.deploy-prod.result == 'cancelled'"

// Reject keys such as environment, concurrency, and continue-on-error. The
// receipt job must be isolated from production credentials and the shared lock.
type cancellationReceiptJob struct {
	Name        string            `yaml:"name"`
	Needs       []string          `yaml:"needs"`
	If          string            `yaml:"if"`
	RunsOn      string            `yaml:"runs-on"`
	Timeout     int               `yaml:"timeout-minutes"`
	Permissions map[string]string `yaml:"permissions"`
	Outputs     map[string]string `yaml:"outputs"`
	Steps       []struct {
		Name  string            `yaml:"name"`
		ID    string            `yaml:"id"`
		Shell string            `yaml:"shell"`
		Env   map[string]string `yaml:"env"`
		Run   string            `yaml:"run"`
	} `yaml:"steps"`
}

func validateCancellationJob(workflow string) error {
	job, ok := extractJob(workflow, cancellationJobKey)
	if !ok {
		return errors.New("missing cancellation receipt job")
	}
	var parsed cancellationReceiptJob
	decoder := yaml.NewDecoder(strings.NewReader(job))
	decoder.KnownFields(true)
	if err := decoder.Decode(&parsed); err != nil {
		return fmt.Errorf("cancellation receipt must use an isolated read-only job: %w", err)
	}
	if !slices.Equal(parsed.Needs, []string{"changes", "deploy-prod"}) ||
		strings.Join(strings.Fields(parsed.If), " ") != expectedCancellationCondition ||
		parsed.RunsOn != "ubuntu-24.04-arm" || parsed.Timeout != 2 ||
		!maps.Equal(parsed.Permissions, map[string]string{"actions": "read"}) {
		return errors.New("cancellation receipt must run a bounded job with Actions read access after the first cancelled deploy")
	}
	if !maps.Equal(parsed.Outputs, map[string]string{"never_started": "${{ steps.receipt.outputs.never_started }}"}) ||
		len(parsed.Steps) != 1 {
		return errors.New("cancellation receipt must come from the single receipt step")
	}
	step := parsed.Steps[0]
	if step.ID != "receipt" || step.Shell != "bash" || strings.TrimSpace(step.Run) == "" ||
		!maps.Equal(step.Env, map[string]string{"GH_TOKEN": "${{ github.token }}"}) {
		return errors.New("cancellation receipt step must run in Bash with only the Actions token")
	}
	return nil
}

// validateOrphanCheck pins the step that fails the heal when an object the
// failed deploy applied is still in prod outside every Flux inventory. It must
// audit the restored revision even if a later check inside the deploy failed.
func validateOrphanCheck(healJob string) error {
	check, ok := extractStep(healJob, func(line string) bool {
		return strings.TrimSpace(line) == orphanCheckCommand
	})
	if !ok {
		return errors.New("heal job does not check for objects the failed deploy left outside every Flux inventory")
	}
	var audit []struct {
		If string `yaml:"if"`
	}
	if err := yaml.Unmarshal([]byte(check), &audit); err != nil {
		return fmt.Errorf("parse orphaned-object check: %w", err)
	}
	if len(audit) != 1 || strings.Join(strings.Fields(audit[0].If), " ") != orphanCheckCondition {
		return errors.New("orphaned-object check must run after a successful restore or confirmed Flux revision unless cancelled")
	}
	// Only objects created since the merge group was built can be its deploy's
	// residue; the check warns about older ones without failing. A later
	// boundary would pass that residue off as an older orphan.
	if !containsExactLine(check, orphanCheckSince) {
		return errors.New("orphaned-object check is missing the merge-group creation time")
	}
	if !containsExactLine(check, orphanCheckBase) {
		return errors.New("orphaned-object check is missing the merge-group base")
	}
	if !containsExactLine(check, orphanCheckRecovery) {
		return errors.New("orphaned-object check is missing the recovery checkout input")
	}
	baseline, ok := extractStep(healJob, func(line string) bool {
		return strings.TrimSpace(line) == "id: recovery-baseline"
	})
	if !ok || hasKey(baseline, "if") || hasKey(baseline, "working-directory") || hasKey(baseline, "env") ||
		!containsExactLine(baseline, "        shell: bash") ||
		!strings.HasSuffix(strings.TrimRight(baseline, "\n "), recoveryBaselineRun) {
		return errors.New("heal job is missing the unconditional recorded recovery checkout step")
	}
	if !strings.HasSuffix(strings.TrimRight(check, "\n "), orphanCheckRun) {
		return errors.New("orphaned-object check must run exactly the pinned script")
	}

	deploy, ok := extractDeployStep(healJob)
	if !ok {
		return errors.New("heal job does not reach the shared deploy composite")
	}
	var restore []struct {
		ID   string `yaml:"id"`
		Uses string `yaml:"uses"`
		If   any    `yaml:"if"`
	}
	if err := yaml.Unmarshal([]byte(deploy), &restore); err != nil {
		return fmt.Errorf("parse heal deploy step: %w", err)
	}
	if len(restore) != 1 || restore[0].ID != restoreDeployStepID || restore[0].Uses != deployCompositePath || restore[0].If != nil {
		return errors.New("heal job must run the shared deploy composite unconditionally with id restore-main")
	}
	if strings.Index(healJob, check) < strings.Index(healJob, deploy) {
		return errors.New("orphaned-object check must run after the heal re-deploys main")
	}
	if strings.Index(healJob, baseline) > strings.Index(healJob, deploy) ||
		strings.Index(healJob, baseline) < strings.Index(healJob, "          ref: main") {
		return errors.New("recorded recovery checkout step must follow checkout and precede deployment")
	}
	return nil
}

// CD reaches the same composite, but has no merge-group heal or membership
// jobs. Check only that its deploy job reaches it, with the same contract as CI.
func validateReachesDeploy(workflow, jobKey, label string) error {
	job, ok := extractJob(workflow, jobKey)
	if !ok {
		return fmt.Errorf("missing %s job", jobKey)
	}
	if _, ok := extractDeployStep(job); !ok {
		return fmt.Errorf("%s job does not reach the shared deploy composite", label)
	}
	return nil
}

// validateProductionLock keeps two production jobs from running at once. Each must take the
// shared lock, never cancel the job that holds it, and queue rather than replace a waiting job.
// It reads the whole workflow, because a job may take its lock from a YAML anchor in another job.
func validateProductionLock(workflow, jobKey, label string) error {
	var parsed struct {
		Jobs map[string]struct {
			Concurrency struct {
				Group  string `yaml:"group"`
				Cancel *bool  `yaml:"cancel-in-progress"`
				Queue  string `yaml:"queue"`
			} `yaml:"concurrency"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(workflow), &parsed); err != nil {
		return fmt.Errorf("parse workflow: %w", err)
	}
	lock := parsed.Jobs[jobKey].Concurrency
	switch {
	case lock.Group != "prod-deploy":
		return fmt.Errorf("%s job is missing shared production lock", label)
	case lock.Cancel == nil || *lock.Cancel:
		return fmt.Errorf("%s job is missing non-preempting production lock", label)
	case lock.Queue != "max":
		return fmt.Errorf("%s job is missing queued production lock", label)
	}
	return nil
}

// validateMembershipJob pins the job that tells the heal whether a successful
// deploy's PR already left the merge queue (#3091). If it stops running after a
// successful deploy, stops reading the merge group's own ref, stops
// exporting its answer, or is allowed to fail quietly, the heal's evicted
// branch reads an empty output and silently never fires — the same unmerged
// artifact left in prod that the heal exists to remove.
func validateMembershipJob(workflow string) error {
	job, ok := extractJob(workflow, "merge-group-queue-membership")
	if !ok {
		return errors.New("missing merge-group-queue-membership job")
	}
	jobRequirements := []struct {
		line        string
		description string
	}{
		{
			line:        "    needs: [changes, deploy-prod]",
			description: "deploy dependency",
		},
		{
			line: "    if: github.event_name == 'merge_group' && " +
				"needs.changes.outputs.k8s == 'true' && needs.changes.outputs.production != 'false' && needs.deploy-prod.result == 'success'",
			description: "successful-deploy condition",
		},
		{line: "      checks: read # prove a newer commit on the target branch deployed", description: "deployment check read permission"},
		{line: "      pull-requests: read # read the PR's merge-queue state", description: "pull-request read permission"},
		{line: "      evicted: ${{ steps.membership.outputs.evicted }}", description: "evicted output"},
	}
	for _, requirement := range jobRequirements {
		if !containsExactLine(job, requirement.line) {
			return fmt.Errorf("queue-membership job is missing %s", requirement.description)
		}
	}

	// A failed read must fail the job. continue-on-error at either scope lets it
	// succeed with no output, which the heal reads as "not evicted".
	if hasKey(job, "continue-on-error") {
		return errors.New("queue-membership job must not suppress a failed check with continue-on-error")
	}

	// The output names the step by id, so the id, its inputs and the command
	// must belong to ONE step; lines matched anywhere in the job would still
	// pass after the id moved onto an unrelated step.
	step, ok := extractStep(job, func(line string) bool {
		return strings.TrimPrefix(strings.TrimSpace(line), "- ") == "id: membership"
	})
	if !ok {
		return errors.New("queue-membership job is missing membership step id")
	}
	// A skipped step succeeds with no output, which the heal also reads as
	// "not evicted", so the step runs whenever its job does.
	if hasKey(step, "if") {
		return errors.New("membership step must not carry a condition that can skip it")
	}
	stepRequirements := []struct {
		line        string
		description string
	}{
		{
			line:        "          EVICTED_HEAD_REF: ${{ github.event.merge_group.head_ref }}",
			description: "merge-group head ref input",
		},
		{
			line:        "          EVICTED_GROUP_SHA: ${{ github.event.merge_group.head_sha }}",
			description: "merge-group deployment commit input",
		},
		{
			line:        "          EVICTED_GROUP_CREATED_AT: ${{ github.event.merge_group.head_commit.timestamp }}",
			description: "merge-group creation time input",
		},
		{line: "        run: scripts/merge-group-evicted.sh", description: "eviction check"},
	}
	for _, requirement := range stepRequirements {
		if !containsExactLine(step, requirement.line) {
			return fmt.Errorf("membership step is missing %s", requirement.description)
		}
	}
	return nil
}

// extractJob isolates a named job so sibling jobs cannot satisfy its checks.
func extractJob(workflow string, jobKey string) (string, bool) {
	lines := strings.Split(workflow, "\n")
	start := -1
	header := "  " + jobKey + ":"
	for i, line := range lines {
		if line == header {
			start = i + 1
			break
		}
	}
	if start < 0 {
		return "", false
	}

	end := len(lines)
	for i := start; i < len(lines); i++ {
		line := lines[i]
		if strings.HasPrefix(line, "  ") &&
			!strings.HasPrefix(line, "   ") &&
			strings.HasSuffix(line, ":") {
			end = i
			break
		}
	}

	return strings.Join(lines[start:end], "\n"), true
}

// extractDeployStep returns the one step in a job that reaches the shared
// deploy composite, so an input can be checked against THAT step rather than
// against the whole job. It walks back from the `uses:` line to the list-item
// start, because a step may declare `with:` before `uses:`.
func extractDeployStep(job string) (string, bool) {
	// A step may write `- uses: …` on the list-item line itself or put `uses:`
	// on its own line under `- name:`; both spellings are the same step.
	return extractStep(job, func(line string) bool {
		return strings.TrimPrefix(strings.TrimSpace(line), "- ") == "uses: "+deployCompositePath
	})
}

// extractStep returns the step containing the first line that matches, from
// its list-item start to the next sibling step.
func extractStep(job string, matches func(string) bool) (string, bool) {
	lines := strings.Split(job, "\n")
	target := -1
	for i, line := range lines {
		if matches(line) {
			target = i
			break
		}
	}
	if target < 0 {
		return "", false
	}

	start := 0
	for i := target; i >= 0; i-- {
		if strings.HasPrefix(strings.TrimLeft(lines[i], " "), "- ") {
			start = i
			break
		}
	}
	indent := len(lines[start]) - len(strings.TrimLeft(lines[start], " "))

	end := len(lines)
	for i := start + 1; i < len(lines); i++ {
		trimmed := strings.TrimLeft(lines[i], " ")
		if trimmed == "" {
			continue
		}
		lineIndent := len(lines[i]) - len(trimmed)
		if lineIndent < indent || (lineIndent == indent && strings.HasPrefix(trimmed, "- ")) {
			end = i
			break
		}
	}

	return strings.Join(lines[start:end], "\n"), true
}

// hasKey reports whether any line of a job or step sets the YAML key, either on
// its own line or on a list item's first line.
func hasKey(block string, key string) bool {
	for _, line := range strings.Split(block, "\n") {
		if strings.HasPrefix(strings.TrimPrefix(strings.TrimSpace(line), "- "), key+":") {
			return true
		}
	}
	return false
}

// containsExactLine requires a complete YAML line rather than a matching comment or suffix.
func containsExactLine(block string, want string) bool {
	for _, line := range strings.Split(block, "\n") {
		if line == want {
			return true
		}
	}
	return false
}

// extractMultilineCondition reads the folded job condition and stops at the next key.
func extractMultilineCondition(job string) (string, bool) {
	lines := strings.Split(job, "\n")
	for i, line := range lines {
		if line != "    if: >-" {
			continue
		}

		conditionLines := make([]string, 0, 5)
		for _, conditionLine := range lines[i+1:] {
			if !strings.HasPrefix(conditionLine, "      ") {
				break
			}
			conditionLines = append(conditionLines, conditionLine)
		}
		if len(conditionLines) == 0 {
			return "", false
		}
		return strings.Join(conditionLines, "\n"), true
	}

	return "", false
}

// run reports workflow read or contract failures through the command's exit status.
func run(workflowPath string, stdout io.Writer, stderr io.Writer) int {
	workflow, err := os.ReadFile(workflowPath) //nolint:gosec // The explicit CLI path is the validator input.
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "merge-group heal contract: read workflow: %v\n", err)
		return 1
	}

	if err := validateWorkflowContract(string(workflow)); err != nil {
		_, _ = fmt.Fprintf(stderr, "merge-group heal contract: %v\n", err)
		return 1
	}

	_, _ = fmt.Fprintln(stdout, "Merge-group heal workflow contract passed.")
	return 0
}

// runCLI requires an explicit workflow path, including when invoked outside the repository.
func runCLI(args []string, stdout io.Writer, stderr io.Writer) int {
	if len(args) == 2 && args[0] == "--deploy-only" {
		return runDeployOnly(args[1], stdout, stderr)
	}
	if len(args) != 1 || strings.HasPrefix(args[0], "--") {
		_, _ = fmt.Fprintln(stderr, "usage: validate-merge-group-heal <workflow-path>")
		return 2
	}
	return run(args[0], stdout, stderr)
}

// runDeployOnly validates the CD workflow's deploy job without requiring CI-only jobs.
func runDeployOnly(workflowPath string, stdout, stderr io.Writer) int {
	workflow, err := os.ReadFile(workflowPath) //nolint:gosec // Explicit validator input.
	if err == nil {
		err = validateReachesDeploy(string(workflow), "deploy-prod", "deploy")
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "deploy workflow contract (%s): %v\n", workflowPath, err)
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "Deploy workflow contract passed (%s).\n", workflowPath)
	return 0
}

// main selects the CI or CD validation mode and preserves its exit status.
func main() {
	os.Exit(runCLI(os.Args[1:], os.Stdout, os.Stderr))
}
