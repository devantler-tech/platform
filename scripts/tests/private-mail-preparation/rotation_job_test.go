package preparation_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestAgentMailMaintenanceIncludesCustodyHelpers(t *testing.T) {
	scripts := filepath.Join(root(), "scripts")
	helper := filepath.Join(scripts, "agent-mail-custody-common.shlib")
	if info, err := os.Lstat(helper); err != nil || !info.Mode().IsRegular() {
		t.Fatal("the maintenance workflow requires the shared custody library")
	}
	for _, name := range []string{
		"capture-agent-mail-staging.sh",
		"stage-agent-mail-custody.sh",
		"read-agent-mail-retirement.sh",
		"promote-agent-mail-custody.sh",
		"seal-agent-mail-handoff.sh",
	} {
		info, err := os.Lstat(filepath.Join(scripts, name))
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
			t.Errorf("the protected rotation requires an executable %s", name)
		}
	}
}

func TestAgentMailRotationJobUsesFencedProductionStore(t *testing.T) {
	objects := render(t, productionInfrastructure)
	sts := object(t, objects, "StatefulSet", "private-mail")
	mapping(t, sts["metadata"])["uid"] = "01fb10a6-17cf-467d-8b2c-aacb31e1e6b7"
	spec := mapping(t, mapping(t, mapping(t, sts["spec"])["template"])["spec"])
	configure := mapping(t, sequence(t, spec["initContainers"])[0])
	image := stringField(t, configure, "image")
	renderJob := func(t *testing.T, phase string) ([]byte, error) {
		t.Helper()
		payload, err := json.Marshal(sts)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), filepath.Join(root(), "scripts/render-agent-mail-rotation-job.sh"),
			phase, "24680", "0123456789abcdef0123456789abcdef", image, "email-data-encrypted-1x")
		cmd.Stdin = bytes.NewReader(payload)
		return cmd.Output()
	}
	const driftWriter = "drift-exercise-writer"
	volumes := sequence(t, spec["volumes"])
	if slices.ContainsFunc(volumes, func(value any) bool { return mapping(t, value)["name"] == driftWriter }) {
		t.Run("refuse rotation while the drift writer is mounted", func(t *testing.T) {
			for _, phase := range []string{"stage", "retire"} {
				output, err := renderJob(t, phase)
				var refusal *exec.ExitError
				if len(output) != 0 || !errors.As(err, &refusal) || refusal.ExitCode() != 2 ||
					!bytes.Contains(refusal.Stderr, []byte("AGENT_MAIL_ROTATION_JOB=UNVERIFIED")) {
					t.Fatalf("%s must refuse the armed drift writer: %v", phase, err)
				}
			}
		})
		// Exercise the normal rotation contract on the same fixture after removing
		// only the temporary writer, as the protected cleanup does.
		without := func(entries []any, name string) []any {
			return slices.DeleteFunc(entries, func(value any) bool { return mapping(t, value)["name"] == name })
		}
		spec["volumes"] = without(volumes, driftWriter)
		configure["env"] = without(sequence(t, configure["env"]), "PLATFORM_MAIL_DRIFT_WRITER_UNTIL")
		configure["volumeMounts"] = without(sequence(t, configure["volumeMounts"]), driftWriter)
		for _, value := range sequence(t, spec["containers"]) {
			container := mapping(t, value)
			if mounts, ok := container["volumeMounts"].([]any); ok {
				container["volumeMounts"] = without(mounts, driftWriter)
			}
		}
	}
	policy := mapping(t, object(t, objects, "CiliumNetworkPolicy", "agent-mail-rotation-isolated")["spec"])
	selector := mapping(t, mapping(t, policy["endpointSelector"])["matchLabels"])
	for _, phase := range []string{"stage", "retire"} {
		t.Run(phase, func(t *testing.T) {
			output, err := renderJob(t, phase)
			if err != nil {
				t.Fatal(err)
			}
			var job map[string]any
			if err := json.Unmarshal(output, &job); err != nil {
				t.Fatal(err)
			}
			jobSpec := mapping(t, job["spec"])
			template := mapping(t, jobSpec["template"])
			pod := mapping(t, template["spec"])
			labels := mapping(t, mapping(t, template["metadata"])["labels"])
			containers := sequence(t, pod["containers"])
			container := mapping(t, containers[0])
			if !reflect.DeepEqual(labels, selector) || len(labels) != 1 || pod["automountServiceAccountToken"] != false ||
				len(containers) != 1 || container["image"] != image || container["name"] != phase || container["ports"] != nil {
				t.Fatal("temporary jobs must remain outside the serving service and carry only the pinned worker")
			}
			claimCount := 0
			for _, value := range sequence(t, pod["volumes"]) {
				volume := mapping(t, value)
				if volume["name"] == "private-inputs" {
					for _, source := range sequence(t, mapping(t, volume["projected"])["sources"]) {
						input := mapping(t, source)
						if len(input) != 1 || input["secret"] == nil {
							t.Fatal("only secret projections may reach the rotation worker")
						}
					}
				}
				if claim, ok := volume["persistentVolumeClaim"]; ok {
					claimCount++
					if mapping(t, claim)["claimName"] != "email-data-encrypted-1x" {
						t.Fatal("the worker must mount the fenced production claim")
					}
				}
			}
			if claimCount != 1 || jobSpec["backoffLimit"] != float64(0) || jobSpec["activeDeadlineSeconds"] != float64(420) {
				t.Fatal("the worker must use one claim and a bounded non-retrying Job")
			}
			if phase == "stage" {
				worker, ok := sequence(t, container["args"])[0].(string)
				if !ok {
					t.Fatal("expected the staging worker command")
				}
				checkFailedBootstrapDoesNotPublishReceipt(t, worker)
				checkStagedWorkerStopsWhenItsJobIsDeleted(t, worker)
			}
		})
	}
	t.Run("refuse a stale or ambiguous runtime", func(t *testing.T) {
		arguments := sequence(t, configure["args"])
		defer func() { configure["args"] = arguments }()
		current := slices.Index(arguments, any("--runtime-version=1.3.2"))
		if current < 0 {
			t.Fatal("the serving fixture must select the current runtime")
		}
		stale := slices.Clone(arguments)
		stale[current] = "--runtime-version=1.2.1"
		conflicting := append(slices.Clone(arguments), "-runtime-version", "1.2.1")
		for _, args := range [][]any{stale, conflicting} {
			configure["args"] = args
			output, err := renderJob(t, "stage")
			var refusal *exec.ExitError
			if len(output) != 0 || !errors.As(err, &refusal) || refusal.ExitCode() != 2 {
				t.Fatal("the renderer must refuse a stale or ambiguous runtime")
			}
		}
	})
	t.Run("admit only the reviewed calendar proof and leave it off the worker", func(t *testing.T) {
		var projected map[string]any
		for _, value := range sequence(t, spec["volumes"]) {
			volume := mapping(t, value)
			if volume["name"] == "private-inputs" {
				projected = mapping(t, volume["projected"])
				break
			}
		}
		if projected == nil {
			t.Fatal("the serving fixture must project its private inputs")
		}
		var sources []any
		for _, value := range sequence(t, projected["sources"]) {
			if mapping(t, value)["secret"] != nil {
				sources = append(sources, value)
			}
		}
		const proofName = "private-mail-portal-booking-proof-ab123cd456"
		proof := map[string]any{
			"name": proofName,
			"items": []any{map[string]any{
				"key": "portal-booking-proof-start", "path": "portal-booking-proof-start",
			}},
		}
		projected["sources"] = append(sources, map[string]any{"configMap": proof})
		output, err := renderJob(t, "stage")
		if err != nil || len(output) == 0 || bytes.Contains(output, []byte(proofName)) {
			t.Fatal("the job must render without mounting the serving calendar proof")
		}
		proof["name"] = "unreviewed-configuration"
		output, err = renderJob(t, "stage")
		if err == nil || len(output) != 0 {
			t.Fatal("the renderer admitted an unreviewed ConfigMap")
		}
	})
}

// A Job whose process ignores the stop signal outlives the time cleanup waits for it.
func checkStagedWorkerStopsWhenItsJobIsDeleted(t *testing.T, worker string) {
	t.Helper()
	dir := t.TempDir()
	binary := filepath.Join(dir, "bootstrap")
	fake := `#!/bin/bash
set -eu
for arg in "$@"; do
  case "$arg" in
    --agent-rotation-staging-dir=*) scratch=${arg#*=} ;;
  esac
done
printf '%s\n' fixture >"$scratch/agent-rotation-receipt.age.json"
printf '%s\n' AGENT_MAIL_ENROLLMENT=STAGED
`
	if err := os.WriteFile(binary, []byte(fake), 0700); err != nil {
		t.Fatal(err)
	}
	rotationDir := filepath.Join(dir, "agent-rotation")
	worker = strings.NewReplacer(
		"/usr/local/bin/private-mail-bootstrap", `"$FIXTURE_BOOTSTRAP"`,
		"/run/agent-rotation", `"$FIXTURE_ROTATION"`,
	).Replace(worker)
	cmd := exec.CommandContext(t.Context(), "bash", "-euo", "pipefail", "-c", worker, "agent-mail-rotation", "stage")
	cmd.Env = append(os.Environ(), "FIXTURE_BOOTSTRAP="+binary, "FIXTURE_ROTATION="+rotationDir)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	receipt := filepath.Join(rotationDir, "agent-rotation-receipt.age.json")
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if _, err := os.Stat(receipt); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the worker never published its receipt")
		}
	}
	time.Sleep(500 * time.Millisecond)
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("a stopped worker must end cleanly: %v", err)
		}
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("the worker ignored the stop signal")
	}
}

func checkFailedBootstrapDoesNotPublishReceipt(t *testing.T, worker string) {
	t.Helper()
	dir := t.TempDir()
	binary := filepath.Join(dir, "bootstrap")
	// The receipt can exist before Stalwart's shutdown completes. A later
	// bootstrap failure must leave the collector's public path empty.
	fake := `#!/bin/bash
set -eu
for arg in "$@"; do
  case "$arg" in
    --agent-rotation-staging-dir=*) scratch=${arg#*=} ;;
  esac
done
printf '%s\n' fixture >"$scratch/agent-rotation-receipt.age.json"
exit 2
`
	if err := os.WriteFile(binary, []byte(fake), 0700); err != nil {
		t.Fatal(err)
	}
	rotationDir := filepath.Join(dir, "agent-rotation")
	worker = strings.NewReplacer(
		"/usr/local/bin/private-mail-bootstrap", `"$FIXTURE_BOOTSTRAP"`,
		"/run/agent-rotation", `"$FIXTURE_ROTATION"`,
	).Replace(worker)
	cmd := exec.CommandContext(t.Context(), "bash", "-euo", "pipefail", "-c", worker, "agent-mail-rotation", "stage")
	cmd.Env = append(os.Environ(), "FIXTURE_BOOTSTRAP="+binary, "FIXTURE_ROTATION="+rotationDir)
	if err := cmd.Run(); err == nil {
		t.Fatal("a bootstrap failure must fail the staging Job")
	}
	staged, err := filepath.Glob(rotationDir + "-staging.*/agent-rotation-receipt.age.json")
	if err != nil || len(staged) != 1 {
		t.Fatal("the failing bootstrap must have written its fixture receipt")
	}
	if _, err := os.Stat(filepath.Join(rotationDir, "agent-rotation-receipt.age.json")); !os.IsNotExist(err) {
		t.Fatal("an unverified receipt reached the collector path")
	}
}
