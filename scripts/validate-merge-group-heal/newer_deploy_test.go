package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func actualWorkflow(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("../../.github/workflows/ci.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// TestNewerDeployContract removes one part of the real step's protection per case.
func TestNewerDeployContract(t *testing.T) {
	t.Parallel()
	workflow := actualWorkflow(t)
	if err := validateWorkflowContract(workflow); err != nil {
		t.Fatal(err)
	}
	const id = "        id: newer-deploy\n"
	for _, tt := range []struct{ name, from, to, want string }{
		{"step is gone", id, "        id: other\n", "before any other step"},
		{"another step runs first", "      - name: 🚦 Keep a newer change", "      - run: 'true'\n      - name: 🚦 Keep a newer change", "before any other step"},
		{"step can be skipped", id, id + "        if: github.run_attempt == 1\n", "unconditionally"},
		{"step cannot fail", id, id + "        continue-on-error: true\n", "continue-on-error"},
		{"step can hold the lock for long", id + "        timeout-minutes: 5\n", id + "        timeout-minutes: 60\n", "within five minutes"},
		{"queue cannot be read", "      pull-requests: read # see whether a newer change is deployed but still queued\n", "", "pull-requests: read"},
		{"deploy job is renamed", "|| '🚀 Deploy to Prod' }}", "|| '🚀 Ship to Prod' }}", "must keep the name"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			broken := strings.Replace(workflow, tt.from, tt.to, 1)
			if broken == workflow {
				t.Fatalf("%q is not in the workflow", tt.from)
			}
			if err := validateWorkflowContract(broken); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("contract error = %v, want %q", err, tt.want)
			}
		})
	}
}

// TestActualNewerDeployStep runs the workflow's own step in every order in which a
// failed change's heal and a newer change's deploy and merge can happen.
func TestActualNewerDeployStep(t *testing.T) {
	t.Parallel()
	var parsed newerDeployWorkflow
	if err := yaml.Unmarshal([]byte(actualWorkflow(t)), &parsed); err != nil {
		t.Fatal(err)
	}
	step := parsed.Jobs["heal-prod-on-failure"].Steps[0]

	const newer = "1b04044130c056da1ef0de12e6f56516210ddec8"
	const failed = "0f04044130c056da1ef0de12e6f56516210ddec8"
	entry := func(position, number int, commit string) string {
		head := "null"
		if commit != "" {
			head = `{"oid":"` + commit + `"}`
		}
		return fmt.Sprintf(`{"position":%d,"headCommit":%s,"pullRequest":{"number":%d}}`, position, head, number)
	}
	queueOf := func(total int, entries ...string) string {
		return fmt.Sprintf(`{"data":{"repository":{"mergeQueue":{"entries":{"totalCount":%d,"nodes":[%s]}}}}}`, total, strings.Join(entries, ","))
	}
	runsOf := func(total int, runs ...string) string {
		return fmt.Sprintf(`{"total_count":%d,"workflow_runs":[%s]}`, total, strings.Join(runs, ","))
	}
	jobsOf := func(total int, jobs ...string) string {
		return fmt.Sprintf(`{"total_count":%d,"jobs":[%s]}`, total, strings.Join(jobs, ","))
	}
	job := func(name, conclusion string) string {
		return fmt.Sprintf(`{"name":%q,"conclusion":%s}`, name, conclusion)
	}
	// What GitHub lists for a deploy that waits for the lock, and for one that has a runner.
	waiting := func(status string) string {
		return fmt.Sprintf(`{"name":"🚀 Deploy to Prod","status":%q,"conclusion":null,"runner_id":0,"steps":[]}`, status)
	}
	const running = `{"name":"🚀 Deploy to Prod","status":"in_progress","conclusion":null,"runner_id":7,"steps":[{"name":"Set up job"}]}`
	const deploy, nothing, success = "🚀 Deploy to Prod", "🚀 Nothing to deploy to Prod", `"success"`
	first := queueOf(2, entry(2, 9, ""), entry(1, 8, newer))
	run := runsOf(1, `{"id":5,"head_sha":"`+newer+`"}`)
	other := job("CI - Required Checks", "null")

	for _, tt := range []struct {
		name              string
		queue, runs, jobs string
		// These answer every read of the same kind after the first, when set.
		laterQueue, laterRuns, laterJobs string
		// failures is how many reads GitHub fails before it answers.
		failures int
		reads    int
		restores bool
		says     string
	}{
		// The order this step exists for: deployed, still queued, not merged.
		{name: "newer change deployed and not merged", queue: first, runs: run, jobs: jobsOf(2, other, job(deploy, success)), reads: 3, says: "Heal not needed"},
		{name: "deploy has just ended but is still listed as running", queue: first, runs: run, jobs: jobsOf(1, running), laterJobs: jobsOf(1, job(deploy, success)), reads: 4, says: "Heal not needed"},
		{name: "deploy stays listed as running", queue: first, runs: run, jobs: jobsOf(1, running), reads: 5, says: "as running"},
		{name: "deployed in an earlier attempt of its run", queue: first, runs: run, jobs: jobsOf(2, job(deploy, success), job(deploy, `"cancelled"`)), reads: 3, says: "Heal not needed"},
		{name: "job list spans two pages", queue: first, runs: run, jobs: jobsOf(2, other) + "\n" + jobsOf(2, job(deploy, success)), reads: 3, says: "Heal not needed"},
		{name: "deployed, though another job has no name", queue: first, runs: run, jobs: jobsOf(2, `{"status":"completed","conclusion":"success"}`, job(deploy, success)), reads: 3, says: "Heal not needed"},

		// A real failure is restored at once, whatever else is queued.
		{name: "newer change already merged or left", queue: queueOf(0), reads: 1, restores: true},
		{name: "next change has no merge group yet", queue: queueOf(1, entry(1, 8, "")), reads: 1, restores: true},
		{name: "next change has no run yet", queue: first, runs: runsOf(0), reads: 2, restores: true},
		{name: "next change is still being checked", queue: first, runs: run, jobs: jobsOf(1, other), reads: 3, restores: true},
		{name: "next change waits behind this heal", queue: first, runs: run, jobs: jobsOf(1, waiting("pending")), reads: 3, restores: true},
		{name: "next change is queued behind this heal", queue: first, runs: run, jobs: jobsOf(1, waiting("queued")), reads: 3, restores: true},
		{name: "next change is listed as running without a runner", queue: first, runs: run, jobs: jobsOf(1, waiting("in_progress")), reads: 3, restores: true},
		{name: "the failed change itself is still first", queue: queueOf(1, entry(1, 7, failed)), reads: 1, restores: true},
		{name: "deploy has just failed but is still listed as running", queue: first, runs: run, jobs: jobsOf(1, running), laterJobs: jobsOf(1, job(deploy, `"failure"`)), reads: 4, restores: true},
		{name: "next change's deploy failed too", queue: first, runs: run, jobs: jobsOf(1, job(deploy, `"failure"`)), reads: 3, restores: true},
		{name: "next change's deploy was cancelled", queue: first, runs: run, jobs: jobsOf(1, job(deploy, `"cancelled"`)), reads: 3, restores: true},
		{name: "next change deploys nothing", queue: first, runs: run, jobs: jobsOf(1, job(nothing, success)), reads: 3, restores: true},
		{name: "one lost read is tried again", queue: queueOf(0), failures: 1, reads: 2, restores: true},
		{name: "incomplete queue answer is read again", queue: queueOf(2, entry(1, 8, newer)), laterQueue: queueOf(0), reads: 2, restores: true},
		{name: "incomplete runs are read again", queue: first, runs: runsOf(1), laterRuns: runsOf(0), reads: 3, restores: true},
		{name: "incomplete jobs are read again", queue: first, runs: run, jobs: jobsOf(2, other), laterJobs: jobsOf(1, job(deploy, success)), reads: 4, says: "Heal not needed"},
		{name: "missing result is read again", queue: first, runs: run, jobs: jobsOf(1, `{"name":"🚀 Deploy to Prod","status":"completed","conclusion":null}`), laterJobs: jobsOf(1, job(deploy, `"failure"`)), reads: 4, restores: true},

		// Without a complete answer nothing is restored, and the tries are bounded.
		{name: "GitHub does not answer", queue: queueOf(0), failures: 9, reads: 3, says: "could not be read"},
		{name: "queue answer is not JSON", queue: "gateway error", reads: 3, says: "incomplete"},
		{name: "queue is missing", queue: `{"data":{"repository":{"mergeQueue":null}}}`, reads: 3, says: "incomplete"},
		{name: "queue is cut short", queue: queueOf(2, entry(1, 8, newer)), reads: 3, says: "incomplete"},
		{name: "queue has no first entry", queue: queueOf(1, entry(2, 8, newer)), reads: 3, says: "incomplete"},
		{name: "first entry has a malformed commit", queue: queueOf(1, entry(1, 8, "main")), reads: 3, says: "incomplete"},
		{name: "first entry omits its commit", queue: queueOf(1, `{"position":1,"pullRequest":{"number":8}}`), reads: 3, says: "incomplete"},
		{name: "runs are cut short", queue: first, runs: runsOf(2, `{"id":5,"head_sha":"`+newer+`"}`), reads: 4, says: "incomplete"},
		{name: "runs belong to another commit", queue: first, runs: runsOf(1, `{"id":5,"head_sha":"other"}`), reads: 4, says: "incomplete"},
		{name: "jobs are cut short", queue: first, runs: run, jobs: jobsOf(2, other), reads: 5, says: "incomplete"},
		{name: "jobs are missing", queue: first, runs: run, jobs: `{"message":"Not Found"}`, reads: 5, says: "incomplete"},
		{name: "deploy ended without a result", queue: first, runs: run, jobs: jobsOf(1, `{"name":"🚀 Deploy to Prod","status":"completed","conclusion":null}`), reads: 5, says: "incomplete"},
		{name: "deploy has neither a status nor a result", queue: first, runs: run, jobs: jobsOf(1, `{"name":"🚀 Deploy to Prod"}`), reads: 5, says: "incomplete"},
		{name: "successful job has no name", queue: first, runs: run, jobs: jobsOf(1, `{"status":"completed","conclusion":"success"}`), reads: 5, says: "incomplete"},
		{name: "job has an empty name", queue: first, runs: run, jobs: jobsOf(1, job("", success)), reads: 5, says: "incomplete"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			write := func(name, content string, mode os.FileMode) {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), mode); err != nil {
					t.Fatal(err)
				}
			}
			write("queue", tt.queue, 0o600)
			write("runs", tt.runs, 0o600)
			write("jobs", tt.jobs, 0o600)
			for name, content := range map[string]string{"queue": tt.laterQueue, "runs": tt.laterRuns, "jobs": tt.laterJobs} {
				if content != "" {
					write("later-"+name, content, 0o600)
				}
			}
			write("reads", "", 0o600)
			// A failed read also prints the start of an answer, which must not be used.
			write("gh", `#!/bin/bash
set -eu
[[ "$1" == api ]]
case "$*" in
  "api graphql "*" -f owner=devantler-tech -f name=platform") answer=queue ;;
  "api repos/devantler-tech/platform/actions/workflows/ci.yaml/runs?event=merge_group&head_sha=`+newer+`&per_page=100") answer=runs ;;
  "api --paginate repos/devantler-tech/platform/actions/runs/5/jobs?filter=all&per_page=100") answer=jobs ;;
  *) echo "unexpected read: $*" >&2; exit 9 ;;
esac
echo "$answer" >>"$FIXTURE/reads"
if (( $(wc -l <"$FIXTURE/reads") <= FAILURES )); then echo '{"data":'; exit 1; fi
if [[ -e "$FIXTURE/later-$answer" ]] && (( $(grep -c "$answer" "$FIXTURE/reads") > 1 )); then answer="later-$answer"; fi
cat "$FIXTURE/$answer"
`, 0o700)
			write("timeout", "#!/bin/bash\n[[ \"$1\" == 15s ]]\nshift\nexec \"$@\"\n", 0o700)
			cmd := exec.Command("bash", "--noprofile", "--norc", "-e", "-o", "pipefail", "-c", step.Run)
			cmd.Env = append(os.Environ(),
				"PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
				"FIXTURE="+dir,
				fmt.Sprintf("FAILURES=%d", tt.failures),
				"GITHUB_REPOSITORY=devantler-tech/platform",
				"GITHUB_SHA="+failed,
				"NEWER_DEPLOY_RETRY_SECONDS=0",
			)
			log, err := cmd.CombinedOutput()
			if (err == nil) != tt.restores || !strings.Contains(string(log), tt.says) {
				t.Fatalf("restores = %t, want %t saying %q; output: %s", err == nil, tt.restores, tt.says, log)
			}
			if !tt.restores && !strings.Contains(string(log), "Production was not touched.") {
				t.Fatalf("a stopped heal must say so: %s", log)
			}
			reads, err := os.ReadFile(filepath.Join(dir, "reads"))
			if err != nil || strings.Count(string(reads), "\n") != tt.reads {
				t.Fatalf("made these reads, want %d (error %v):\n%s", tt.reads, err, reads)
			}
		})
	}
}
