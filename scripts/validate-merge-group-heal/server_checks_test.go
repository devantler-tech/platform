package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func readRepository(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("../..", path))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

const deployActionPath = ".github/actions/deploy-prod/action.yml"

// TestServerCheckContract removes one part of the protection per case.
func TestServerCheckContract(t *testing.T) {
	action := readRepository(t, deployActionPath)
	if err := validateServerChecks(action); err != nil {
		t.Fatal(err)
	}
	const secondID, thirdID = "      id: servers_still_ready\n", "      id: servers_ready_for_update\n"
	for _, tc := range []struct{ name, from, to string }{
		{"no first check", "id: servers_ready\n", "id: other\n"},
		{"no second check", secondID, "      id: other\n"},
		{"no check before the update", thirdID, "      id: other\n"},
		{"second check can be skipped", secondID, secondID + "      if: github.run_attempt == 1\n"},
		{"second check cannot fail", secondID, secondID + "      continue-on-error: true\n"},
		{"change after the second check", "    - name: 🛑 Verify ARC drain", "    - run: ./change.sh\n      shell: bash\n    - name: 🛑 Verify ARC drain"},
		{"step between last check and update", "    - name: 🔄 Update cluster", "    - run: sleep 600\n      shell: bash\n    - name: 🔄 Update cluster"},
		{"the default restores", "    default: deploy\n", "    default: restore\n"},
		{"any step reports production untouched", " || steps.servers_still_ready.outputs.stopped", " || steps.servers_still_ready.outputs.stopped || steps.reconcile.outputs.stopped"},
		{"missing Flux revision output", "  flux_revision_ready:\n", "  other:\n"},
		{"Flux readiness without revision confirmation", "    value: " + fluxRevisionReadyOutput, "    value: ${{ steps.reconcile.outcome == 'success' }}"},
		{"extra deploy output", "\nruns:\n", "\n  other:\n    value: 'true'\n\nruns:\n"},
		{"a later step always runs", "      if: ${{ !cancelled() && steps.wait_flux_revision.outcome == 'success' }}\n", "      if: always()\n"},
		{"a later step runs whatever the result is", "      if: ${{ !cancelled() && steps.wait_flux_revision.outcome == 'success' }}\n", "      if: always() || steps.wait_flux_revision.outcome == 'success'\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			broken := strings.Replace(action, tc.from, tc.to, 1)
			if broken == action {
				t.Fatalf("%q is not in the action", tc.from)
			}
			if err := validateServerChecks(broken); err == nil {
				t.Fatal("a deploy without this protection was accepted")
			}
		})
	}
}

// TestServerCheckModes lets the heal alone restore main while a server is unavailable.
func TestServerCheckModes(t *testing.T) {
	ci, cd := readRepository(t, ".github/workflows/ci.yaml"), readRepository(t, ".github/workflows/cd.yaml")
	for name, workflow := range map[string]string{"ci": ci, "cd": cd} {
		if err := validateServerCheckModes(workflow); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	const inputs = "          production-inputs-only: \"true\"\n"
	restores := strings.Replace(cd, inputs, inputs+"          server-check-mode: restore\n", 1)
	stops := strings.Replace(ci, "          server-check-mode: restore\n", "", 1)
	if restores == cd || stops == ci {
		t.Fatal("mutation changed nothing")
	}
	if validateServerCheckModes(restores) == nil {
		t.Fatal("CD may restore while a server is unavailable")
	}
	if validateServerCheckModes(stops) == nil {
		t.Fatal("the heal may leave a failed change in production")
	}
}

type server struct {
	name                          string
	control, autoscaled, cordoned bool
	ready                         string // the Ready condition's status; empty when it is missing
	deleting                      bool
}

func nodeList(servers ...server) string {
	var items []string
	for _, s := range servers {
		labels := []string{`"kubernetes.io/hostname":"` + s.name + `"`}
		if s.control {
			labels = append(labels, `"node-role.kubernetes.io/control-plane":""`)
		}
		if s.autoscaled {
			labels = append(labels, `"ksail.io/autoscaled":"true"`)
		}
		deletion, conditions := "", `{"type":"MemoryPressure","status":"False"}`
		if s.deleting {
			deletion = `,"deletionTimestamp":"2026-10-01T00:00:00Z"`
		}
		if s.ready != "" {
			conditions += `,{"type":"Ready","status":"` + s.ready + `"}`
		}
		items = append(items, fmt.Sprintf(`{"metadata":{"name":%q,"labels":{%s}%s},"spec":{"unschedulable":%t},"status":{"conditions":[%s]}}`,
			s.name, strings.Join(labels, ","), deletion, s.cordoned, conditions))
	}
	return `{"kind":"List","items":[` + strings.Join(items, ",") + `]}`
}

// permanent returns the six permanent servers and one autoscaled one, after change.
func permanent(change func([]server) []server) string {
	servers := []server{
		{name: "secret-control-1", control: true, ready: "True"},
		{name: "secret-control-2", control: true, ready: "True"},
		{name: "secret-control-3", control: true, ready: "True"},
		{name: "secret-worker-1", ready: "True"},
		{name: "secret-worker-2", ready: "True"},
		{name: "secret-worker-3", ready: "True"},
		{name: "secret-extra-1", autoscaled: true, ready: "True"},
	}
	if change != nil {
		servers = change(servers)
	}
	return nodeList(servers...)
}

func with(i int, edit func(*server)) string {
	return permanent(func(servers []server) []server { edit(&servers[i]); return servers })
}

func without(i int) string {
	return permanent(func(servers []server) []server { return slices.Delete(servers, i, i+1) })
}

var (
	allReady = permanent(nil)
	closed   = with(3, func(s *server) { s.cordoned = true })
	down     = with(4, func(s *server) { s.ready = "Unknown" })
)

const unreadable = "unreadable"

// fixture is a repository whose HEAD is the deployed commit, and a kubectl that gives
// the next of its answers on each read and then repeats the last one.
type fixture struct{ dir, output string }

func newFixture(t *testing.T, allowance string, answers ...string) fixture {
	t.Helper()
	dir := t.TempDir()
	write := func(name, content string, mode os.FileMode) {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	git := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", filepath.Join(dir, "repo"), "-c", "user.name=Fixture",
			"-c", "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Env = fixtureEnv()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	const list = "repo/docs/deploys-during-server-maintenance.md"
	write("repo/scripts/check-production-servers.sh", readRepository(t, "scripts/check-production-servers.sh"), 0o700)
	write("repo/ksail.prod.yaml", readRepository(t, "ksail.prod.yaml"), 0o600)
	write(list, "# Allowed\n\n- #1: an older repair\n", 0o600)
	git("init", "--quiet", "--initial-branch=main")
	git("add", ".")
	git("commit", "--quiet", "-m", "before")
	if allowance != "" {
		write(list, allowance, 0o600)
	}
	write("repo/change", "the deployed change\n", 0o600)
	git("add", ".")
	git("commit", "--quiet", "-m", "deployed change")
	for i, answer := range answers {
		write(fmt.Sprintf("answers/%d", i+1), answer, 0o600)
	}
	write("reads", "", 0o600)
	write("output", "", 0o600)
	write("bin/kubectl", `#!/bin/bash
set -eu
[[ "$*" == '--context admin@prod get nodes --output=json --request-timeout=30s' ]] || { echo "unexpected: $*" >&2; exit 9; }
echo read >>"$FIXTURE/reads"
n="$(($(wc -l <"$FIXTURE/reads")))"
while [[ ! -e "$FIXTURE/answers/$n" ]]; do n=$((n - 1)); done
if [[ "$(cat "$FIXTURE/answers/$n")" == unreadable ]]; then echo 'secret-control-1 refused' >&2; exit 1; fi
cat "$FIXTURE/answers/$n"
`, 0o700)
	return fixture{dir, filepath.Join(dir, "output")}
}

func fixtureEnv() []string {
	env := []string{"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1"}
	for _, value := range os.Environ() {
		if !strings.HasPrefix(value, "GIT_") && !strings.HasPrefix(value, "GITHUB_") && !strings.HasPrefix(value, "SERVER_CHECK_") {
			env = append(env, value)
		}
	}
	return env
}

// run executes one of the action's commands as the deploy would.
func (f fixture) run(command, mode, event string) (string, error) {
	cmd := exec.Command("bash", "--noprofile", "--norc", "-e", "-o", "pipefail", "-c", command)
	cmd.Dir = filepath.Join(f.dir, "repo")
	cmd.Env = append(fixtureEnv(), "PATH="+filepath.Join(f.dir, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"),
		"FIXTURE="+f.dir, "GITHUB_OUTPUT="+f.output, "GITHUB_EVENT_NAME="+event,
		"SERVER_CHECK_MODE="+mode, "SERVER_CHECK_RETRY_SECONDS=0")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (f fixture) stopped(t *testing.T) bool {
	t.Helper()
	data, err := os.ReadFile(f.output)
	if err != nil {
		t.Fatal(err)
	}
	if text := string(data); text != "" && text != "stopped=true\n" {
		t.Fatalf("unexpected output %q", text)
	}
	return len(data) > 0
}

// TestServerCheck runs the script for every state of the servers and every caller.
func TestServerCheck(t *testing.T) {
	t.Parallel()
	const allowed = "# Allowed\n\n- #1: an older repair\n- #2: this change repairs the servers\n"
	for _, tc := range []struct {
		name, answer         string
		allowance            string
		event                string // merge_group when empty
		deploy, restore      bool   // whether each passes before production
		updates, restoresAll bool   // whether each passes before the cluster update
	}{
		{name: "all ready", answer: allReady, deploy: true, restore: true, updates: true, restoresAll: true},
		{name: "autoscaled server is down", answer: with(6, func(s *server) { s.ready = "False" }), deploy: true, restore: true, updates: true, restoresAll: true},
		{name: "autoscaled server is closed", answer: with(6, func(s *server) { s.cordoned = true }), deploy: true, restore: true, updates: true, restoresAll: true},
		{name: "autoscaled server without its label", answer: with(6, func(s *server) { s.name, s.autoscaled, s.cordoned = "autoscale-secret-1", false, true }), deploy: true, restore: true, updates: true, restoresAll: true},
		{name: "autoscaled server without its label hides no lost worker", answer: permanent(func(s []server) []server {
			s[6].name, s[6].autoscaled = "autoscale-secret-1", false
			return slices.Delete(s, 5, 6)
		}), restore: true},
		{name: "no autoscaled server", answer: without(6), deploy: true, restore: true, updates: true, restoresAll: true},

		{name: "worker is closed", answer: closed, restore: true},
		{name: "worker is down", answer: down, restore: true},
		{name: "worker reports not ready", answer: with(4, func(s *server) { s.ready = "False" }), restore: true},
		{name: "worker reports nothing", answer: with(4, func(s *server) { s.ready = "" }), restore: true},
		{name: "worker is being removed", answer: with(4, func(s *server) { s.deleting = true }), restore: true},
		{name: "worker is missing", answer: without(5), restore: true},
		{name: "control plane is closed", answer: with(0, func(s *server) { s.cordoned = true }), restore: true},
		{name: "control plane is down", answer: with(0, func(s *server) { s.ready = "Unknown" }), restore: true},
		{name: "control plane is missing", answer: without(0), restore: true},
		{name: "extra permanent worker is closed", answer: permanent(func(s []server) []server {
			return append(s, server{name: "secret-worker-4", ready: "True", cordoned: true})
		}), restore: true},

		{name: "cannot be read", answer: unreadable},
		{name: "empty answer", answer: ""},
		{name: "not JSON", answer: "gateway error"},
		{name: "no servers", answer: nodeList()},
		{name: "two answers", answer: allReady + "\n" + allReady},

		{name: "change that repairs the servers", answer: closed, allowance: allowed, deploy: true, restore: true, updates: true},
		{name: "repair, but cannot be read", answer: unreadable, allowance: allowed},
		{name: "repair started by hand", answer: closed, allowance: allowed, event: "workflow_dispatch", restore: true},
		{name: "line without a reason", answer: closed, allowance: "# Allowed\n\n- #1: an older repair\n- #2:\n", restore: true},
		{name: "line without an issue", answer: closed, allowance: "# Allowed\n\n- #1: an older repair\n- because\n", restore: true},
		{name: "older line is corrected", answer: closed, allowance: "# Allowed\n\n- #1: an older, corrected repair\n", restore: true},
		{name: "older line is corrected next to a new one", answer: closed, allowance: "# Allowed\n\n- #1: an older, corrected repair\n- #2: this change repairs the servers\n", deploy: true, restore: true, updates: true},
		{name: "older line is removed", answer: closed, allowance: "# Allowed\n", restore: true},
	} {
		for _, caller := range []struct {
			mode, command string
			passes        bool
		}{
			{"deploy", serverCheckBefore, tc.deploy},
			{"restore", serverCheckBefore, tc.restore},
			{"deploy", serverCheckUpdate, tc.updates},
			{"restore", serverCheckUpdate, tc.restoresAll},
		} {
			before := caller.command == serverCheckBefore
			t.Run(fmt.Sprintf("%s/%s/before production %t", tc.name, caller.mode, before), func(t *testing.T) {
				t.Parallel()
				event := tc.event
				if event == "" {
					event = "merge_group"
				}
				f := newFixture(t, tc.allowance, tc.answer)
				log, err := f.run(caller.command, caller.mode, event)
				if (err == nil) != caller.passes {
					t.Fatalf("passes = %t, want %t: %s", err == nil, caller.passes, log)
				}
				if got, want := f.stopped(t), !caller.passes && before; got != want {
					t.Fatalf("reports production untouched = %t, want %t: %s", got, want, log)
				}
				if strings.Contains(log, "secret-") {
					t.Fatalf("the public log names a server: %s", log)
				}
				untouched := "Production was not touched."
				if caller.mode == "restore" {
					untouched = "the failed change can still be live"
				}
				if !caller.passes && (!strings.Contains(log, "::error title=") || strings.Contains(log, untouched) != before) {
					t.Fatalf("a stop must say what was changed: %s", log)
				}
			})
		}
	}
}

// TestServerCheckInputs refuses a mistyped caller and a missing declaration.
func TestServerCheckInputs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ command, mode string }{
		{serverCheckBefore, ""}, {serverCheckBefore, "skip"},
		{"./scripts/check-production-servers.sh", "deploy"},
		{"./scripts/check-production-servers.sh later", "restore"},
		{"printf 'workers: 3\\n' >ksail.prod.yaml; " + serverCheckBefore, "deploy"},
		{"printf 'controlPlanes: 0\\nworkers: 3\\n' >ksail.prod.yaml; " + serverCheckBefore, "deploy"},
	} {
		if log, err := newFixture(t, "", allReady).run(tc.command, tc.mode, "merge_group"); err == nil {
			t.Errorf("%q in mode %q passed: %s", tc.command, tc.mode, log)
		}
	}
}

// TestServerStateDuringDeploy runs the action's own server checks in the action's own
// order. Every other step only leaves its name, so the test sees how far a run came
// when a server closes, fails or comes back between two checks.
func TestServerStateDuringDeploy(t *testing.T) {
	t.Parallel()
	var action deployAction
	if err := yaml.Unmarshal([]byte(readRepository(t, deployActionPath)), &action); err != nil {
		t.Fatal(err)
	}
	const published, updated = "publish_platform_manifest", "cluster_update"
	bad := []string{closed, closed, closed}
	for _, tc := range []struct {
		name, mode string
		answers    []string
		reached    []string
		failed     bool
		untouched  bool
	}{
		{"all stay ready", "deploy", []string{allReady}, []string{published, updated}, false, false},
		{"closed when the lock is free", "deploy", bad, nil, true, true},
		{"closes after the first check", "deploy", append([]string{allReady}, bad...), nil, true, true},
		{"becomes unreadable after the first check", "deploy", []string{allReady, unreadable}, nil, true, true},
		{"fails while Flux applies", "deploy", []string{allReady, allReady, down}, []string{published}, true, false},
		{"short interruption", "deploy", []string{down, unreadable, allReady}, []string{published, updated}, false, false},
		{"heal with every server", "restore", []string{allReady}, []string{published, updated}, false, false},
		{"heal while a server is closed", "restore", bad, []string{published}, true, false},
		{"heal when a server closes on the way", "restore", append([]string{allReady}, bad...), []string{published}, true, false},
		{"heal and the server comes back", "restore", append(slices.Clone(bad), closed, closed, closed, allReady), []string{published, updated}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, "", tc.answers...)
			var reached []string
			failed := false
			for _, step := range action.Runs.Steps {
				if strings.Contains(step.Run, "check-production-servers.sh") {
					if _, err := f.run(step.Run, tc.mode, "merge_group"); err != nil {
						failed = true
						break // validateServerChecks proves that no later step can change production.
					}
				} else if step.ID == published || step.ID == updated {
					reached = append(reached, step.ID)
				}
			}
			if !slices.Equal(reached, tc.reached) || failed != tc.failed || f.stopped(t) != tc.untouched {
				t.Fatalf("reached %v, failed %t, untouched %t; want %v, %t, %t", reached, failed, f.stopped(t), tc.reached, tc.failed, tc.untouched)
			}
		})
	}
}

// TestServerCheckReorderedLines refuses a change that only moves old lines.
func TestServerCheckReorderedLines(t *testing.T) {
	t.Parallel()
	const list = "docs/deploys-during-server-maintenance.md"
	const commit = "git -c user.name=Fixture -c user.email=fixture@example.invalid -c commit.gpgsign=false commit --quiet -am moved && "
	f := newFixture(t, "- #1: first\n- #2: second\n- #3: third\n", closed)
	log, err := f.run("printf '%s\\n' '- #3: third' '- #1: first' '- #2: second' >"+list+" && "+commit+serverCheckBefore, "deploy", "merge_group")
	if err == nil || !strings.Contains(log, "Deploy stopped") {
		t.Fatalf("moved lines let a change pass: %s", log)
	}
}

// TestServerCheckMessage says how many servers are the problem and what to do about one that is lost.
func TestServerCheckMessage(t *testing.T) {
	t.Parallel()
	extra := permanent(func(s []server) []server {
		return append(s, server{name: "secret-worker-4", ready: "True", cordoned: true})
	})
	for _, tc := range []struct{ name, answer, mode, command, says string }{
		{"extra closed server", extra, "deploy", serverCheckBefore, "3 of 3 permanent workers. Not ready or closed: 1."},
		{"lost server", without(5), "deploy", serverCheckBefore, "2 of 3 permanent workers. Not ready or closed: 0. Production was not touched. Finish the maintenance, then queue the change again. If a server does not come back, follow Scenario 1 in docs/dr/runbook.md."},
		{"heal cannot read", unreadable, "restore", serverCheckBefore, "Check that the Kubernetes API answers, then dispatch CD on main."},
		{"heal before the cluster update", closed, "restore", serverCheckUpdate, "Finish the maintenance, then dispatch CD on main."},
	} {
		if log, err := newFixture(t, "", tc.answer).run(tc.command, tc.mode, "merge_group"); err == nil || !strings.Contains(log, tc.says) {
			t.Errorf("%s: want a stop saying %q, got %s", tc.name, tc.says, log)
		}
	}
	if !strings.Contains(readRepository(t, "docs/dr/runbook.md"), "## Scenario 1 — Single node loss") {
		t.Error("the message names a scenario that the runbook no longer has")
	}
}

// TestServerCheckFilter keeps a pull request that only adds its line from merging
// without the deploy that the line is for.
func TestServerCheckFilter(t *testing.T) {
	workflow := readRepository(t, ".github/workflows/ci.yaml")
	if err := validateServerCheckFilter(workflow); err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		"              - 'docs/deploys-during-server-maintenance.md'\n",
		"              - 'scripts/check-production-servers.sh'\n",
	} {
		broken := strings.Replace(workflow, line, "", 1)
		if broken == workflow {
			t.Fatalf("%q is not in the workflow", line)
		}
		if validateServerCheckFilter(broken) == nil {
			t.Errorf("a change without the filter entry %q was accepted", line)
		}
	}
}
