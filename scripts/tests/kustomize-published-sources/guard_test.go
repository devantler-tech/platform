// Package kustomizepublishedsources_test covers scripts/guard-kustomize-published-sources.sh.
//
// Each refused case is one kustomization root with one source the published artifact
// would not carry, and asserts the guard names that file. The passing cases prove the
// extensions KSail does publish pass, and the last case runs the guard on k8s/.
package kustomizepublishedsources_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func runGuard(t *testing.T, roots string) (string, error) {
	t.Helper()

	guard, err := filepath.Abs("../../guard-kustomize-published-sources.sh")
	if err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("bash", guard)
	if roots != "" {
		cmd.Env = append(os.Environ(), "KUSTOMIZE_SOURCE_ROOTS="+roots)
	}

	out, err := cmd.CombinedOutput()

	return string(out), err
}

func fixture(t *testing.T, kustomization string) string {
	t.Helper()

	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "kustomization.yaml"), []byte(kustomization), 0o600); err != nil {
		t.Fatal(err)
	}

	return root
}

func TestRefusesUnpublishedSources(t *testing.T) {
	t.Parallel()

	cases := map[string]struct{ kustomization, file string }{
		"script file": {"configMapGenerator:\n  - name: proof\n    files:\n      - proof/proof.sh\n", "proof/proof.sh"},
		"keyed file":  {"configMapGenerator:\n  - name: proof\n    files:\n      - config.yaml\n      - probe=proof/probe.md\n", "proof/probe.md"},
		"secret envs": {"secretGenerator:\n  - name: settings\n    envs:\n      - settings.env\n", "settings.env"},
		"legacy env":  {"configMapGenerator:\n  - name: settings\n    env: settings.properties\n", "settings.properties"},
		"patch path":  {"patches:\n  - path: replicas.patch\n", "replicas.patch"},
		"json6902":    {"patchesJson6902:\n  - path: ops.txt\n", "ops.txt"},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			out, err := runGuard(t, fixture(t, tc.kustomization))
			if err == nil {
				t.Fatalf("guard passed: %s", out)
			}

			if !strings.Contains(out, "names "+tc.file+",") {
				t.Fatalf("refusal does not name %s: %s", tc.file, out)
			}
		})
	}
}

func TestPassesPublishedSources(t *testing.T) {
	t.Parallel()

	root := fixture(t, `resources:
  - deployment.yaml
configMapGenerator:
  - name: data
    files:
      - dashboards.json
      - values.YAML
      - key=settings.yml
    literals:
      - script=echo
patches:
  - path: replicas.yaml
  - patch: |-
      - op: remove
        path: /spec/replicas
`)

	if out, err := runGuard(t, root); err != nil {
		t.Fatalf("guard refused: %s", out)
	}
}

func TestRefusesRootWithoutKustomization(t *testing.T) {
	t.Parallel()

	if out, err := runGuard(t, t.TempDir()); err == nil {
		t.Fatalf("guard passed without reading a kustomization: %s", out)
	}
}

func TestRepositoryManifests(t *testing.T) {
	t.Parallel()

	out, err := runGuard(t, "")
	if err != nil {
		t.Fatalf("k8s/ names a source the artifact does not carry: %s", out)
	}

	t.Log(strings.TrimSpace(out))
}
