package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/devantler-tech/platform/internal/productioninputs"
)

const (
	workflowPath  = ".github/workflows/ci.yaml"
	manualPath    = ".github/workflows/cd.yaml"
	rebuildPath   = ".github/workflows/dr-rebuild.yaml"
	actionPath    = ".github/actions/deploy-prod/action.yml"
	actionUse     = "./.github/actions/deploy-prod"
	restrictRun   = "go run ./scripts/production-inputs restrict"
	restrictGuard = "inputs.production-inputs-only == 'true'"
	restrictInput = "production-inputs-only"
	// classifierStep is the whole script of the changes job's classifier step.
	classifierStep = `answer=production=true
checked_out="$(git rev-parse --verify 'HEAD^{commit}' 2>/dev/null || true)"
if [ -n "$QUEUE_HEAD_SHA" ] && [ "$checked_out" = "$QUEUE_HEAD_SHA" ] &&
  git diff --quiet --end-of-options "$QUEUE_BASE_SHA" "$QUEUE_HEAD_SHA" -- scripts/production-inputs internal/productioninputs go.mod go.sum .github/workflows/ci.yaml 2>/dev/null; then
  reported="$(go run ./scripts/production-inputs changed --base "$QUEUE_BASE_SHA" --head "$QUEUE_HEAD_SHA" || true)"
  if [ "$reported" = production=false ]; then
    answer=production=false
  fi
else
  echo '- Production inputs: production=true (the classifier, its Go module files or this workflow changed, or the queue commits could not be confirmed).' >>"${GITHUB_STEP_SUMMARY:-/dev/null}" || true
fi
echo "$answer"
echo "$answer" >>"$GITHUB_OUTPUT"`
)

// repositoryRoot returns the checkout these tests run in.
func repositoryRoot(t *testing.T) string {
	t.Helper()
	output, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		t.Fatalf("these tests read the repository they run in: %v", err)
	}
	return strings.TrimSpace(string(output))
}

func readFile(t *testing.T, root, file string) string {
	t.Helper()
	text, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(file)))
	if err != nil {
		t.Fatal(err)
	}
	return string(text)
}

type step struct {
	ID       string         `yaml:"id"`
	Name     string         `yaml:"name"`
	If       string         `yaml:"if"`
	Uses     string         `yaml:"uses"`
	Run      string         `yaml:"run"`
	Shell    string         `yaml:"shell"`
	Dir      string         `yaml:"working-directory"`
	Continue any            `yaml:"continue-on-error"`
	With     map[string]any `yaml:"with"`
	Env      map[string]any `yaml:"env"`
}

type workflow struct {
	Jobs map[string]struct {
		If      string            `yaml:"if"`
		Needs   any               `yaml:"needs"`
		Outputs map[string]string `yaml:"outputs"`
		Steps   []step            `yaml:"steps"`
	} `yaml:"jobs"`
}

type action struct {
	Inputs map[string]struct {
		Default  string `yaml:"default"`
		Required bool   `yaml:"required"`
	} `yaml:"inputs"`
	Runs struct {
		Steps []step `yaml:"steps"`
	} `yaml:"runs"`
}

// wiringFault names the first way the workflows and the action fail to run
// every production deploy from the production inputs.
func wiringFault(ci, manual, rebuild, deploy string) string {
	var queue, cd, dr workflow
	var composite action
	for text, target := range map[string]any{ci: &queue, manual: &cd, rebuild: &dr, deploy: &composite} {
		if err := yaml.Unmarshal([]byte(text), target); err != nil {
			return "unparsable: " + err.Error()
		}
	}

	input, declared := composite.Inputs[restrictInput]
	if !declared || input.Default != "false" || input.Required {
		return "the action must declare the restriction as an optional input that is off by default"
	}
	steps := composite.Runs.Steps
	if len(steps) < 2 {
		return "the action has too few steps to hold its gate and the restriction"
	}
	restriction := steps[1]
	if strings.TrimSpace(restriction.Run) != restrictRun || restriction.If != restrictGuard ||
		restriction.Shell != "bash" || restriction.Continue != nil || restriction.Uses != "" || len(restriction.Env) != 0 {
		return "the action's second step must be the plain restriction, run only when the input asks for it"
	}
	for index, other := range steps {
		if index != 1 && (strings.Contains(other.Run, "production-inputs restrict") || strings.Contains(other.If, restrictInput)) {
			return "only the action's second step may restrict the working tree or read its input"
		}
	}
	// Nothing but the pinned recovery gate may run before the restriction.
	if steps[0].Uses != "" || steps[0].ID != "verify_recovery_source" {
		return "only the recovery gate may precede the restriction"
	}

	calls := func(parsed workflow, job string) []step {
		var found []step
		for _, candidate := range parsed.Jobs[job].Steps {
			if candidate.Uses == actionUse {
				found = append(found, candidate)
			}
		}
		return found
	}
	queued := calls(queue, "deploy-prod")
	if len(queued) != 1 || queued[0].With[restrictInput] != "true" {
		return "the merge-queue deploy must call the action once with the restriction on"
	}
	manually := calls(cd, "deploy-prod")
	if len(manually) != 1 || manually[0].With[restrictInput] != "true" {
		return "the manual deploy must call the action once with the restriction on"
	}
	// Nothing else may run in the manual deploy. The restriction removes tracked
	// files only, so a step before it could leave an untracked copy behind.
	if steps := cd.Jobs["deploy-prod"].Steps; len(steps) != 3 || !strings.HasPrefix(steps[0].Uses, "actions/checkout@") ||
		!strings.HasPrefix(steps[1].Uses, "actions/setup-go@") || steps[2].Uses != actionUse || steps[2].If != "" || steps[2].Continue != nil {
		return "the manual deploy must be exactly the checkout, the Go setup and the unconditional deploy"
	}
	// The restriction is a Go program, so each job that asks for it installs the
	// pinned toolchain before the action runs.
	for _, deploy := range []struct {
		name  string
		steps []step
	}{
		{"queue", queue.Jobs["deploy-prod"].Steps},
		{"manual", cd.Jobs["deploy-prod"].Steps},
		{"recovery", queue.Jobs["heal-prod-on-failure"].Steps},
		{"rebuild", dr.Jobs["rebuild"].Steps},
	} {
		ready, restricted := false, false
		for _, candidate := range deploy.steps {
			// Once restricted, nothing may bring back what the restriction removed.
			if restricted && (strings.HasPrefix(candidate.Uses, "actions/checkout@") ||
				strings.Contains(candidate.Run, "sparse-checkout") || len(historyReads("step.sh", candidate.Run)) > 0) {
				return "the " + deploy.name + " deploy may not restore files after it restricted the working tree"
			}
			if strings.HasPrefix(candidate.Uses, "actions/setup-go@") && candidate.If == "" && candidate.Continue == nil &&
				candidate.With["go-version-file"] == "go.mod" {
				ready = true
			}
			if candidate.Uses == actionUse || strings.TrimSpace(candidate.Run) == restrictRun {
				restricted = true
			}
			if restricted && !ready {
				return "the " + deploy.name + " deploy must install the pinned Go before the action restricts the working tree"
			}
		}
	}
	healed := calls(queue, "heal-prod-on-failure")
	if len(healed) != 1 || healed[0].With[restrictInput] != "true" {
		return "the recovery deploy must call the action once with the restriction on"
	}
	// The rebuild publishes without the action, so it restricts in a step of its
	// own: straight after the recovery gate, before anything is created.
	rebuilt := dr.Jobs["rebuild"].Steps
	at := -1
	for index, candidate := range rebuilt {
		if candidate.ID == "verify_recovery_source" {
			at = index
		}
	}
	if at < 0 || at+2 >= len(rebuilt) || strings.TrimSpace(rebuilt[at+1].Run) != restrictRun || rebuilt[at+1].If != "" ||
		rebuilt[at+1].Continue != nil || rebuilt[at+1].Uses != "" || len(rebuilt[at+1].Env) != 0 ||
		rebuilt[at+1].Shell != "" || rebuilt[at+1].Dir != "" ||
		rebuilt[at+2].Run != "./scripts/run-ksail-prod.sh cluster create" {
		return "the rebuild must restrict its working tree between the recovery gate and the cluster"
	}
	for name, parsed := range map[string]workflow{"ci": queue, "cd": cd, "dr-rebuild": dr} {
		for job, definition := range parsed.Jobs {
			for _, candidate := range definition.Steps {
				if (name != "dr-rebuild" && job == "deploy-prod") || (name == "ci" && job == "heal-prod-on-failure") {
					continue
				}
				if _, set := candidate.With[restrictInput]; set {
					return "only a deploy through the action may set the restriction: " + name + " " + job
				}
			}
		}
	}

	changes := queue.Jobs["changes"]
	if changes.Outputs["production"] != "${{ steps.production-inputs.outputs.production }}" {
		return "the changes job must export the classifier's answer"
	}
	classified := 0
	for _, candidate := range changes.Steps {
		if candidate.ID != "production-inputs" {
			continue
		}
		classified++
		if candidate.If != "github.event_name == 'merge_group'" || candidate.Continue != nil || candidate.Uses != "" {
			return "the classifier step must be a plain step that runs for every merge group"
		}
		if len(candidate.Env) != 2 ||
			candidate.Env["QUEUE_BASE_SHA"] != "${{ github.event.merge_group.base_sha }}" ||
			candidate.Env["QUEUE_HEAD_SHA"] != "${{ github.event.merge_group.head_sha }}" {
			return "the classifier step must compare exactly the commits the queue event names"
		}
		// The step is short enough to pin whole: every line is part of how it
		// stays true unless the classifier answers an explicit false.
		if strings.TrimSpace(candidate.Run) != classifierStep {
			return "the classifier step must run exactly the pinned script"
		}
	}
	if classified != 1 {
		return "the changes job must classify production inputs exactly once"
	}
	return selectionFault(queue)
}

// deploySelection is the only condition under which a queued change deploys.
const deploySelection = "github.event_name == 'merge_group' && needs.changes.outputs.k8s == 'true' && needs.changes.outputs.production != 'false'"

// requiredDeployStep finds the step that holds the merge to the selected deployment.
func requiredDeployStep(queue workflow) (step, int) {
	var found step
	count := 0
	for _, candidate := range queue.Jobs["ci-required-checks"].Steps {
		if _, reads := candidate.Env["DEPLOY_RESULT"]; reads {
			found = candidate
			count++
		}
	}
	return found, count
}

// selectionFault names the first way the deploy, the wait before it and the
// required check stop following the classifier's answer together.
func selectionFault(queue workflow) string {
	for _, job := range []string{"wait-for-production-turn", "deploy-prod"} {
		if queue.Jobs[job].If != deploySelection {
			return job + " must run for exactly the changes that deploy"
		}
	}
	required, count := requiredDeployStep(queue)
	if count != 1 || required.If != "" || required.Continue != nil || required.Uses != "" || required.Shell != "" {
		return "exactly one plain step must require the selected deployment"
	}
	needed := func(job string) []string {
		listed, _ := queue.Jobs[job].Needs.([]any)
		var names []string
		for _, name := range listed {
			text, _ := name.(string)
			names = append(names, text)
		}
		return names
	}
	gate := needed("ci-required-checks")
	var results []string
	for _, name := range needed("deploy-prod") {
		if !contains(gate, name) {
			return "the required check must need " + name + ", which the deploy waits for"
		}
		if name != "wait-for-production-turn" {
			results = append(results, "${{ needs."+name+".result }}")
		}
	}
	if len(results) == 0 || required.Env["VALIDATOR_RESULTS"] != strings.Join(results, " ") {
		return "a skipped deployment must require every validator the deployment waits for"
	}
	for name, value := range map[string]string{
		"EVENT_NAME":         "${{ github.event_name }}",
		"K8S_CHANGED":        "${{ needs.changes.outputs.k8s }}",
		"PRODUCTION_CHANGED": "${{ needs.changes.outputs.production }}",
		"DEPLOY_RESULT":      "${{ needs.deploy-prod.result }}",
		"WAIT_RESULT":        "${{ needs.wait-for-production-turn.result }}",
	} {
		if required.Env[name] != value {
			return "the required check must read " + name + " from the workflow"
		}
	}
	return ""
}

// The required check accepts a skipped deployment for exactly one kind of queued
// change, and only beside complete validation.
func TestRequiredCheckHoldsTheSelectedDeployment(t *testing.T) {
	root := repositoryRoot(t)
	var queue workflow
	if err := yaml.Unmarshal([]byte(readFile(t, root, workflowPath)), &queue); err != nil {
		t.Fatal(err)
	}
	required, count := requiredDeployStep(queue)
	if count != 1 {
		t.Fatalf("found %d steps that read the deployment's result, want 1", count)
	}
	results := []string{"success", "failure", "cancelled", "skipped"}
	tried := 0
	for _, event := range []string{"merge_group", "pull_request", "push"} {
		for _, k8s := range []string{"true", "false", ""} {
			for _, production := range []string{"true", "false", ""} {
				for _, deployed := range results {
					for _, waited := range []string{"success", "skipped"} {
						for _, validators := range []string{"success success", "success skipped", "failure success"} {
							skips := event == "merge_group" && k8s == "true" && production == "false"
							want := false
							switch {
							case skips:
								want = deployed == "skipped" && waited == "skipped" && validators == "success success"
							case event == "merge_group" && k8s == "true":
								want = deployed == "success"
							case (event == "merge_group" && k8s == "false") || (event == "pull_request" && (k8s == "true" || k8s == "false")):
								want = deployed == "skipped"
							}
							command := exec.Command("bash", "-e", "-o", "pipefail", "-c", required.Run)
							command.Env = append(os.Environ(), "EVENT_NAME="+event, "K8S_CHANGED="+k8s, "PRODUCTION_CHANGED="+production,
								"DEPLOY_RESULT="+deployed, "WAIT_RESULT="+waited, "VALIDATOR_RESULTS="+validators)
							output, err := command.CombinedOutput()
							tried++
							if (err == nil) != want {
								t.Errorf("event=%q k8s=%q production=%q deploy=%q wait=%q validators=%q: passed=%t, want %t: %s",
									event, k8s, production, deployed, waited, validators, err == nil, want, output)
							}
						}
					}
				}
			}
		}
	}
	if tried != 3*3*3*4*2*3 {
		t.Fatalf("tried %d combinations", tried)
	}
}

func TestWorkflowsRunEveryDeployFromProductionInputs(t *testing.T) {
	root := repositoryRoot(t)
	ci, manual := readFile(t, root, workflowPath), readFile(t, root, manualPath)
	rebuild, deploy := readFile(t, root, rebuildPath), readFile(t, root, actionPath)
	if fault := wiringFault(ci, manual, rebuild, deploy); fault != "" {
		t.Fatal(fault)
	}

	const (
		queueSetting = "          # scripts/production-inputs/inputs.txt cannot influence this deploy.\n          production-inputs-only: \"true\"\n"
		healSetting  = "          production-inputs-only: \"true\"\n          recovery-source-sha:"
		rebuildStep  = "        run: " + restrictRun + "\n"
	)
	replace := func(text, old, replacement string) string {
		t.Helper()
		if strings.Count(text, old) != 1 {
			t.Fatalf("the ablation needs exactly one %q", old)
		}
		return strings.Replace(text, old, replacement, 1)
	}
	for name, mutated := range map[string][4]string{
		"the queue deploy stops restricting":          {replace(ci, queueSetting, ""), manual, rebuild, deploy},
		"the queue deploy turns it off":               {replace(ci, queueSetting, strings.Replace(queueSetting, "true", "false", 1)), manual, rebuild, deploy},
		"the recovery deploy stops restricting":       {replace(ci, healSetting, "          recovery-source-sha:"), manual, rebuild, deploy},
		"the recovery deploy turns it off":            {replace(ci, healSetting, strings.Replace(healSetting, "true", "false", 1)), manual, rebuild, deploy},
		"the rebuild stops restricting":               {ci, manual, replace(rebuild, rebuildStep, "        run: \"true\"\n"), deploy},
		"the rebuild's shell ignores the restriction": {ci, manual, replace(rebuild, rebuildStep, "        shell: \"true {0}\"\n"+rebuildStep), deploy},
		"the rebuild restores the checkout": {ci, manual, replace(rebuild, "      - name: 🔓 Detach the root source from its pull secret\n",
			"      - run: git sparse-checkout disable\n\n      - name: 🔓 Detach the root source from its pull secret\n"), deploy},
		"the recovery checks out again": {replace(ci, "      - name: 🧹 Verify nothing the failed deploy applied outlived the heal\n",
			"      - uses: actions/checkout@v7\n\n      - name: 🧹 Verify nothing the failed deploy applied outlived the heal\n"), manual, rebuild, deploy},
		"the rebuild has no Go":                {ci, manual, strings.ReplaceAll(rebuild, "actions/setup-go@", "actions/setup-node@"), deploy},
		"the rebuild may skip the restriction": {ci, manual, replace(rebuild, rebuildStep, "        if: false\n"+rebuildStep), deploy},
		"the rebuild ignores its failure":      {ci, manual, replace(rebuild, rebuildStep, "        continue-on-error: true\n"+rebuildStep), deploy},
		"the restriction becomes optional": {ci, manual, rebuild,
			replace(deploy, "      run: "+restrictRun+"\n", "      run: "+restrictRun+" || true\n")},
		"the restriction is always on": {ci, manual, rebuild, replace(deploy, "      if: "+restrictGuard+"\n", "")},
		"the restriction is on by default": {ci, manual, rebuild,
			replace(deploy, "step that needs it. Needs Go on the runner.\n    required: false\n    default: \"false\"",
				"step that needs it. Needs Go on the runner.\n    required: false\n    default: \"true\"")},
		"the restriction moves after tool setup": {ci, manual, rebuild, func() string {
			var parsed yaml.Node
			if err := yaml.Unmarshal([]byte(deploy), &parsed); err != nil {
				t.Fatal(err)
			}
			steps := mappingValue(mappingValue(parsed.Content[0], "runs"), "steps")
			steps.Content[1], steps.Content[2] = steps.Content[2], steps.Content[1]
			moved, err := yaml.Marshal(&parsed)
			if err != nil {
				t.Fatal(err)
			}
			return string(moved)
		}()},
		"the manual deploy stops restricting": {ci, replace(manual, "          production-inputs-only: \"true\"\n", ""), rebuild, deploy},
		"the manual deploy turns it off":      {ci, replace(manual, "production-inputs-only: \"true\"", "production-inputs-only: \"false\""), rebuild, deploy},
		"the manual deploy runs a step before the action": {ci, replace(manual, "      - name: 🚀 Deploy to Production\n",
			"      - run: cp SECURITY.md k8s/\n\n      - name: 🚀 Deploy to Production\n"), rebuild, deploy},
		"the manual deploy has no Go": {ci, regexp.MustCompile(`uses: actions/setup-go@(\S+ # v\S+\n\s+with:\n\s+go-version-file: go\.mod\n\s+cache: false\n)`).
			ReplaceAllString(manual, "uses: actions/setup-node@$1"), rebuild, deploy},
		"the rebuild passes the publisher a setting it does not have": {ci, manual, replace(rebuild,
			"          recovery-source-sha: ${{ github.sha }}\n          ghcr-token",
			"          production-inputs-only: \"true\"\n          recovery-source-sha: ${{ github.sha }}\n          ghcr-token"), deploy},
		"the classifier starts from false": {replace(ci, "          answer=production=true\n", "          answer=production=false\n"), manual, rebuild, deploy},
		"the classifier may judge its own change": {replace(ci, " -- scripts/production-inputs internal/productioninputs go.mod go.sum .github/workflows/ci.yaml 2>/dev/null; then\n",
			" -- go.mod go.sum 2>/dev/null; then\n"), manual, rebuild, deploy},
		"the checked-out commit is not confirmed": {replace(ci, "          if [ -n \"$QUEUE_HEAD_SHA\" ] && [ \"$checked_out\" = \"$QUEUE_HEAD_SHA\" ] &&\n",
			"          if [ -n \"$QUEUE_HEAD_SHA\" ] &&\n"), manual, rebuild, deploy},
		"any output but true counts as false": {replace(ci, "            if [ \"$reported\" = production=false ]; then\n",
			"            if [ \"$reported\" != production=true ]; then\n"), manual, rebuild, deploy},
		"the base is not the queue's": {replace(ci, "          QUEUE_BASE_SHA: ${{ github.event.merge_group.base_sha }}\n",
			"          QUEUE_BASE_SHA: ${{ github.event.merge_group.head_sha }}\n"), manual, rebuild, deploy},
		"the classifier may be skipped": {replace(ci, "        id: production-inputs\n",
			"        id: production-inputs\n        continue-on-error: true\n"), manual, rebuild, deploy},
		"the classifier runs for pull requests only": {replace(ci, "        id: production-inputs\n        if: github.event_name == 'merge_group'\n",
			"        id: production-inputs\n        if: github.event_name == 'pull_request'\n"), manual, rebuild, deploy},
		"the answer is not exported": {replace(ci, "      production: ${{ steps.production-inputs.outputs.production }}\n", ""), manual, rebuild, deploy},
		"the deploy ignores the answer": {replace(ci, "    # \"false\" skips it: a missing answer deploys (#5077).\n    if: "+deploySelection+"\n",
			"    if: github.event_name == 'merge_group' && needs.changes.outputs.k8s == 'true'\n"), manual, rebuild, deploy},
		"a missing answer skips the deploy":       {strings.ReplaceAll(ci, "needs.changes.outputs.production != 'false'", "needs.changes.outputs.production == 'true'"), manual, rebuild, deploy},
		"the required check reads another answer": {replace(ci, "          PRODUCTION_CHANGED: ${{ needs.changes.outputs.production }}\n", "          PRODUCTION_CHANGED: \"false\"\n"), manual, rebuild, deploy},
		"a skipped deploy forgets a validator": {replace(ci, "            ${{ needs.validate-matcher-efficacy.result }}\n            ${{ needs.validate-talos.result }}\n            ${{ needs.validate-root-verify-merge-group.result }}\n            ${{ needs.validate-rgd-templates-merge-group.result }}\n        run:",
			"            ${{ needs.validate-talos.result }}\n            ${{ needs.validate-root-verify-merge-group.result }}\n            ${{ needs.validate-rgd-templates-merge-group.result }}\n        run:"), manual, rebuild, deploy},
		"the required check may be skipped": {replace(ci, "      - name: 🚀 Require the selected production deployment\n", "      - name: 🚀 Require the selected production deployment\n        if: false\n"), manual, rebuild, deploy},
	} {
		if wiringFault(mutated[0], mutated[1], mutated[2], mutated[3]) == "" {
			t.Errorf("%s: the wiring check did not notice", name)
		}
	}
}

func mappingValue(node *yaml.Node, key string) *yaml.Node {
	for index := 0; index+1 < len(node.Content); index += 2 {
		if node.Content[index].Value == key {
			return node.Content[index+1]
		}
	}
	return &yaml.Node{}
}

// A file in the runner's home directory, such as ~/.talos/config, is not in the repository.
var homePath = regexp.MustCompile(`~/\.[A-Za-z0-9_./-]+`)

// untraced names what one job runs, from the first step the starts function
// accepts, that the trace does not start from, and counts what it compared.
func untraced(job []step, starts func(step) bool) (missing []string, compared int) {
	program := regexp.MustCompile(`go run \./(\S+)`)
	started := false
	for _, current := range job {
		if !started && !starts(current) {
			continue
		}
		started = true
		var named []string
		if strings.HasPrefix(current.Uses, "./") {
			named = append(named, strings.TrimPrefix(current.Uses, "./"))
		}
		for _, match := range program.FindAllStringSubmatch(current.Run, -1) {
			named = append(named, match[1])
		}
		// Any other repository path in an inline command is a branch too.
		for _, match := range literalPath.FindAllStringSubmatch(homePath.ReplaceAllString(current.Run, ""), -1) {
			named = append(named, match[1])
		}
		for _, entry := range named {
			compared++
			entry = path.Clean(entry)
			// The trace starts from the whole deploy action, nested actions included.
			if !contains(deployEntrypoints, entry) && !strings.HasPrefix(entry, path.Dir(actionPath)+"/") {
				missing = append(missing, entry)
			}
		}
	}
	return missing, compared
}

// The trace starts from what every production deploy runs. A step that runs
// something else would start a branch the trace never walks. The recovery and
// rebuild jobs validate the whole checkout first, so they are read from the
// step that begins their deploy.
func TestTraceStartsFromEverythingTheDeployJobsRun(t *testing.T) {
	root := repositoryRoot(t)
	everything := func(step) bool { return true }
	for _, deploy := range []struct {
		workflow, job string
		starts        func(step) bool
		fewest        int
	}{
		{workflowPath, "deploy-prod", everything, 2},
		{workflowPath, "heal-prod-on-failure", func(current step) bool { return current.Uses == actionUse }, 2},
		{manualPath, "deploy-prod", everything, 1},
		{rebuildPath, "rebuild", func(current step) bool {
			return strings.Contains(current.Run, "scripts/verify-prod-recovery-source.sh")
		}, 10},
	} {
		var parsed workflow
		if err := yaml.Unmarshal([]byte(readFile(t, root, deploy.workflow)), &parsed); err != nil {
			t.Fatal(err)
		}
		steps := parsed.Jobs[deploy.job].Steps
		missing, compared := untraced(steps, deploy.starts)
		for _, entry := range missing {
			t.Errorf("%s %s runs %s, which the trace does not start from", deploy.workflow, deploy.job, entry)
		}
		if compared < deploy.fewest {
			t.Errorf("%s %s: compared %d local commands; the test no longer reads the deploy", deploy.workflow, deploy.job, compared)
		}
		// A command added to any of these jobs must be noticed.
		added := append(append([]step{}, steps...), step{Run: "./scripts/not-traced.sh"})
		if missing, _ := untraced(added, deploy.starts); !contains(missing, "scripts/not-traced.sh") {
			t.Errorf("%s %s: an added command went unnoticed", deploy.workflow, deploy.job)
		}
	}
}

func contains(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}

func TestTheListCoversEverythingTheDeployCanReach(t *testing.T) {
	root := repositoryRoot(t)
	list, err := productioninputs.Parse(readFile(t, root, listPath))
	if err != nil {
		t.Fatal(err)
	}
	files, err := tracked(root)
	if err != nil {
		t.Fatal(err)
	}
	if stale := staleEntries(list, files); len(stale) > 0 {
		t.Errorf("the list names paths the repository does not track: %v", stale)
	}

	traced, missing, err := uncovered(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(missing) > 0 {
		t.Errorf("the deploy can reach files the list does not hold:\n  %s", strings.Join(missing, "\n  "))
	}
	// The trace must be seeing the deploy: these are read on every run.
	for _, expected := range []string{
		actionPath,
		".github/actions/deploy-prod/publish-platform-manifests/action.yml",
		"scripts/detach-flux-root-pull-secret.sh",
		// What only the recovery and rebuild deploys run.
		"scripts/check-flux-orphaned-objects.sh",
		"scripts/restart-uncapped-talos-coredns.sh",
		"scripts/run-ksail-prod.sh",
		"scripts/tests/test-pvc-prune-safety.sh",
		"scripts/verify-merge-group-queued/main.go",
		"internal/longhornmigration/pools.go",
		// A module another module imports, and what the cluster configuration names.
		"scripts/wedding-backup-io.mjs",
		"scripts/wedding-backup-projection.mjs",
		"scripts/tests/production-authorization-rules.yaml",
		"schemas/kubescape.io/rules_v1.json",
		// A directory a configuration names by a single word.
		"talos-local/cluster/enable-dex-oidc.yaml",
		"ksail.prod.yaml",
		"go.mod",
		listPath,
	} {
		if !contains(traced, expected) {
			t.Errorf("the trace no longer reaches %s", expected)
		}
	}
	for _, file := range traced {
		if strings.HasPrefix(file, "docs/") || strings.HasSuffix(file, "_test.go") {
			t.Errorf("the trace reached %s, which a deploy does not read", file)
		}
	}
}

// The git subcommands that can read tracked content from somewhere other than
// the working tree: history, the index, another checkout or a remote.
var historyCommands = map[string]bool{
	"archive": true, "show": true, "cat-file": true, "worktree": true, "ls-tree": true,
	"restore": true, "checkout": true, "read-tree": true, "grep": true, "diff": true,
	"log": true, "stash": true, "apply": true, "bundle": true, "format-patch": true,
	"blame": true, "clone": true, "fetch": true, "pull": true, "submodule": true,
}

var (
	// git as a command word, an array that holds it ("${git[@]}"), or a
	// wrapper named for it (checkout_git).
	shellGit   = regexp.MustCompile(`(^|[^A-Za-z0-9_./-])git([[:space:]]|$)|git\[@\]|[A-Za-z0-9]_git([[:space:]]|$)`)
	goGit      = regexp.MustCompile(`"git"|\bgit\(`)
	quotedWord = regexp.MustCompile(`"([a-z][a-z-]*)"`)
	// JavaScript passes git's arguments as strings in any of its three quotes, and
	// names the program wherever it likes, so a file that mentions git at all is read
	// whole.
	scriptGit    = regexp.MustCompile(`\bgit\b`)
	scriptQuoted = regexp.MustCompile("['\"`]([a-z][a-z-]*)['\"`]")
	bareWord     = regexp.MustCompile(`[a-z][a-z-]*`)
)

// historyReads returns the history-reading git subcommands a file can run.
// It reads whole statements: a shell command continued over several lines,
// and the arguments that follow "git" in a Go call wherever they are written.
func historyReads(file, text string) []string {
	found := map[string]bool{}
	if extension := path.Ext(file); extension == ".mjs" || extension == ".js" {
		if scriptGit.MatchString(text) {
			for _, word := range scriptQuoted.FindAllStringSubmatch(text, -1) {
				if historyCommands[word[1]] {
					found[word[1]] = true
				}
			}
		}
	} else if extension == ".go" {
		for _, at := range goGit.FindAllStringIndex(text, -1) {
			window := text[at[0]:min(len(text), at[0]+400)]
			for _, word := range quotedWord.FindAllStringSubmatch(window, -1) {
				if historyCommands[word[1]] {
					found[word[1]] = true
				}
			}
		}
	} else {
		for _, line := range strings.Split(strings.ReplaceAll(text, "\\\n", " "), "\n") {
			at := shellGit.FindStringIndex(line)
			if at == nil {
				continue
			}
			for _, word := range bareWord.FindAllString(line[at[0]:], -1) {
				if historyCommands[word] {
					found[word] = true
				}
			}
		}
	}
	commands := make([]string, 0, len(found))
	for command := range found {
		commands = append(commands, command)
	}
	sort.Strings(commands)
	return commands
}

func TestHistoryReadsSeeEveryWayToCallGit(t *testing.T) {
	for name, example := range map[string]struct{ file, text, want string }{
		"a plain command":      {"a.sh", "git -C \"$root\" archive \"$sha\" | tar -x\n", "archive"},
		"a continued command":  {"a.sh", "git -C \"$root\" \\\n  show \"$sha:file\"\n", "show"},
		"an array":             {"a.sh", "\"${git[@]}\" cat-file -p \"$object\"\n", "cat-file"},
		"a wrapper":            {"a.sh", "checkout_git diff --quiet \"$@\"\n", "diff"},
		"a split Go call":      {"a.go", "exec.Command(\n\t\"git\",\n\t\"-C\", dir,\n\t\"ls-tree\", \"-r\", sha,\n)\n", "ls-tree"},
		"a Go helper":          {"a.go", "git(repository, \"restore\", \"--source\", sha)\n", "restore"},
		"two commands":         {"a.sh", "git fetch origin\ngit grep -n x \"$sha\"\n", "fetch grep"},
		"a JavaScript spawn":   {"a.mjs", "const run=args=>capture(git,['-C',workspace,...args]);\nawait run(['show',sha+':'+file]);\nawait run([\"ls-tree\",sha]);\n", "ls-tree show"},
		"JavaScript, no git":   {"a.mjs", "const mode='show';\nconsole.log('show the diff');\n", ""},
		"no history read":      {"a.sh", "git rev-parse HEAD\ngit status --porcelain\n", ""},
		"a word that is not a": {"a.sh", "echo show the diff in the log\n", ""},
	} {
		if got := strings.Join(historyReads(example.file, example.text), " "); got != example.want {
			t.Errorf("%s: found %q, want %q", name, got, example.want)
		}
	}
}

// A file read out of Git's history is still there after the working tree is
// restricted, so every script and program the deploy can reach is listed here
// with the history-reading git subcommands it runs and what each one reads.
// The entry must match exactly: a new subcommand needs a new review.
func TestReadsFromGitHistoryAreReviewed(t *testing.T) {
	reviewed := map[string]string{
		// diff compares commit path names and the listed working-tree producer
		// inputs. show reads only the controllers root Kustomization and the
		// explicitly listed authorization ledger at the validated current-main
		// base, never an unlisted file.
		"scripts/migrate-longhorn-v2/runtime_publication_check.go": "diff show",
		// cat-file -e checks that a commit and its list exist, show reads the
		// list at two commits, diff --name-only lists the files that differ.
		"scripts/production-inputs/main.go": "cat-file diff show",
		// cat-file -e checks that the base commit exists. archive unpacks the
		// base commit, of which only k8s/providers/hetzner is rendered.
		"scripts/tests/test-pvc-prune-safety.sh": "archive cat-file",
		// diff --quiet compares the working tree with its commit and reads no
		// content into the deploy. After the restriction it compares the tracked
		// files that remain.
		"scripts/verify-prod-recovery-source.sh": "diff",
		// show and ls-tree read the committed copy and mode of five named files: the
		// wedding cipher, the production bootstrap kustomization and the three recipe
		// modules. All five are listed, and each working-tree copy is read and must
		// equal the committed one.
		"scripts/wedding-backup-io.mjs": "ls-tree show",
	}
	root := repositoryRoot(t)
	traced, err := trace(root)
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]string{}
	for _, file := range traced {
		if !followed(file) {
			continue
		}
		if commands := historyReads(file, code(file, readFile(t, root, file))); len(commands) > 0 {
			found[file] = strings.Join(commands, " ")
		}
	}
	for file, commands := range found {
		if reviewed[file] != commands {
			t.Errorf("%s runs git %q but %q is reviewed: check what each reads from history and record it here", file, commands, reviewed[file])
		}
	}
	for file := range reviewed {
		if _, ok := found[file]; !ok {
			t.Errorf("%s no longer reads from Git's history; remove its entry", file)
		}
	}
}

// The deploy's own tools must parse, resolve what they source and compile in
// a working tree that holds only the list.
func TestTheRestrictedTreeIsSelfContained(t *testing.T) {
	if testing.Short() {
		t.Skip("clones the repository and compiles the deploy programs")
	}
	root := repositoryRoot(t)
	clone := filepath.Join(t.TempDir(), "clone")
	git := func(directory string, arguments ...string) string {
		t.Helper()
		command := exec.Command("git", append([]string{"-C", directory,
			"-c", "user.name=test", "-c", "user.email=test@example.invalid",
			"-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null"}, arguments...)...)
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v: %s", strings.Join(arguments, " "), err, output)
		}
		return string(output)
	}
	git(root, "clone", "--quiet", "--no-hardlinks", "--no-checkout", root, clone)
	git(clone, "checkout", "--quiet", "--detach", strings.TrimSpace(git(root, "rev-parse", "HEAD")))

	// Carry over work that is not committed yet, so the test judges this tree.
	pending := splitNUL([]byte(git(root, "ls-files", "-z", "--modified", "--others", "--exclude-standard")))
	for _, file := range pending {
		source := filepath.Join(root, filepath.FromSlash(file))
		target := filepath.Join(clone, filepath.FromSlash(file))
		text, err := os.ReadFile(source)
		if os.IsNotExist(err) {
			if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(source)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, text, info.Mode().Perm()); err != nil {
			t.Fatal(err)
		}
	}
	if len(pending) > 0 {
		git(clone, "add", "--all")
		git(clone, "commit", "--quiet", "-m", "uncommitted work")
	}

	var report bytes.Buffer
	if err := restrict(clone, &report); err != nil {
		t.Fatal(err)
	}
	t.Log(strings.TrimSpace(report.String()))

	// The recovery gate runs again when a manual deploy publishes. It must still
	// accept the restricted tree, and still refuse an edited production input.
	unchanged := func() bool {
		for _, scope := range [][]string{nil, {"--cached"}} {
			command := exec.Command("git", append([]string{"--no-replace-objects", "-C", clone, "diff", "--quiet", "--no-ext-diff"}, scope...)...)
			err := command.Run()
			var exit *exec.ExitError
			if err != nil && (!errors.As(err, &exit) || exit.ExitCode() != 1) {
				t.Fatal(err)
			}
			if err != nil {
				return false
			}
		}
		return true
	}
	if !unchanged() {
		t.Error("the recovery gate would refuse the restricted working tree")
	}
	edited := filepath.Join(clone, "ksail.prod.yaml")
	original, err := os.ReadFile(edited)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(edited, append(append([]byte{}, original...), '#'), 0o644); err != nil {
		t.Fatal(err)
	}
	if unchanged() {
		t.Error("the recovery gate would accept an edited production input")
	}
	if err := os.WriteFile(edited, original, 0o644); err != nil {
		t.Fatal(err)
	}

	remaining := splitNUL([]byte(git(clone, "ls-files", "-z")))
	var scripts, programs []string
	for _, file := range remaining {
		if _, err := os.Lstat(filepath.Join(clone, filepath.FromSlash(file))); err != nil {
			continue
		}
		switch {
		case strings.HasSuffix(file, ".sh"):
			scripts = append(scripts, file)
		case path.Base(file) == "main.go" && strings.HasPrefix(file, "scripts/"):
			programs = append(programs, "./"+path.Dir(file))
		}
	}
	sort.Strings(programs)
	if len(scripts) < 30 || len(programs) < 5 {
		t.Fatalf("found %d scripts and %d programs in the restricted tree; the test no longer sees the deploy", len(scripts), len(programs))
	}

	for _, script := range scripts {
		if output, err := exec.Command("bash", "-n", filepath.Join(clone, filepath.FromSlash(script))).CombinedOutput(); err != nil {
			t.Errorf("%s does not parse: %s", script, output)
		}
	}

	// ShellCheck follows every "source" it can resolve and reports the ones it
	// cannot, which is exactly a library the list forgot.
	shellcheck, err := exec.LookPath("shellcheck")
	switch {
	case err == nil:
		command := exec.Command(shellcheck, append([]string{"--external-sources", "--format=gcc", "--include=SC1091,SC1094"}, scripts...)...)
		command.Dir = clone
		if output, err := command.CombinedOutput(); err != nil {
			t.Errorf("a script sources a file the list does not hold:\n%s", output)
		}
	case os.Getenv("GITHUB_ACTIONS") == "true":
		t.Error("ShellCheck is required in CI to prove that sourced libraries are listed")
	default:
		t.Log("ShellCheck is not installed; sourced libraries were not checked")
	}

	build := exec.Command("go", append([]string{"build", "-o", os.DevNull}, programs...)...)
	build.Dir = clone
	build.Env = append(os.Environ(), "GOFLAGS=-mod=readonly", "GOWORK=off")
	if output, err := build.CombinedOutput(); err != nil {
		t.Errorf("the deploy programs do not compile from the production inputs alone:\n%s", output)
	}
}
