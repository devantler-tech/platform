package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

func TestHistoricalRootArchiveWorkflowScopesTheProviderReader(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", historicalRootArchiveWorkflow))
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct{ Steps []struct{ Name, Run string } }
	}
	data, err := yaml.YAMLToJSONStrict(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	var authenticated string
	for _, step := range workflow.Jobs["preserve"].Steps {
		if step.Name == "Authenticate production and preserve the verified snapshot" {
			authenticated = step.Run
		}
	}
	if authenticated == "" {
		t.Fatal("the authenticated archive execution step is missing")
	}
	for _, operation := range []string{stageHistoricalRootOperation, publishHistoricalRootOperation, backupHistoricalRootOperation, restoreHistoricalRootOperation} {
		t.Run(operation, func(t *testing.T) {
			dir := t.TempDir()
			for _, name := range []string{"bin", "scripts"} {
				if err := os.Mkdir(filepath.Join(dir, name), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			const missing = `[[ -z "${HCLOUD_TOKEN+x}" ]]`
			for name, body := range map[string]string{
				"bin/mktemp": `[[ "$#" == 2 && "$1" == -d && "$2" == /dev/shm/longhorn-v2.* ]]
mkdir "$RUNNER_TEMP/fixture-credentials"
printf '%s\n' "$RUNNER_TEMP/fixture-credentials"`,
				"scripts/use-prod-stable-api-endpoint.sh": `[[ "$HCLOUD_TOKEN" == synthetic-provider-reader && -f "$KUBECONFIG" && -f "$TALOSCONFIG" ]]
[[ -z "${KUBE_CONFIG+x}" && -z "${TALOS_CONFIG+x}" ]]`,
				"bin/kubectl": missing + "\nprintf '{}\\n'",
				"bin/jq": missing + `
read -r input
[[ "$input" == '{}' ]]
printf 'latest@%s\n' "$EXPECTED_DIGEST"`,
				"bin/docker": missing + `
token=$(cat)
[[ "$token" == synthetic-github && -d "$DOCKER_CONFIG" ]]`,
				"verify-snapshot-runtime": missing + `
[[ "$#" == 4 && "$1" == --digest && "$2" == "$EXPECTED_DIGEST" && "$3" == --main-ref && "$4" == "$GITHUB_SHA" ]]
printf 'CONVERGED synthetic\n'`,
				"stage-retained-snapshot": `[[ "$LONGHORN_V2_OPERATION" == "$EXPECTED_OPERATION" ]]
[[ "$LONGHORN_HISTORICAL_ROOT_ARTIFACT" == "$EXPECTED_DIGEST" && -z "${DOCKER_CONFIG+x}" ]]
if [[ "$EXPECTED_OPERATION" == restore-longhorn-v1-root-snapshot ]]; then
  [[ "$HCLOUD_TOKEN" == synthetic-provider-reader ]]
else
  [[ -z "${HCLOUD_TOKEN+x}" ]]
fi
printf 'ARCHIVE_EXECUTION_SCOPE=VERIFIED\n'`,
			} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/bash\nset -euo pipefail\n"+body+"\n"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.CommandContext(t.Context(), "bash", "-c", authenticated)
			cmd.Dir = dir
			cmd.Env = []string{
				"PATH=" + filepath.Join(dir, "bin") + ":" + os.Getenv("PATH"), "RUNNER_TEMP=" + dir, "GITHUB_ACTOR=fixture",
				"GH_TOKEN=synthetic-github", "HCLOUD_TOKEN=synthetic-provider-reader", "KUBE_CONFIG=kube-fixture", "TALOS_CONFIG=talos-fixture",
				"GITHUB_SHA=" + strings.Repeat("a", 40), "EXPECTED_DIGEST=sha256:" + strings.Repeat("b", 64),
				"LONGHORN_V2_CONFIRM=" + operation + ":12345:" + strings.Repeat("c", 40), "EXPECTED_OPERATION=" + operation,
			}
			output, err := cmd.CombinedOutput()
			if err != nil || strings.TrimSpace(string(output)) != "ARCHIVE_EXECUTION_SCOPE=VERIFIED" {
				t.Fatalf("the archive workflow passed the wrong credential scope: %v\n%s", err, output)
			}
			if _, err := os.Stat(filepath.Join(dir, "fixture-credentials")); !os.IsNotExist(err) {
				t.Fatal("temporary credential directory did not retire")
			}
		})
	}
}
