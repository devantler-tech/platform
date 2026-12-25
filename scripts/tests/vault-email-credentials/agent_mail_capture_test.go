package emailcredentials_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestAgentMailCaptureBindsReceiptToRunningContainer(t *testing.T) {
	statName := "stat"
	if runtime.GOOS == "darwin" {
		statName = "gstat"
	}
	stat, err := exec.LookPath(statName)
	if err != nil {
		t.Skip("the capture test requires GNU stat")
	}
	const (
		job    = "agent-mail-stage-123"
		pod    = job + "-abc12"
		jobUID = "12345678-0000-0000-0000-123456789abc"
		podUID = "87654321-0000-0000-0000-123456789abc"
	)
	image := "ghcr.io/devantler-tech/platform-private-mail-bootstrap@sha256:" + strings.Repeat("a", 64)
	annotation := fmt.Sprintf(`"platform.devantler.tech/agent-mail-rotation":%q`, agentMailRotation)
	stageSpec := fmt.Sprintf(`{"restartPolicy":"Never","automountServiceAccountToken":false,"containers":[{"name":"stage","image":%q}]}`, image)
	for _, tt := range []struct {
		name, change, rejectStage string
	}{
		{name: "stable source"},
		{name: "replaced pod", change: "pod", rejectStage: "source-readback"},
		{name: "replaced container", change: "container", rejectStage: "source-readback"},
		{name: "oversized receipt", change: "receipt", rejectStage: "receipt"},
		{name: "refused decryption", change: "identity", rejectStage: "receipt"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Chmod(dir, 0700); err != nil {
				t.Fatal(err)
			}
			write := func(name, contents string, mode os.FileMode) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), mode); err != nil {
					t.Fatal(err)
				}
			}
			for _, name := range []string{"capture-agent-mail-staging.sh", "agent-mail-custody-common.shlib"} {
				data, err := os.ReadFile(filepath.Join(repositoryRoot(), "scripts", name))
				if err != nil {
					t.Fatal(err)
				}
				write(name, string(data), 0600)
			}
			write("agent-rotation-approval.json", fmt.Sprintf(`{"rotation":%q}`, agentMailRotation), 0600)
			write("agent-rotation-source.json", fmt.Sprintf(`{"image":%q,"jobUid":%q,"pod":%q,"podUid":%q}`, image, jobUID, pod, podUID), 0600)
			write("jwt", "fixture-jwt", 0600)
			write("receipt-identity", "fixture-identity", 0600)
			write("job.json", fmt.Sprintf(`{
  "apiVersion":"batch/v1","kind":"Job",
  "metadata":{"name":%q,"namespace":"private-mail","uid":%q,"annotations":{%s}},
  "spec":{"parallelism":1,"completions":1,"backoffLimit":0,"activeDeadlineSeconds":300,"template":{"spec":%s}},
  "status":{"active":1}
}`, job, jobUID, annotation, stageSpec), 0600)
			write("pod.json", fmt.Sprintf(`{
  "apiVersion":"v1","kind":"Pod",
  "metadata":{"name":%q,"namespace":"private-mail","uid":%q,"annotations":{%s},
    "ownerReferences":[{"controller":true,"kind":"Job","name":%q,"uid":%q,"apiVersion":"batch/v1"}]},
  "spec":%s,
  "status":{"phase":"Running","containerStatuses":[{"name":"stage","restartCount":0,
    "state":{"running":{"startedAt":"2026-01-01T00:00:00Z"}},"imageID":%q,"containerID":%q}]}
}`, pod, podUID, annotation, job, jobUID, stageSpec, image, "containerd://"+strings.Repeat("b", 64)), 0600)
			// Substitute only filesystem type. Mode and size checks still use GNU stat.
			write("stat", `#!/bin/bash
if [[ "$1" == -f && "$2" == -c && "$3" == '%T' ]]; then
  printf 'tmpfs\n'
else
  exec "$CAPTURE_TEST_STAT" "$@"
fi
`, 0700)
			write("cosign", `#!/bin/bash
[[ "$1" == verify && "$6" == "$CAPTURE_TEST_IMAGE" ]]
`, 0700)
			write("age", `#!/bin/bash
set -eu
[[ "$CAPTURE_TEST_CHANGE" != identity && "$1" == --decrypt && "$2" == --identity ]] || exit 1
[[ "$(cat "$3")" == fixture-identity && "$(cat "$4")" == 'fixture ciphertext' ]] || exit 1
printf 'fixture receipt'
`, 0700)
			write("kubectl", `#!/bin/bash
set -eu
[[ "$1 $2 $3" == '--context=admin@prod --namespace=private-mail --request-timeout=8s' ]]
shift 3
cd "$CAPTURE_TEST_DIR"
case "$*" in
  'get job agent-mail-stage-123 -o json') cat job.json ;;
  'get pod agent-mail-stage-123-abc12 -o json')
    if [[ -f receipt-read ]]; then
      case "$CAPTURE_TEST_CHANGE" in
        pod) exec jq '.metadata.uid = "99999999-0000-0000-0000-123456789abc"' pod.json ;;
        container) exec jq '.status.containerStatuses[0].containerID = ("containerd://" + ("c" * 64))' pod.json ;;
      esac
    fi
    cat pod.json ;;
  'exec agent-mail-stage-123-abc12 -c stage -- /bin/cat /run/agent-rotation/agent-rotation-receipt.age.json')
    touch receipt-read
    if [[ "$CAPTURE_TEST_CHANGE" == receipt ]]; then
      head -c 8193 /dev/zero
    else
      printf '"Zml4dHVyZSBjaXBoZXJ0ZXh0"'
    fi ;;
  *) exit 99 ;;
esac
`, 0700)
			write("stage-agent-mail-custody.sh", `#!/bin/bash
set -eu
[[ "$1" == 'http://127.0.0.1:1' && "$(cat "$2")" == fixture-jwt ]]
[[ "$(cat "$3/agent-rotation-receipt.json")" == 'fixture receipt' ]]
touch "$CAPTURE_TEST_DIR/custody-called"
printf 'AGENT_MAIL_CUSTODY=PASS state=MATCHED\n'
`, 0600)
			cmd := exec.CommandContext(t.Context(), "bash", filepath.Join(dir, "capture-agent-mail-staging.sh"),
				"http://127.0.0.1:1", filepath.Join(dir, "jwt"), dir)
			cmd.Env = append(os.Environ(),
				"PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "GITHUB_RUN_ID=123", "DOCKER_CONFIG="+dir,
				"CAPTURE_TEST_DIR="+dir, "CAPTURE_TEST_STAT="+stat, "CAPTURE_TEST_IMAGE="+image, "CAPTURE_TEST_CHANGE="+tt.change)
			output, err := cmd.CombinedOutput()
			_, custodyErr := os.Stat(filepath.Join(dir, "custody-called"))
			if tt.rejectStage == "" {
				if err != nil || custodyErr != nil || string(output) != "AGENT_MAIL_STAGE_TRANSFER=PASS\n" {
					t.Fatalf("stable receipt transfer failed: %v, %v, %s", err, custodyErr, output)
				}
			} else if err == nil || !os.IsNotExist(custodyErr) ||
				string(output) != "AGENT_MAIL_STAGE_TRANSFER=UNVERIFIED stage="+tt.rejectStage+"\n" {
				t.Fatalf("unsafe receipt was not refused at %s: %v, %v, %s", tt.rejectStage, err, custodyErr, output)
			}
		})
	}
}
