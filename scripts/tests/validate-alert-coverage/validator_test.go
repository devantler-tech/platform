package validatealertcoverage

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

var (
	repositoryRoot = findRepositoryRoot()
	validatorPath  = filepath.Join(repositoryRoot, "scripts", "validate-alert-coverage.sh")
	ciWorkflowPath = filepath.Join(repositoryRoot, ".github", "workflows", "ci.yaml")
)

var layers = []string{
	"k8s/clusters/prod",
	"k8s/providers/hetzner/bootstrap",
	"k8s/providers/hetzner/infrastructure/controllers",
	"k8s/providers/hetzner/infrastructure",
	"k8s/providers/hetzner/infrastructure/services",
	"k8s/providers/hetzner/infrastructure/operations",
	"k8s/providers/hetzner/infrastructure/tenants",
	"k8s/providers/hetzner/infrastructure/stalwart", "k8s/providers/hetzner/infrastructure/khoist",
	"k8s/providers/hetzner/apps",
}

// healthPath is the last document of a rendered layer, so a test can append to its list.
const healthPath = "k8s/clusters/prod/resources.yaml"

type validatorFixture struct {
	workspace string
	script    string
}

type commandResult struct {
	exitCode int
	stdout   string
	stderr   string
}

func TestValidWildcardAlertCoversEveryRenderedNamespace(t *testing.T) {
	fixture := newValidatorFixture(t)

	result := fixture.runValidator(t, nil)

	if result.exitCode != 0 {
		t.Fatalf("validator exit code = %d, want 0; stderr = %q", result.exitCode, result.stderr)
	}
}

func TestMissingLayerFailsClosedInsteadOfBeingSkipped(t *testing.T) {
	for _, missingLayer := range layers {
		t.Run(filepath.Base(missingLayer), func(t *testing.T) {
			fixture := newValidatorFixture(t)
			if err := os.Remove(filepath.Join(fixture.workspace, missingLayer, "kustomization.yaml")); err != nil {
				t.Fatalf("remove missing-layer fixture: %v", err)
			}

			result := fixture.runValidator(t, nil)
			output := result.stdout + result.stderr
			if result.exitCode == 0 || !strings.Contains(output, missingLayer) {
				t.Fatalf("validator exit code = %d, output = %q, want failure identifying %q", result.exitCode, output, missingLayer)
			}
		})
	}
}

func TestNamedEventSourceDoesNotCoverItsWholeNamespace(t *testing.T) {
	fixture := newValidatorFixture(t)
	fixture.writeAlert(t, false)
	fixture.requireFailure(t, "does not watch every namespace")
}

func TestWatchedResourceWithoutNamespaceFailsClosed(t *testing.T) {
	tests := []struct {
		kind string
		name string
	}{
		{kind: "HelmRelease", name: "release-0"},
		{kind: "Kustomization", name: "layer-0"},
		{kind: "OCIRepository", name: "source-0"},
	}

	for _, tt := range tests {
		t.Run(tt.kind, func(t *testing.T) {
			fixture := newValidatorFixture(t)
			resourcePath := filepath.Join(fixture.workspace, layers[0], "resources.yaml")
			resources, err := os.ReadFile(resourcePath)
			if err != nil {
				t.Fatalf("read resource fixture: %v", err)
			}

			namespaced := fmt.Sprintf(
				"kind: %s\nmetadata:\n  name: %s\n  namespace: flux-system",
				tt.kind,
				tt.name,
			)
			if !bytes.Contains(resources, []byte(namespaced)) {
				t.Fatalf("resource fixture does not contain %q", namespaced)
			}
			withoutNamespace := fmt.Sprintf("kind: %s\nmetadata:\n  name: %s", tt.kind, tt.name)
			resources = bytes.Replace(resources, []byte(namespaced), []byte(withoutNamespace), 1)
			writeFile(t, resourcePath, string(resources), 0o600)

			fixture.requireFailure(t, "missing metadata.namespace", tt.kind, tt.name)
		})
	}
}

// A tenant's cosign-verified source keeps its last verified artifact when it
// refuses a release, so its Kustomization stays Ready (#5287). The source's own
// namespace must therefore be watched, and adding one elsewhere must fail.
func TestOCIRepositoryInUnwatchedNamespaceFails(t *testing.T) {
	verifySourceNamespaceCoverage(t, "OCIRepository", "tenant-a", "an OCIRepository")
}

// KRO generates a Tenant's OCIRepository in the namespace selected by the
// Tenant graph at reconcile time. An instance named for a preview selects a
// separate namespace, and an instance missing spec.name fails validation.
func TestKroTenantDeclaresItsOCIRepositoryNamespace(t *testing.T) {
	tests := []struct {
		name         string
		resourceName string
		tenant       string
		want         string
	}{
		{
			name:         "named",
			resourceName: "tenant-c",
			tenant:       "spec:\n  name: tenant-c\n",
			want:         "- kind: OCIRepository\n      name: \"*\"\n      namespace: tenant-c\n",
		},
		{
			name:         "preview",
			resourceName: "tenant-c-dev",
			tenant:       "spec:\n  name: tenant-c\n  source:\n    reconcileApplication: false\n",
			want:         "- kind: OCIRepository\n      name: \"*\"\n      namespace: tenant-c-dev\n",
		},
		{
			name:         "different instance name",
			resourceName: "tenant-c-alias",
			tenant:       "spec:\n  name: tenant-c\n",
			want:         "- kind: OCIRepository\n      name: \"*\"\n      namespace: tenant-c\n",
		},
		{
			name:         "unnamed",
			resourceName: "tenant-c",
			tenant:       "spec: {}\n",
			want:         "have no spec.name",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fixture := newValidatorFixture(t)
			appendFixture(t, fixture.alertPath(), "    - kind: Kustomization\n      name: \"*\"\n      namespace: tenant-c\n")
			fixture.appendAppResource(t, "---\napiVersion: kro.run/v1alpha1\nkind: Tenant\nmetadata:\n  name: "+tt.resourceName+"\n  namespace: flux-system\n"+tt.tenant)
			fixture.requireFailure(t, tt.want)
		})
	}
}

// The same graph generates the Tenant's Kustomization, whose health check is what
// reports an app that does not come up. A preview, and a Tenant that does not
// reconcile its application, have none.
func TestKroTenantDeclaresItsKustomizationNamespace(t *testing.T) {
	const missing = "- kind: Kustomization\n      name: \"*\"\n      namespace: "
	tests := []struct {
		name         string
		resourceName string
		source       string
		generated    bool
	}{
		{name: "default", resourceName: "tenant-c", generated: true},
		{name: "enabled", resourceName: "tenant-c", source: "  source:\n    reconcileApplication: true\n", generated: true},
		{name: "different instance name", resourceName: "tenant-c-alias", generated: true},
		{name: "disabled", resourceName: "tenant-c", source: "  source:\n    reconcileApplication: false\n"},
		{name: "preview", resourceName: "tenant-c-dev"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fixture := newValidatorFixture(t)
			fixture.appendAppResource(t, "---\napiVersion: kro.run/v1alpha1\nkind: Tenant\nmetadata:\n  name: "+tt.resourceName+"\n  namespace: flux-system\nspec:\n  name: tenant-c\n"+tt.source)
			for _, namespace := range []string{"tenant-c", "tenant-c-dev"} {
				appendFixture(t, fixture.alertPath(), "    - kind: OCIRepository\n      name: \"*\"\n      namespace: "+namespace+"\n")
			}
			if tt.generated {
				fixture.requireFailure(t, missing+"tenant-c\n")
				appendFixture(t, fixture.alertPath(), "    - kind: Kustomization\n      name: \"*\"\n      namespace: tenant-c\n")
			}
			if result := fixture.runValidator(t, nil); result.exitCode != 0 {
				t.Fatalf("validator exit code = %d, want 0; output = %q", result.exitCode, result.stdout+result.stderr)
			}
		})
	}
}

// Several Tenants must each keep their own name and settings.
func TestKroTenantsAreReadSeparately(t *testing.T) {
	fixture := newValidatorFixture(t)
	for _, tenant := range []struct{ instance, name, source string }{
		{instance: "tenant-c", name: "tenant-c"},
		{instance: "tenant-d-dev", name: "tenant-d", source: "  source:\n    reconcileApplication: false\n"},
		{instance: "tenant-e", name: "tenant-e", source: "  source:\n    reconcileApplication: false\n"},
	} {
		fixture.appendAppResource(t, "---\napiVersion: kro.run/v1alpha1\nkind: Tenant\nmetadata:\n  name: "+tenant.instance+"\n  namespace: flux-system\nspec:\n  name: "+tenant.name+"\n"+tenant.source)
	}
	for _, source := range []string{
		"Kustomization/tenant-c", "OCIRepository/tenant-c", "OCIRepository/tenant-d-dev", "OCIRepository/tenant-e",
	} {
		kind, namespace, _ := strings.Cut(source, "/")
		eventSource := fmt.Sprintf("- kind: %s\n      name: \"*\"\n      namespace: %s\n", kind, namespace)
		fixture.requireFailure(t, eventSource)
		appendFixture(t, fixture.alertPath(), "    "+eventSource)
	}
	result := fixture.runValidator(t, nil)
	if output := result.stdout + result.stderr; result.exitCode != 0 || strings.Contains(output, "dead entries") {
		t.Fatalf("validator exit code = %d, want 0 and no dead entries; output = %q", result.exitCode, output)
	}
}

// Flux checks Providers and databases from a fixed list of names (#6269), so one
// that is rendered but not listed must fail, naming exactly the missing one.
func TestRenderedProviderOrDatabaseMustBeHealthChecked(t *testing.T) {
	const cluster = "---\napiVersion: postgresql.cnpg.io/v1\nkind: Cluster\nmetadata:\n  name: %s\n  namespace: %s\n"
	tests := []struct {
		name, resource, listed, missing string
	}{
		{
			name:     "provider",
			resource: "---\napiVersion: pkg.crossplane.io/v1\nkind: Provider\nmetadata:\n  name: provider-new\n",
			listed:   "    - apiVersion: pkg.crossplane.io/v1\n      kind: Provider\n      name: provider-new\n",
			missing:  "- Provider -/provider-new\n",
		},
		{
			name:     "database",
			resource: fmt.Sprintf(cluster, "new-db", "tenant-c"),
			listed:   "    - apiVersion: postgresql.cnpg.io/v1\n      kind: Cluster\n      name: new-db\n      namespace: tenant-c\n",
			missing:  "- Cluster tenant-c/new-db\n",
		},
		{
			name:     "same database name in another namespace",
			resource: fmt.Sprintf(cluster, "db-0", "tenant-c"),
			listed:   "    - apiVersion: postgresql.cnpg.io/v1\n      kind: Cluster\n      name: db-0\n      namespace: tenant-c\n",
			missing:  "- Cluster tenant-c/db-0\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fixture := newValidatorFixture(t)
			fixture.appendAppResource(t, tt.resource)
			result := fixture.runValidator(t, nil)
			output := result.stdout + result.stderr
			if result.exitCode == 0 || !strings.HasSuffix(output, "yaml:\n    "+tt.missing) {
				t.Fatalf("validator exit code = %d, output = %q, want a failure naming only %q", result.exitCode, output, tt.missing)
			}

			appendFixture(t, filepath.Join(fixture.workspace, healthPath), tt.listed)
			if result := fixture.runValidator(t, nil); result.exitCode != 0 {
				t.Fatalf("validator exit code = %d after listing it, want 0; output = %q", result.exitCode, result.stdout+result.stderr)
			}
		})
	}
}

// A build that renders no Provider or no database proves nothing.
func TestNoRenderedProviderOrDatabaseFailsClosed(t *testing.T) {
	for _, group := range []string{"pkg.crossplane.io", "postgresql.cnpg.io"} {
		t.Run(group, func(t *testing.T) {
			fixture := newValidatorFixture(t)
			path := filepath.Join(fixture.workspace, layers[0], "resources.yaml")
			contents, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read fixture layer: %v", err)
			}
			writeFile(t, path, strings.ReplaceAll(string(contents), "\napiVersion: "+group+"/v1", "\napiVersion: example.com/v1"), 0o600)
			fixture.requireFailure(t, "Rendered no "+group)
		})
	}
}

// Only the one list Flux acts on counts, and only entries of the right kind.
func TestOtherHealthChecksDoNotCount(t *testing.T) {
	for _, change := range []struct{ name, old, new, missing string }{
		{"list under another name", "  name: infrastructure-operations\n", "  name: another\n", "- Provider -/provider-0\n"},
		{"provider listed as another kind", "      kind: Provider\n", "      kind: Function\n", "- Provider -/provider-0\n"},
		{"database listed in another API group", "    - apiVersion: postgresql.cnpg.io/v1\n", "    - apiVersion: example.com/v1\n", "- Cluster flux-system/db-0\n"},
	} {
		t.Run(change.name, func(t *testing.T) {
			fixture := newValidatorFixture(t)
			path := filepath.Join(fixture.workspace, healthPath)
			contents, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read fixture list: %v", err)
			}
			if strings.Count(string(contents), change.old) != 1 {
				t.Fatalf("fixture does not contain %q exactly once", change.old)
			}
			writeFile(t, path, strings.Replace(string(contents), change.old, change.new, 1), 0o600)
			fixture.requireFailure(t, change.missing)
		})
	}
}

// Only Flux's source API counts: another group's OCIRepository is not a Flux
// source and must neither need nor satisfy coverage.
func TestOCIRepositoryOfAnotherAPIGroupIsIgnored(t *testing.T) {
	fixture := newValidatorFixture(t)
	fixture.appendAppResource(t, `---
apiVersion: example.com/v1
kind: OCIRepository
metadata:
  name: lookalike
  namespace: tenant-b
spec: {}
`)

	if result := fixture.runValidator(t, nil); result.exitCode != 0 {
		t.Fatalf("validator exit code = %d, want 0; output = %q", result.exitCode, result.stdout+result.stderr)
	}
}

func TestYQDiagnosticsRemainVisibleOnQueryFailure(t *testing.T) {
	fixture := newValidatorFixture(t)
	binDir := filepath.Join(fixture.workspace, "bin")
	if err := os.Mkdir(binDir, 0o700); err != nil {
		t.Fatalf("create fixture bin directory: %v", err)
	}
	yqPath := filepath.Join(binDir, "yq")
	writeFile(
		t,
		yqPath,
		"#!/usr/bin/env bash\necho fixture-yq-query-diagnostic >&2\nexit 72\n",
		0o700,
	)

	result := fixture.runValidator(t, map[string]string{
		"PATH": binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
	})

	if result.exitCode == 0 {
		t.Fatal("validator unexpectedly succeeded")
	}
	if !strings.Contains(result.stderr, "fixture-yq-query-diagnostic") {
		t.Fatalf("validator stderr = %q, want yq diagnostic", result.stderr)
	}
}

func TestCIRunsBehavioralRegressionsWhenTheyChange(t *testing.T) {
	workflow, err := os.ReadFile(ciWorkflowPath)
	if err != nil {
		t.Fatalf("read CI workflow: %v", err)
	}

	for _, want := range []string{
		"'scripts/tests/validate-alert-coverage/**'",
		"go test ./scripts/tests/validate-alert-coverage",
	} {
		if !bytes.Contains(workflow, []byte(want)) {
			t.Fatalf("CI workflow does not contain %q", want)
		}
	}
}

func findRepositoryRoot() string {
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		panic("locate alert coverage test file")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(filename), "..", "..", ".."))
}

func newValidatorFixture(t *testing.T) validatorFixture {
	t.Helper()

	workspace := t.TempDir()
	script := filepath.Join(workspace, "scripts", filepath.Base(validatorPath))
	if err := os.MkdirAll(filepath.Dir(script), 0o700); err != nil {
		t.Fatalf("create fixture scripts directory: %v", err)
	}
	validator, err := os.ReadFile(validatorPath)
	if err != nil {
		t.Fatalf("read validator: %v", err)
	}
	writeFile(t, script, string(validator), 0o700)

	fixture := validatorFixture{workspace: workspace, script: script}
	for index, layer := range layers {
		fixture.writeLayer(t, layer, index)
	}
	appendFixture(t, filepath.Join(workspace, layers[0], "resources.yaml"), `---
apiVersion: pkg.crossplane.io/v1
kind: Provider
metadata:
  name: provider-0
---
apiVersion: postgresql.cnpg.io/v1
kind: Cluster
metadata:
  name: db-0
  namespace: flux-system
`)
	appendFixture(t, filepath.Join(workspace, healthPath), `---
apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata:
  name: infrastructure-operations
  namespace: flux-system
spec:
  healthChecks:
    - apiVersion: pkg.crossplane.io/v1
      kind: Provider
      name: provider-0
    - apiVersion: postgresql.cnpg.io/v1
      kind: Cluster
      name: db-0
      namespace: flux-system
`)
	fixture.writeAlert(t, true)
	return fixture
}

func (fixture validatorFixture) writeLayer(t *testing.T, relativePath string, index int) {
	t.Helper()

	layer := filepath.Join(fixture.workspace, filepath.FromSlash(relativePath))
	if err := os.MkdirAll(layer, 0o700); err != nil {
		t.Fatalf("create fixture layer: %v", err)
	}
	writeFile(t, filepath.Join(layer, "kustomization.yaml"), `apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - resources.yaml
`, 0o600)
	writeFile(t, filepath.Join(layer, "resources.yaml"), fmt.Sprintf(`apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: release-%d
  namespace: flux-system
spec: {}
---
apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata:
  name: layer-%d
  namespace: flux-system
spec: {}
---
apiVersion: source.toolkit.fluxcd.io/v1
kind: OCIRepository
metadata:
  name: source-%d
  namespace: flux-system
spec: {}
`, index, index, index), 0o600)
}

func (fixture validatorFixture) writeAlert(t *testing.T, wildcard bool) {
	t.Helper()

	name := "one-resource"
	if wildcard {
		name = "*"
	}
	alertPath := fixture.alertPath()
	if err := os.MkdirAll(filepath.Dir(alertPath), 0o700); err != nil {
		t.Fatalf("create fixture alert directory: %v", err)
	}
	writeFile(t, alertPath, fmt.Sprintf(`apiVersion: notification.toolkit.fluxcd.io/v1beta3
kind: Alert
metadata:
  name: reconciliation
  namespace: flux-system
spec:
  eventSources:
    - kind: HelmRelease
      name: %q
      namespace: flux-system
    - kind: Kustomization
      name: %q
      namespace: flux-system
    - kind: OCIRepository
      name: %q
      namespace: flux-system
`, name, name, name), 0o600)
}

func (fixture validatorFixture) alertPath() string {
	return filepath.Join(fixture.workspace, "k8s", "providers", "hetzner", "infrastructure", "flux-notifications", "alert.yaml")
}

func (fixture validatorFixture) appendAppResource(t *testing.T, resource string) {
	t.Helper()
	appendFixture(t, filepath.Join(fixture.workspace, layers[len(layers)-1], "resources.yaml"), resource)
}

func (fixture validatorFixture) requireFailure(t *testing.T, diagnostics ...string) {
	t.Helper()
	result := fixture.runValidator(t, nil)
	output := result.stdout + result.stderr
	if result.exitCode == 0 {
		t.Fatalf("validator unexpectedly succeeded; output = %q", output)
	}
	for _, diagnostic := range diagnostics {
		if !strings.Contains(output, diagnostic) {
			t.Fatalf("validator output = %q, want %q", output, diagnostic)
		}
	}
}

func (fixture validatorFixture) runValidator(t *testing.T, environmentOverrides map[string]string) commandResult {
	t.Helper()

	command := exec.Command("bash", fixture.script)
	command.Dir = fixture.workspace
	command.Env = environmentWithOverrides(environmentOverrides)
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr

	err := command.Run()
	exitCode := 0
	if err != nil {
		var exitError *exec.ExitError
		if !errors.As(err, &exitError) {
			t.Fatalf("run validator: %v", err)
		}
		exitCode = exitError.ExitCode()
	}

	return commandResult{
		exitCode: exitCode,
		stdout:   stdout.String(),
		stderr:   stderr.String(),
	}
}

func environmentWithOverrides(overrides map[string]string) []string {
	environment := os.Environ()
	for key, value := range overrides {
		prefix := key + "="
		replaced := false
		for index, item := range environment {
			if strings.HasPrefix(item, prefix) {
				environment[index] = prefix + value
				replaced = true
				break
			}
		}
		if !replaced {
			environment = append(environment, prefix+value)
		}
	}
	return environment
}

func writeFile(t *testing.T, path string, contents string, permissions os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), permissions); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func appendFixture(t *testing.T, path, addition string) {
	t.Helper()
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read fixture %s: %v", path, err)
	}
	writeFile(t, path, string(contents)+addition, 0o600)
}

// A tenant GitRepository no longer fails `apps` (ADR 0019), so its own error events are the
// only signal; its namespace must be watched like an OCIRepository's.
func TestGitRepositoryInUnwatchedNamespaceFails(t *testing.T) {
	verifySourceNamespaceCoverage(t, "GitRepository", "tenant-git", "a GitRepository")
}

func verifySourceNamespaceCoverage(t *testing.T, kind, namespace, sourceDescription string) {
	t.Helper()
	fixture := newValidatorFixture(t)
	fixture.appendAppResource(t, fmt.Sprintf(`---
apiVersion: source.toolkit.fluxcd.io/v1
kind: %s
metadata:
  name: tenant
  namespace: %s
spec: {}
`, kind, namespace))

	eventSource := fmt.Sprintf("- kind: %s\n      name: \"*\"\n      namespace: %s", kind, namespace)
	fixture.requireFailure(t, "does not watch every namespace holding "+sourceDescription, eventSource)

	appendFixture(t, fixture.alertPath(), "    "+eventSource+"\n")
	if result := fixture.runValidator(t, nil); result.exitCode != 0 {
		t.Fatalf("validator exit code = %d after watching %s, want 0; output = %q", result.exitCode, namespace, result.stdout+result.stderr)
	}
}
