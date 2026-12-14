package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestRecoveryWorkflowExcludesClusterCredentials exercises the actual shell handoff.
func TestRecoveryWorkflowExcludesClusterCredentials(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("the workflow requires a non-root caller")
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "verify-openbao-backup-recovery.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct{ Steps []struct{ Run string } }
	}
	if yaml.Unmarshal(raw, &workflow) != nil || len(workflow.Jobs["verify"].Steps) != 5 {
		t.Fatal("cannot read guarded recovery workflow")
	}
	body := workflow.Jobs["verify"].Steps[4].Run
	for _, tc := range []string{"matching", "unseal-copy-stage", "private-unseal-copy-stage", "unseal-copy-format", "collection-refused", "collection-stage", "recovery-inputs-stage", "private-collection-stage", "missing-inventory", "malformed-inventory", "duplicate-inventory", "oversize-inventory", "private-result", "restore-stage", "restore-runtime-stage", "private-restore-stage", "changed-main", "missing-cluster-config"} {
		t.Run(tc, func(t *testing.T) {
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			bin := filepath.Join(dir, "bin")
			runner := filepath.Join(dir, "runner")
			for _, p := range []string{bin, filepath.Join(dir, "scripts"), filepath.Join(runner, "openbao-recovery-tools")} {
				if os.MkdirAll(p, 0700) != nil {
					t.Fatal("cannot prepare private fixture")
				}
			}
			files := map[string]string{
				"bin/git": `#!/bin/bash
set -eu
[[ $1 == ls-remote ]] || exit 91
if [[ $FIXTURE_CASE == changed-main ]]; then printf '%040d\trefs/heads/main\n' 2; else printf '%s\trefs/heads/main\n' "$GITHUB_SHA"; fi
`,
				"bin/findmnt": "#!/bin/sh\nprintf '%s\\n' tmpfs\n",
				"bin/mktemp": `#!/bin/bash
set -eu
[[ $1 == -d && $2 == /dev/shm/openbao-recovery.XXXXXXXX ]] || exit 91
exec /usr/bin/mktemp -d "$FIXTURE_DIR/proof.XXXXXXXX"
`,
				"bin/kubectl": `#!/bin/bash
set -eu
[[ $* == *port-forward* ]] || exit 91
exec /bin/sleep 30
`,
				"bin/curl":   "#!/bin/sh\nexit 0\n",
				"bin/docker": "#!/bin/sh\n[ \"$1\" = pull ] || exit 91\n",
				"scripts/use-prod-stable-api-endpoint.sh": "#!/bin/sh\nexit 0\n",
				"runner/openbao-recovery-tools/verifier": `#!/bin/bash
set -eu
if [[ $1 == image ]]; then printf '%s\n' '` + serverImage + `'; exit 0; fi
[[ $1 == collect-email ]] || exit 91
printf '%s' "$OPENBAO_RECOVERY_DIR" > "$FIXTURE_DIR/proof-path"
# The opened copy is already in the handoff, and its credentials are gone.
[[ -s $OPENBAO_RECOVERY_DIR/root-token && -s $OPENBAO_RECOVERY_DIR/unseal-key ]] || exit 91
[[ -z ${OPENBAO_RECOVERY_AGE_KEY:-} && -z ${RECOVERY_R2_ACCESS_KEY_ID:-} && -z ${RECOVERY_R2_SECRET_ACCESS_KEY:-} ]] || exit 91
for name in expected.json snapshot.snap; do printf '%s' synthetic > "$OPENBAO_RECOVERY_DIR/$name"; done
if [[ $FIXTURE_CASE == collection-refused ]]; then printf '%s\n' PRIVATE_SYNTHETIC_PAYLOAD; exit 91; fi
if [[ $FIXTURE_CASE == collection-stage ]]; then printf '%s\n' 'OPENBAO_BACKUP_INPUTS=UNVERIFIED stage=snapshot-download' >&2; exit 91; fi
if [[ $FIXTURE_CASE == recovery-inputs-stage ]]; then printf '%s\n' 'OPENBAO_BACKUP_INPUTS=UNVERIFIED stage=recovery-inputs' >&2; exit 91; fi
if [[ $FIXTURE_CASE == private-collection-stage ]]; then printf '%s\n' 'OPENBAO_BACKUP_INPUTS=UNVERIFIED stage=PRIVATE_SYNTHETIC_PAYLOAD' >&2; exit 91; fi
inventory='OPENBAO_SNAPSHOT_INVENTORY=PASS count=14 oldest=2026-01-01T00:00:00Z'
case "$FIXTURE_CASE" in
  missing-inventory) ;;
  malformed-inventory) printf '%s PRIVATE_SYNTHETIC_PAYLOAD\n' "$inventory" >&2 ;;
  duplicate-inventory) printf '%s\n%s\n' "$inventory" "$inventory" >&2 ;;
  oversize-inventory) printf '%s\n' "${inventory/count=14/count=257}" >&2 ;;
  *) printf '%s\n' "$inventory" >&2 ;;
esac
printf '%s\n' OPENBAO_BACKUP_INPUTS=PASS
`,
				"scripts/open-openbao-unseal-copy.sh": `#!/bin/bash
set -eu
[[ $# == 2 && -d $1 && $2 =~ ^[0-9]{8}-[0-9]{6}$ && ! -e $1/root-token && ! -e $1/unseal-key ]] || exit 91
[[ $OPENBAO_RECOVERY_AGE_KEY == SYNTHETIC_RECOVERY_KEY && $RECOVERY_R2_ACCESS_KEY_ID == SYNTHETIC_BUCKET_ID && $RECOVERY_R2_SECRET_ACCESS_KEY == SYNTHETIC_BUCKET_SECRET ]] || exit 91
printf '%s' "$1" > "$FIXTURE_DIR/proof-path"
if [[ $FIXTURE_CASE == unseal-copy-stage ]]; then printf '%s\n' 'OPENBAO_UNSEAL_COPY=UNVERIFIED stage=select' >&2; exit 2; fi
if [[ $FIXTURE_CASE == private-unseal-copy-stage ]]; then printf '%s\n' 'OPENBAO_UNSEAL_COPY=UNVERIFIED stage=PRIVATE_SYNTHETIC_PAYLOAD' >&2; exit 2; fi
printf '%s' synthetic > "$1/root-token"
printf '%s' synthetic > "$1/unseal-key"
if [[ $FIXTURE_CASE == unseal-copy-format ]]; then printf '%s\n' PRIVATE_SYNTHETIC_PAYLOAD; exit 0; fi
printf '%s\n' 'OPENBAO_UNSEAL_COPY=OPENED object=openbao-unseal/20260101-000000.age'
`,
				"scripts/run-openbao-backup-sandbox.sh": `#!/bin/bash
set -eu
printf '%s' reached > "$FIXTURE_DIR/sandbox-started"
[[ $1 == verify-email ]] || exit 91
if [[ -e $2/kubeconfig ]]; then printf '%s' exposed > "$FIXTURE_DIR/kubeconfig-exposed"; printf '%s\n' PRIVATE_SYNTHETIC_CLUSTER_CREDENTIAL >&2; exit 91; fi
for name in root-token unseal-key expected.json snapshot.snap; do [[ -s $2/$name ]] || exit 91; done
if [[ $FIXTURE_CASE == restore-stage ]]; then printf '%s\n' 'OPENBAO_BACKUP_RESTORE=FAIL stage=unseal' >&2; exit 91; fi
if [[ $FIXTURE_CASE == restore-runtime-stage ]]; then printf '%s\n' 'OPENBAO_BACKUP_RESTORE=FAIL stage=runtime' >&2; exit 91; fi
if [[ $FIXTURE_CASE == private-restore-stage ]]; then printf '%s\n' 'OPENBAO_BACKUP_RESTORE=FAIL stage=PRIVATE_SYNTHETIC_PAYLOAD' >&2; exit 91; fi
if [[ $FIXTURE_CASE == private-result ]]; then printf '%s\n' PRIVATE_SYNTHETIC_PAYLOAD; else printf '%s\n' 'OPENBAO_BACKUP_RESTORE=PASS records=3 version=2.7.3'; fi
`,
			}
			for name, text := range files {
				if os.WriteFile(filepath.Join(dir, name), []byte(text), 0700) != nil {
					t.Fatal("cannot write private fixture tool")
				}
			}
			command := exec.Command("bash", "-c", body)
			command.Dir = dir
			command.Env = []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "RUNNER_TEMP=" + runner, "GITHUB_SHA=" + strings.Repeat("1", 40), "KUBE_CONFIG=SYNTHETIC_KUBECONFIG", "HCLOUD_TOKEN=SYNTHETIC_PROVIDER_VALUE", "RECOVERY_R2_ACCESS_KEY_ID=SYNTHETIC_BUCKET_ID", "RECOVERY_R2_SECRET_ACCESS_KEY=SYNTHETIC_BUCKET_SECRET", "OPENBAO_RECOVERY_AGE_KEY=SYNTHETIC_RECOVERY_KEY", "FIXTURE_DIR=" + dir, "FIXTURE_CASE=" + tc}
			if tc == "missing-cluster-config" {
				command.Env = append(command.Env, "KUBE_CONFIG=")
			}
			out, runErr := command.CombinedOutput()
			if (runErr == nil) != (tc == "matching") {
				if _, err := os.Stat(filepath.Join(dir, "kubeconfig-exposed")); err == nil {
					t.Fatal("sandbox received an unintended cluster credential")
				}
				t.Fatal("incorrect private handoff verdict", runErr)
			}
			if strings.Contains(string(out), "PRIVATE_SYNTHETIC") || strings.Contains(string(out), "SYNTHETIC_KUBECONFIG") || strings.Contains(string(out), "SYNTHETIC_PROVIDER") ||
				strings.Contains(string(out), "SYNTHETIC_BUCKET") || strings.Contains(string(out), "SYNTHETIC_RECOVERY_KEY") {
				t.Fatal("workflow exposed private fixture content")
			}
			const inventory = "OPENBAO_SNAPSHOT_INVENTORY=PASS count=14 oldest=2026-01-01T00:00:00Z"
			if tc == "matching" && strings.TrimSpace(string(out)) != "OPENBAO_BACKUP_RESTORE=PASS records=3 version=2.7.3\n"+inventory {
				t.Fatal("workflow accepted an unverified result")
			}
			if tc != "matching" && strings.Contains(string(out), "OPENBAO_SNAPSHOT_INVENTORY=") {
				t.Fatal("workflow published inventory before recovery succeeded")
			}
			if tc == "collection-stage" && !strings.Contains(string(out), "OPENBAO_BACKUP_INPUTS=UNVERIFIED stage=snapshot-download") {
				t.Fatal("workflow hid the safe collection failure stage")
			}
			if tc == "recovery-inputs-stage" && !strings.Contains(string(out), "OPENBAO_BACKUP_INPUTS=UNVERIFIED stage=recovery-inputs") {
				t.Fatal("workflow hid the bounded opened-key failure stage")
			}
			if tc == "unseal-copy-stage" && !strings.Contains(string(out), "OPENBAO_UNSEAL_COPY=UNVERIFIED stage=select") {
				t.Fatal("workflow hid the bounded locked-copy failure stage")
			}
			if strings.Contains(tc, "unseal-copy") && !strings.Contains(string(out), "OPENBAO_BACKUP_STAGE=unseal-copy") {
				t.Fatal("a locked-copy refusal was mislabeled")
			}
			if tc == "restore-stage" && !strings.Contains(string(out), "OPENBAO_BACKUP_RESTORE=FAIL stage=unseal") {
				t.Fatal("workflow hid the safe restoration failure stage")
			}
			if tc == "restore-runtime-stage" && !strings.Contains(string(out), "OPENBAO_BACKUP_RESTORE=FAIL stage=runtime") {
				t.Fatal("workflow hid the wrapper's bounded runtime refusal")
			}
			if tc != "matching" && !strings.Contains(string(out), "OPENBAO_BACKUP_STAGE=") {
				t.Fatal("workflow did not identify its bounded phase of refusal")
			}
			if tc == "missing-cluster-config" && !strings.Contains(string(out), "OPENBAO_BACKUP_STAGE=private-inputs") {
				t.Fatal("missing private input was mislabeled as a source failure")
			}
			proof, readErr := os.ReadFile(filepath.Join(dir, "proof-path"))
			if readErr == nil {
				if _, statErr := os.Stat(string(proof)); !os.IsNotExist(statErr) {
					t.Fatal("workflow retained its private scratch directory")
				}
			}
			_, sandboxErr := os.Stat(filepath.Join(dir, "sandbox-started"))
			if (sandboxErr == nil) != (tc == "matching" || tc == "private-result" || tc == "restore-stage" || tc == "restore-runtime-stage" || tc == "private-restore-stage") {
				t.Fatal("workflow reached sandbox after a refused collection or stale main")
			}
		})
	}
}
