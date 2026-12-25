package preparation_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const (
	recoveryRun      = "24680"
	recoveryRotation = "0123456789abcdef0123456789abcdef"
	recoveryUID      = "01fb10a6-17cf-467d-8b2c-aacb31e1e6b7"
	recoveryImage    = "ghcr.io/devantler-tech/platform-private-mail-bootstrap@sha256:"
)

// recoveryFixture runs the maintenance scripts against stubbed gh and kubectl.
// The stubs read their answers from files, and kubectl fails for every other read.
type recoveryFixture struct {
	workspace, responses, checkout, sha, event string
}

func newRecoveryFixture(t *testing.T) recoveryFixture {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("the maintenance scripts need a tmpfs workspace and GNU stat")
	}
	workspace, err := os.MkdirTemp("/dev/shm", "agent-mail-test.")
	if err != nil {
		t.Skipf("no writable tmpfs: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(workspace) })
	f := recoveryFixture{workspace: workspace, responses: t.TempDir(), checkout: t.TempDir()}
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", f.checkout,
			"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	f.write(t, filepath.Join(f.checkout, "source"), "one\n", 0600)
	git("add", "source")
	git("commit", "-q", "-m", "one")
	f.sha = git("rev-parse", "HEAD")
	f.event = filepath.Join(f.responses, "event.json")

	f.write(t, filepath.Join(f.responses, "gh"), `#!/bin/bash
for arg in "$@"; do
  case "$arg" in
    */git/ref/heads/main) exec cat "$FIXTURE/main.json" ;;
    */actions/runs/*) exec cat "$FIXTURE/run.json" ;;
  esac
done
exit 1
`, 0700)
	f.write(t, filepath.Join(f.responses, "kubectl"), `#!/bin/bash
echo "$*" >>"$FIXTURE/kubectl.log"
case " $* " in
  *" get sts "*) exec cat "$FIXTURE/sts.json" ;;
  *" get pvc "*) exec cat "$FIXTURE/pvc.json" ;;
  *" get pv "*) exec cat "$FIXTURE/pv.json" ;;
esac
exit 1
`, 0700)
	// main has moved on since this run started.
	f.json(t, "main.json", map[string]any{"ref": "refs/heads/main",
		"object": map[string]any{"type": "commit", "sha": strings.Repeat("b", 40)}})
	return f
}

func (f recoveryFixture) write(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func (f recoveryFixture) json(t *testing.T, name string, value any) {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	f.write(t, filepath.Join(f.responses, name), string(raw), 0600)
}

func (f recoveryFixture) run(t *testing.T, script string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), filepath.Join(root(), "scripts", script), append(args, f.workspace)...)
	cmd.Env = append(os.Environ(),
		"PATH="+f.responses+":"+os.Getenv("PATH"), "FIXTURE="+f.responses, "GH_TOKEN=fixture",
		"GITHUB_EVENT_NAME=workflow_dispatch", "GITHUB_REF=refs/heads/main", "GITHUB_REPOSITORY=devantler-tech/platform",
		"GITHUB_WORKFLOW_REF=devantler-tech/platform/.github/workflows/maintain-agent-mail-credential.yaml@refs/heads/main",
		"GITHUB_ACTOR=devantler", "GITHUB_TRIGGERING_ACTOR=devantler", "GITHUB_RUN_ATTEMPT=1",
		"RUNNER_ENVIRONMENT=github-hosted", "GITHUB_RUN_ID=13579", "GITHUB_SHA="+f.sha,
		"GITHUB_WORKSPACE="+f.checkout, "GITHUB_EVENT_PATH="+f.event)
	out, err := cmd.CombinedOutput()
	var refusal *exec.ExitError
	if err != nil && !errors.As(err, &refusal) {
		t.Fatalf("%s did not run: %v", script, err)
	}
	return strings.TrimSpace(string(out))
}

// The scripts name the check that refused. Reaching a later check proves the
// earlier ones passed.
func expectVerdict(t *testing.T, got, want string) {
	t.Helper()
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func (f recoveryFixture) dispatchRecovery(t *testing.T, source string, run map[string]any) {
	t.Helper()
	approval, err := json.Marshal(map[string]string{"phase": "stage", "run": recoveryRun, "source": source, "rotation": recoveryRotation})
	if err != nil {
		t.Fatal(err)
	}
	f.json(t, "event.json", map[string]any{"inputs": map[string]any{
		"operation": "recover", "confirm": "recover-agent-mail", "approval": string(approval)}})
	repository := map[string]any{"full_name": "devantler-tech/platform"}
	record := map[string]any{"id": json.Number(recoveryRun), "repository": repository, "head_repository": repository,
		"path": ".github/workflows/maintain-agent-mail-credential.yaml", "head_sha": source, "head_branch": "main",
		"event": "workflow_dispatch", "status": "completed", "run_attempt": 1,
		"actor": map[string]any{"login": "devantler"}, "triggering_actor": map[string]any{"login": "devantler"}}
	maps.Copy(record, run)
	f.json(t, "run.json", record)
}

func TestAgentMailRecoveryDoesNotNeedAnUnchangedMain(t *testing.T) {
	const inventory = "AGENT_MAIL_MAINTENANCE_RECOVERY=UNVERIFIED stage=inventory"
	source := strings.Repeat("a", 40)
	for _, test := range []struct {
		name string
		run  map[string]any
		want string
	}{
		{"after main moved on", nil, inventory},
		{"after someone else re-ran the interrupted run", map[string]any{"run_attempt": 2,
			"triggering_actor": map[string]any{"login": "someone"}}, inventory},
		{"while the interrupted run is active", map[string]any{"status": "in_progress"},
			"AGENT_MAIL_MAINTENANCE_RECOVERY=UNVERIFIED stage=interrupted-run"},
		{"for a run from another branch", map[string]any{"head_branch": "feature"},
			"AGENT_MAIL_MAINTENANCE_RECOVERY=UNVERIFIED stage=interrupted-run"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newRecoveryFixture(t)
			f.dispatchRecovery(t, source, test.run)
			got := f.run(t, "recover-agent-mail-maintenance.sh", "recover")
			expectVerdict(t, got, test.want)
			// The workflow tries again in the same workspace.
			again := f.run(t, "recover-agent-mail-maintenance.sh", "recover")
			expectVerdict(t, again, test.want)
		})
	}
	t.Run("but refuses a changed checkout", func(t *testing.T) {
		f := newRecoveryFixture(t)
		f.dispatchRecovery(t, source, nil)
		f.write(t, filepath.Join(f.checkout, "source"), "two\n", 0600)
		got := f.run(t, "recover-agent-mail-maintenance.sh", "recover")
		expectVerdict(t, got, "AGENT_MAIL_MAINTENANCE_RECOVERY=UNVERIFIED stage=checkout")
	})
}

// holdMail makes the stubs report mail as paused by the recorded operation.
func (f recoveryFixture) holdMail(t *testing.T, owner string, change func(template map[string]any)) {
	t.Helper()
	image := recoveryImage + strings.Repeat("c", 64)
	claimUID, pvUID := "11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"
	pv := "pvc-" + claimUID
	operation := map[string]any{"run": recoveryRun, "source": f.sha, "rotation": recoveryRotation, "phase": "stage",
		"image": image, "statefulSetUid": recoveryUID, "jobUid": "33333333-3333-3333-3333-333333333333",
		"claimUid": claimUID, "pv": pv, "pvUid": pvUID}
	raw, err := json.Marshal(operation)
	if err != nil {
		t.Fatal(err)
	}
	f.write(t, filepath.Join(f.workspace, "agent-rotation-operation.json"), string(raw), 0600)

	pod := map[string]any{
		"containers": []any{map[string]any{"name": "private-mail", "image": image}},
		"volumes":    []any{map[string]any{"name": "data-1x", "persistentVolumeClaim": map[string]any{"claimName": "email-data-encrypted-1x"}}}}
	template := map[string]any{"metadata": map[string]any{"annotations": map[string]any{"example": "before"}}, "spec": pod}
	// The digest that `pause` recorded: the spec without replicas and template annotations.
	digested, err := json.Marshal(map[string]any{"template": map[string]any{"metadata": map[string]any{}, "spec": pod}})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(append(digested, '\n'))
	operation["specDigest"] = hex.EncodeToString(sum[:])
	held, err := json.Marshal(operation)
	if err != nil {
		t.Fatal(err)
	}
	if change != nil {
		change(template)
	}
	f.json(t, "sts.json", map[string]any{
		"metadata": map[string]any{"uid": recoveryUID,
			"labels": map[string]any{"kustomize.toolkit.fluxcd.io/name": owner, "kustomize.toolkit.fluxcd.io/namespace": "flux-system"},
			"annotations": map[string]any{"kustomize.toolkit.fluxcd.io/reconcile": "disabled",
				"platform.devantler.tech/agent-mail-rotation-fence": string(held)}},
		"spec": map[string]any{"replicas": 0, "template": template}})
	f.json(t, "pvc.json", map[string]any{"metadata": map[string]any{"uid": claimUID},
		"spec": map[string]any{"volumeName": pv, "storageClassName": "email-encrypted-v2"}, "status": map[string]any{"phase": "Bound"}})
	f.json(t, "pv.json", map[string]any{"metadata": map[string]any{"uid": pvUID}, "status": map[string]any{"phase": "Bound"},
		"spec": map[string]any{"persistentVolumeReclaimPolicy": "Retain",
			"claimRef": map[string]any{"uid": claimUID, "name": "email-data-encrypted-1x", "namespace": "private-mail"},
			"csi": map[string]any{"driver": "driver.longhorn.io", "volumeHandle": pv,
				"volumeAttributes": map[string]any{"encrypted": "true", "dataEngine": "v2"}}}})
}

func TestAgentMailFenceStillOwnsPausedMail(t *testing.T) {
	for _, test := range []struct {
		name, owner, want string
		change            func(template map[string]any)
	}{
		{"after main moved on", "apps", "AGENT_MAIL_ROTATION_FENCE=OWNED", nil},
		{"when paused before its stage retired", "infrastructure-services", "AGENT_MAIL_ROTATION_FENCE=OWNED", nil},
		{"but not under another stage", "infrastructure", "AGENT_MAIL_ROTATION_FENCE=UNVERIFIED stage=serving-source", nil},
		{"after a certificate renewal", "apps", "AGENT_MAIL_ROTATION_FENCE=OWNED", func(template map[string]any) {
			template["metadata"] = map[string]any{"annotations": map[string]any{
				"example": "before", "secret.reloader.stakater.com/last-reloaded-from": "private-mail-tls"}}
		}},
		{"but not after another spec change", "apps", "AGENT_MAIL_ROTATION_FENCE=UNVERIFIED stage=ownership", func(template map[string]any) {
			template["spec"] = maps.Clone(template["spec"].(map[string]any))
			template["spec"].(map[string]any)["hostNetwork"] = true
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newRecoveryFixture(t)
			f.holdMail(t, test.owner, test.change)
			got := f.run(t, "fence-agent-mail-rotation.sh", "identify")
			expectVerdict(t, got, test.want)
		})
	}
	t.Run("and a new pause still needs the current main", func(t *testing.T) {
		f := newRecoveryFixture(t)
		f.holdMail(t, "apps", nil)
		got := f.run(t, "fence-agent-mail-rotation.sh", "pause")
		expectVerdict(t, got, "AGENT_MAIL_ROTATION_FENCE=UNVERIFIED stage=checkout")
		if _, err := os.Stat(filepath.Join(f.responses, "kubectl.log")); !os.IsNotExist(err) {
			t.Fatal("a stale pause must not reach the cluster")
		}
	})
}
