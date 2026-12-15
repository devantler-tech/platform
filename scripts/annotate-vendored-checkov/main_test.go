package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

type manifestMetadata struct {
	Name        string            `yaml:"name"`
	Annotations map[string]string `yaml:"annotations"`
}

type manifestDocument struct {
	Kind     string           `yaml:"kind"`
	Metadata manifestMetadata `yaml:"metadata"`
}

func runAnnotator(t *testing.T, bundle, input string, extraArgs ...string) (string, string, error) {
	t.Helper()

	args := []string{"run", ".", "--bundle", bundle}
	args = append(args, extraArgs...)
	command := exec.Command("go", args...)
	command.Stdin = strings.NewReader(input)
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	err := command.Run()

	return stdout.String(), stderr.String(), err
}

func checkovFindingsFixture(t *testing.T, omittedCheck string) string {
	t.Helper()

	clusterRoleName := "certificates:kubelet-serving-cert-approver"
	deploymentName := "kubelet-serving-cert-approver"
	checks := []struct {
		id       string
		resource string
	}{
		{id: "CKV_K8S_156", resource: "ClusterRole.default." + clusterRoleName},
		{id: "CKV_K8S_21", resource: "RoleBinding.default.events:kubelet-serving-cert-approver"},
		{id: "CKV_K8S_38", resource: "Deployment.kubelet-serving-cert-approver." + deploymentName},
		{id: "CKV_K8S_43", resource: "Deployment.kubelet-serving-cert-approver." + deploymentName},
	}
	failedChecks := make([]map[string]any, 0, len(checks))
	for _, check := range checks {
		if check.id == omittedCheck {
			continue
		}
		kind := "Deployment"
		name := deploymentName
		switch check.id {
		case "CKV_K8S_156":
			kind = "ClusterRole"
			name = clusterRoleName
		case "CKV_K8S_21":
			kind = "RoleBinding"
			name = "events:kubelet-serving-cert-approver"
		}
		evaluatedKeys, known := expectedEvaluatedKeys(check.id)
		if !known {
			t.Fatalf("fixture check %s has no expected evaluated keys", check.id)
		}
		failedChecks = append(failedChecks, map[string]any{
			"check_id":   check.id,
			"resource":   check.resource,
			"code_block": fixtureCodeBlock(kind, name),
			"check_result": map[string]any{
				"evaluated_keys": evaluatedKeys,
			},
		})
	}

	report := map[string]any{
		"check_type": "kubernetes",
		"results": map[string]any{
			"failed_checks": failedChecks,
		},
		"summary": map[string]any{
			"parsing_errors": 0,
			"failed":         len(failedChecks),
		},
	}
	encoded, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("encode Checkov fixture: %v", err)
	}
	return string(encoded)
}

func fixtureCodeBlock(kind, name string) [][]any {
	return [][]any{
		{1, "kind: " + kind},
		{2, "metadata:"},
		{3, "  name: " + name},
		{4, "container: operator"},
	}
}

func fixtureTargets(t *testing.T, bundle string) []targetSpec {
	t.Helper()

	targets := append([]targetSpec(nil), bundleTargets[bundle]...)
	for index := range targets {
		fingerprint, err := codeBlockFingerprint(fixtureCodeBlock(targets[index].kind, targets[index].name))
		if err != nil {
			t.Fatalf("fingerprint fixture target: %v", err)
		}
		targets[index].resourceFingerprint = fingerprint
	}
	return targets
}

func decodeDocuments(t *testing.T, input string) map[string]manifestDocument {
	t.Helper()

	decoder := yaml.NewDecoder(strings.NewReader(input))
	documents := make(map[string]manifestDocument)
	for {
		var document manifestDocument
		if err := decoder.Decode(&document); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("decode annotated output: %v", err)
		}
		if document.Kind == "" {
			continue
		}
		documents[document.Kind+"/"+document.Metadata.Name] = document
	}

	return documents
}

func bundleFixture(clusterRoleName, deploymentName string) string {
	return `apiVersion: v1
kind: ConfigMap
metadata:
  name: untouched
  annotations:
    owner: platform
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: ` + clusterRoleName + `
rules: []
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: events:kubelet-serving-cert-approver
  namespace: default
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: ` + deploymentName + `
  annotations:
    owner: upstream
spec: {}
`
}

func certApproverBundleFixture() string {
	return strings.Replace(
		bundleFixture("certificates:kubelet-serving-cert-approver", "kubelet-serving-cert-approver"),
		"spec: {}",
		`spec:
  template:
    spec:
      containers:
      - name: kubelet-serving-cert-approver
        image: ghcr.io/alex1989hu/kubelet-serving-cert-approver:v0.12.1`,
		1,
	)
}

func TestAnnotatorAddsOnlyResourceScopedSuppressions(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		bundle          string
		clusterRoleName string
		deploymentName  string
	}{
		{name: "certificate approver", bundle: "kubelet-serving-cert-approver", clusterRoleName: "certificates:kubelet-serving-cert-approver", deploymentName: "kubelet-serving-cert-approver"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			input := bundleFixture(test.clusterRoleName, test.deploymentName)
			output, stderr, err := runAnnotator(t, test.bundle, input)
			if err != nil {
				t.Fatalf("annotator failed: %v\nstderr: %s", err, stderr)
			}

			documents := decodeDocuments(t, output)
			untouched := documents["ConfigMap/untouched"]
			if len(untouched.Metadata.Annotations) != 1 || untouched.Metadata.Annotations["owner"] != "platform" {
				t.Fatalf("unrelated manifest changed: %#v", untouched.Metadata.Annotations)
			}

			clusterRole := documents["ClusterRole/"+test.clusterRoleName]
			if got := clusterRole.Metadata.Annotations["checkov.io/skip1"]; got != "CKV_K8S_156=Certificate approval is the purpose of this pinned upstream controller; signer permission is restricted to kubernetes.io/kubelet-serving." {
				t.Fatalf("ClusterRole suppression = %q", got)
			}
			if len(clusterRole.Metadata.Annotations) != 1 {
				t.Fatalf("ClusterRole received unexpected annotations: %#v", clusterRole.Metadata.Annotations)
			}

			deployment := documents["Deployment/"+test.deploymentName]
			wantChecks := []string{"CKV_K8S_38", "CKV_K8S_43"}
			if deployment.Metadata.Annotations["owner"] != "upstream" {
				t.Fatalf("existing annotation was lost: %#v", deployment.Metadata.Annotations)
			}
			for index, check := range wantChecks {
				key := "checkov.io/skip" + strconv.Itoa(index+1)
				want := check + "=Pinned upstream certificate approver requires its service-account token; preserve the release image while the full manifest is SHA-256 verified through the vendor updater."
				if got := deployment.Metadata.Annotations[key]; got != want {
					t.Fatalf("%s = %q, want %q", key, got, want)
				}
			}
			if len(deployment.Metadata.Annotations) != 3 {
				t.Fatalf("Deployment annotations = %#v", deployment.Metadata.Annotations)
			}

			secondOutput, secondStderr, err := runAnnotator(t, test.bundle, output)
			if err != nil {
				t.Fatalf("second annotator run failed: %v\nstderr: %s", err, secondStderr)
			}
			if secondOutput != output {
				t.Fatal("annotator is not idempotent")
			}
		})
	}
}

func TestAnnotatorAcceptsDecoratedDocumentMarkers(t *testing.T) {
	t.Parallel()

	input := bundleFixture("certificates:kubelet-serving-cert-approver", "kubelet-serving-cert-approver")
	input = strings.Replace(input, "---\n", "--- # generated\n", 1)
	input = strings.Replace(input, "---\n", "--- \t\n", 1)
	output, stderr, err := runAnnotator(t, "kubelet-serving-cert-approver", input)
	if err != nil {
		t.Fatalf("annotator rejected decorated document markers: %v\nstderr: %s", err, stderr)
	}
	if !strings.Contains(output, "--- # generated\n") || !strings.Contains(output, "--- \t\n") {
		t.Fatalf("annotator did not preserve decorated document markers:\n%s", output)
	}
}

func TestAnnotatorPreservesTrailingMappingComments(t *testing.T) {
	t.Parallel()

	input := bundleFixture("certificates:kubelet-serving-cert-approver", "kubelet-serving-cert-approver")
	input = strings.Replace(
		input,
		"kind: ClusterRole\nmetadata:\n  name: certificates:kubelet-serving-cert-approver",
		"kind: ClusterRole\nmetadata: # generated upstream\n  name: certificates:kubelet-serving-cert-approver",
		1,
	)
	input = strings.Replace(
		input,
		"  annotations:\n    owner: upstream",
		"  annotations: # generated upstream\n    owner: upstream",
		1,
	)

	output, stderr, err := runAnnotator(t, "kubelet-serving-cert-approver", input)
	if err != nil {
		t.Fatalf("annotator rejected trailing mapping comments: %v\nstderr: %s", err, stderr)
	}
	if !strings.Contains(output, "metadata: # generated upstream\n") ||
		!strings.Contains(output, "  annotations: # generated upstream\n") {
		t.Fatalf("annotator did not preserve trailing mapping comments:\n%s", output)
	}
	documents := decodeDocuments(t, output)
	if documents["ClusterRole/certificates:kubelet-serving-cert-approver"].Metadata.Annotations["checkov.io/skip1"] == "" {
		t.Fatal("annotator did not add the ClusterRole disposition")
	}
	if documents["Deployment/kubelet-serving-cert-approver"].Metadata.Annotations["checkov.io/skip1"] == "" {
		t.Fatal("annotator did not add the Deployment disposition")
	}
}

func TestAnnotatorFailsClosedWhenVendorTargetsDrift(t *testing.T) {
	t.Parallel()

	input := bundleFixture("certificates:kubelet-serving-cert-approver", "renamed-kubelet-serving-cert-approver")
	_, stderr, err := runAnnotator(t, "kubelet-serving-cert-approver", input)
	if err == nil {
		t.Fatal("annotator accepted a bundle whose Deployment target drifted")
	}
	if !strings.Contains(stderr, "expected exactly one Deployment/kubelet-serving-cert-approver") {
		t.Fatalf("stderr did not name the missing target: %q", stderr)
	}
}

func TestAnnotatorFailsClosedOnConflictingDisposition(t *testing.T) {
	t.Parallel()

	input := strings.Replace(
		bundleFixture("certificates:kubelet-serving-cert-approver", "kubelet-serving-cert-approver"),
		"    owner: upstream",
		"    owner: upstream\n    checkov.io/skip1: \"CKV_K8S_38=some other reason\"",
		1,
	)
	_, stderr, err := runAnnotator(t, "kubelet-serving-cert-approver", input)
	if err == nil {
		t.Fatal("annotator replaced a conflicting Checkov disposition")
	}
	if !strings.Contains(stderr, "already has a different disposition") {
		t.Fatalf("stderr did not explain the conflicting disposition: %q", stderr)
	}
}

func TestAnnotatorFailsClosedOnInlineAnnotations(t *testing.T) {
	t.Parallel()

	input := strings.Replace(
		bundleFixture("certificates:kubelet-serving-cert-approver", "kubelet-serving-cert-approver"),
		"  annotations:\n    owner: upstream",
		"  annotations: {owner: upstream}",
		1,
	)
	_, stderr, err := runAnnotator(t, "kubelet-serving-cert-approver", input)
	if err == nil {
		t.Fatal("annotator accepted inline metadata.annotations that its line-preserving editor cannot merge")
	}
	if !strings.Contains(stderr, "metadata.annotations must use block mapping style") {
		t.Fatalf("stderr did not explain the unsupported annotation style: %q", stderr)
	}
}

func TestFindingsValidationAcceptsEveryCurrentDisposition(t *testing.T) {
	t.Parallel()

	for _, bundle := range []string{"kubelet-serving-cert-approver"} {
		t.Run(bundle, func(t *testing.T) {
			t.Parallel()
			err := validateCheckovFindings(
				[]byte(checkovFindingsFixture(t, "")),
				fixtureTargets(t, bundle),
			)
			if err != nil {
				t.Fatalf("current dispositions were rejected: %v", err)
			}
		})
	}
}

func TestFindingsValidationRejectsObsoleteDisposition(t *testing.T) {
	t.Parallel()

	err := validateCheckovFindings(
		[]byte(checkovFindingsFixture(t, "CKV_K8S_43")),
		fixtureTargets(t, "kubelet-serving-cert-approver"),
	)
	if err == nil {
		t.Fatal("validator accepted a disposition whose finding disappeared upstream")
	}
	if !strings.Contains(err.Error(), "CKV_K8S_43") || !strings.Contains(err.Error(), "no longer matches") {
		t.Fatalf("error did not name the obsolete disposition: %v", err)
	}
}

func TestFindingsValidationRejectsMovedViolation(t *testing.T) {
	t.Parallel()

	report := strings.Replace(
		checkovFindingsFixture(t, ""),
		"spec/template/spec/containers/[0]/image",
		"spec/template/spec/containers/[1]/image",
		1,
	)
	err := validateCheckovFindings([]byte(report), fixtureTargets(t, "kubelet-serving-cert-approver"))
	if err == nil {
		t.Fatal("validator accepted a reviewed check after its violation moved to another container")
	}
	if !strings.Contains(err.Error(), "evaluated keys changed") {
		t.Fatalf("error did not explain the changed finding evidence: %v", err)
	}
}

func TestFindingsValidationRejectsChangedResourceFingerprint(t *testing.T) {
	t.Parallel()

	report := strings.Replace(
		checkovFindingsFixture(t, ""),
		"container: operator",
		"container: sidecar",
		1,
	)
	err := validateCheckovFindings([]byte(report), fixtureTargets(t, "kubelet-serving-cert-approver"))
	if err == nil {
		t.Fatal("validator accepted changed resource evidence for an empty-key disposition")
	}
	if !strings.Contains(err.Error(), "resource fingerprint changed") {
		t.Fatalf("error did not explain the changed resource evidence: %v", err)
	}
}

func TestCheckovReportValidationRejectsParsingErrors(t *testing.T) {
	t.Parallel()

	report := map[string]any{
		"check_type": "kubernetes",
		"results": map[string]any{
			"failed_checks": []any{},
		},
		"summary": map[string]any{
			"parsing_errors": 1,
			"failed":         0,
		},
	}
	encoded, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("encode Checkov fixture: %v", err)
	}

	_, stderr, err := runAnnotator(
		t,
		"kubelet-serving-cert-approver",
		string(encoded),
		"--validate-report",
		"--framework",
		"kubernetes",
	)
	if err == nil {
		t.Fatal("validator accepted a Checkov report with parsing errors")
	}
	if !strings.Contains(stderr, "reported 1 parsing error") {
		t.Fatalf("stderr did not name the parsing error count: %q", stderr)
	}
}

func TestCheckovReportValidationRequiresExpectedFramework(t *testing.T) {
	t.Parallel()

	report := map[string]any{
		"check_type": "kubernetes",
		"results": map[string]any{
			"failed_checks": []any{},
		},
		"summary": map[string]any{
			"parsing_errors": 0,
			"failed":         0,
		},
	}
	encoded, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("encode Checkov fixture: %v", err)
	}

	_, stderr, err := runAnnotator(
		t,
		"kubelet-serving-cert-approver",
		string(encoded),
		"--validate-report",
		"--framework",
		"secrets",
	)
	if err == nil {
		t.Fatal("validator accepted a report from the wrong Checkov framework")
	}
	if !strings.Contains(stderr, "expected exactly one secrets report") {
		t.Fatalf("stderr did not name the missing framework: %q", stderr)
	}
}

func TestCheckovReportValidationRejectsEmptySecretsSummary(t *testing.T) {
	t.Parallel()

	report := `{"passed":0,"failed":0,"skipped":0,"parsing_errors":0,"resource_count":0,"checkov_version":"3.3.2"}`
	_, stderr, err := runAnnotator(
		t,
		"kubelet-serving-cert-approver",
		report,
		"--validate-report",
		"--framework",
		"secrets",
	)
	if err == nil {
		t.Fatal("validator accepted a framework-less empty secrets summary")
	}
	if !strings.Contains(stderr, "expected exactly one secrets report") {
		t.Fatalf("stderr did not require explicit secrets report identity: %q", stderr)
	}
}

func TestCheckovReportValidationAcceptsExactSecretsCanary(t *testing.T) {
	t.Parallel()

	report := map[string]any{
		"check_type": "secrets",
		"results": map[string]any{
			"failed_checks": []map[string]any{{
				"check_id":  "CKV_SECRET_2",
				"file_path": "/tmp/checkov-secrets-canary.txt",
				"code_block": [][]any{{
					1,
					"aws_access_key_id: AKIAQ**********\n",
				}},
			}},
		},
		"summary": map[string]any{
			"parsing_errors": 0,
			"failed":         1,
		},
	}
	encoded, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("encode Checkov fixture: %v", err)
	}

	_, stderr, err := runAnnotator(
		t,
		"kubelet-serving-cert-approver",
		string(encoded),
		"--validate-report",
		"--framework",
		"secrets",
		"--require-secrets-canary",
	)
	if err != nil {
		t.Fatalf("validator rejected the exact secrets canary: %v\nstderr: %s", err, stderr)
	}
}

func TestFindingsValidationRejectsUnknownConfiguredCheck(t *testing.T) {
	t.Parallel()

	targets := fixtureTargets(t, "kubelet-serving-cert-approver")
	targets[0].checks = append(targets[0].checks, "CKV_K8S_UNKNOWN")
	err := validateCheckovFindings(
		[]byte(checkovFindingsFixture(t, "")),
		targets,
	)
	if err == nil {
		t.Fatal("validator accepted a configured check without reviewed evaluated keys")
	}
	if !strings.Contains(err.Error(), "CKV_K8S_UNKNOWN has no reviewed evaluated keys") {
		t.Fatalf("error did not name the unknown configured check: %v", err)
	}
}

func TestCheckovReportValidationRejectsFrameworklessKubernetesSummary(t *testing.T) {
	t.Parallel()

	report := `{"passed":0,"failed":0,"skipped":0,"parsing_errors":0,"resource_count":0,"checkov_version":"3.3.2"}`
	_, stderr, err := runAnnotator(
		t,
		"kubelet-serving-cert-approver",
		report,
		"--validate-report",
		"--framework",
		"kubernetes",
	)
	if err == nil {
		t.Fatal("validator treated a framework-less summary as proof of a Kubernetes scan")
	}
	if !strings.Contains(stderr, "expected exactly one kubernetes report") {
		t.Fatalf("stderr did not require explicit Kubernetes report identity: %q", stderr)
	}
}

func TestCheckovReportValidationRejectsSoftFailedFindings(t *testing.T) {
	t.Parallel()

	report := map[string]any{
		"check_type": "kubernetes",
		"results": map[string]any{
			"failed_checks": []map[string]string{{
				"check_id": "CKV_K8S_99",
				"resource": "Deployment.default.new-upstream-risk",
			}},
		},
		"summary": map[string]any{
			"parsing_errors": 0,
			"failed":         1,
		},
	}
	encoded, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("encode Checkov fixture: %v", err)
	}

	_, stderr, err := runAnnotator(
		t,
		"kubelet-serving-cert-approver",
		string(encoded),
		"--validate-report",
		"--framework",
		"kubernetes",
	)
	if err == nil {
		t.Fatal("validator accepted undispositioned findings from a soft-failed Checkov run")
	}
	if !strings.Contains(stderr, "reported 1 failed check") {
		t.Fatalf("stderr did not name the failed-check count: %q", stderr)
	}
}

func TestSourceValidationRejectsUpstreamCheckovSuppressions(t *testing.T) {
	t.Parallel()

	input := strings.Replace(
		bundleFixture("certificates:kubelet-serving-cert-approver", "kubelet-serving-cert-approver"),
		"    owner: platform",
		"    owner: platform\n    checkov.io/skip1: \"CKV_K8S_99=upstream suppression\"",
		1,
	)
	_, stderr, err := runAnnotator(t, "kubelet-serving-cert-approver", input, "--validate-source")
	if err == nil {
		t.Fatal("source validator accepted an upstream Checkov suppression")
	}
	if !strings.Contains(stderr, "upstream Checkov suppression checkov.io/skip1") {
		t.Fatalf("stderr did not name the upstream suppression: %q", stderr)
	}
}

func TestSourceValidationRejectsInlineCheckovSuppressions(t *testing.T) {
	t.Parallel()

	input := strings.Replace(
		bundleFixture("certificates:kubelet-serving-cert-approver", "kubelet-serving-cert-approver"),
		"    owner: platform",
		"    owner: platform # checkov:skip=CKV_SECRET_6:upstream suppression",
		1,
	)
	_, stderr, err := runAnnotator(t, "kubelet-serving-cert-approver", input, "--validate-source")
	if err == nil {
		t.Fatal("source validator accepted an inline upstream Checkov suppression")
	}
	if !strings.Contains(stderr, "inline Checkov suppression") {
		t.Fatalf("stderr did not name the inline upstream suppression: %q", stderr)
	}
}

func TestSourceValidationRejectsCheckovSuppressionsInBlockScalars(t *testing.T) {
	t.Parallel()

	input := strings.Replace(
		bundleFixture("certificates:kubelet-serving-cert-approver", "kubelet-serving-cert-approver"),
		"    owner: platform",
		"    owner: platform\ndata:\n  embedded.yaml: |\n    password: value # checkov:skip=CKV_SECRET_6:upstream suppression",
		1,
	)
	_, stderr, err := runAnnotator(t, "kubelet-serving-cert-approver", input, "--validate-source")
	if err == nil {
		t.Fatal("source validator accepted a Checkov suppression inside a block scalar")
	}
	if !strings.Contains(stderr, "inline Checkov suppression") {
		t.Fatalf("stderr did not name the block-scalar suppression: %q", stderr)
	}
}

func TestSourceValidationRejectsWorkloadOutsideProtectedNamespace(t *testing.T) {
	t.Parallel()

	input := strings.Replace(
		bundleFixture("certificates:kubelet-serving-cert-approver", "kubelet-serving-cert-approver"),
		"  name: kubelet-serving-cert-approver\n  annotations:",
		"  name: kubelet-serving-cert-approver\n  namespace: other\n  annotations:",
		1,
	)
	_, stderr, err := runAnnotator(t, "kubelet-serving-cert-approver", input, "--validate-source")
	if err == nil {
		t.Fatal("source validator accepted a workload outside the protected namespace")
	}
	if !strings.Contains(stderr, "Deployment/kubelet-serving-cert-approver uses namespace other, want kubelet-serving-cert-approver") {
		t.Fatalf("stderr did not name the unprotected workload namespace: %q", stderr)
	}
}

func TestSourceValidationRejectsWorkloadWithoutMetadata(t *testing.T) {
	t.Parallel()

	input := `apiVersion: apps/v1
kind: Deployment
spec: {}
`
	_, stderr, err := runAnnotator(t, "kubelet-serving-cert-approver", input, "--validate-source")
	if err == nil {
		t.Fatal("source validator accepted a workload without metadata")
	}
	if !strings.Contains(stderr, "Deployment metadata is missing") {
		t.Fatalf("stderr did not name the missing workload metadata: %q", stderr)
	}
}

func TestSourceValidationRejectsYAMLAliases(t *testing.T) {
	t.Parallel()

	input := `apiVersion: apps/v1
kindAnchor: &workload Deployment
kind: *workload
metadata:
  name: aliased-workload
  namespace: other
spec: {}
`
	_, stderr, err := runAnnotator(t, "kubelet-serving-cert-approver", input, "--validate-source")
	if err == nil {
		t.Fatal("source validator accepted a workload kind hidden behind a YAML alias")
	}
	if !strings.Contains(stderr, "YAML alias") {
		t.Fatalf("stderr did not name the YAML alias: %q", stderr)
	}
}

func TestSourceValidationRejectsYAMLMergeSuppression(t *testing.T) {
	t.Parallel()

	input := `apiVersion: v1
kind: ConfigMap
metadata:
  name: merged-suppression
  annotations:
    <<: &suppression
      checkov.io/skip1: CKV_K8S_99=upstream suppression
`
	_, stderr, err := runAnnotator(t, "kubelet-serving-cert-approver", input, "--validate-source")
	if err == nil {
		t.Fatal("source validator accepted a Checkov suppression inherited through a YAML merge")
	}
	if !strings.Contains(stderr, "YAML merge key") {
		t.Fatalf("stderr did not name the YAML merge key: %q", stderr)
	}
}

func TestSourceValidationRejectsDuplicateYAMLMappingKeys(t *testing.T) {
	t.Parallel()

	tests := map[string]string{
		"kind": `apiVersion: v1
kind: ConfigMap
kind: Deployment
metadata:
  name: ambiguous-kind
  namespace: other
`,
		"metadata": `apiVersion: v1
kind: ConfigMap
metadata:
  name: first
metadata:
  name: second
  annotations:
    checkov.io/skip1: CKV_K8S_99=upstream suppression
`,
	}
	for name, input := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, stderr, err := runAnnotator(t, "kubelet-serving-cert-approver", input, "--validate-source")
			if err == nil {
				t.Fatal("source validator accepted duplicate YAML mapping keys")
			}
			if !strings.Contains(stderr, "duplicate YAML mapping key") {
				t.Fatalf("stderr did not name the duplicate YAML mapping key: %q", stderr)
			}
		})
	}
}

func TestSourceValidationRejectsNestedListWorkloadOutsideProtectedNamespace(t *testing.T) {
	t.Parallel()

	for _, listKind := range []string{"List", "DeploymentList"} {
		t.Run(listKind, func(t *testing.T) {
			t.Parallel()
			input := `apiVersion: v1
kind: ` + listKind + `
items:
- apiVersion: apps/v1
  kind: Deployment
  metadata:
    name: nested-operator
    namespace: other
`
			_, stderr, err := runAnnotator(t, "kubelet-serving-cert-approver", input, "--validate-source")
			if err == nil {
				t.Fatal("source validator accepted a nested workload outside the protected namespace")
			}
			if !strings.Contains(stderr, "Deployment/nested-operator uses namespace other, want kubelet-serving-cert-approver") {
				t.Fatalf("stderr did not name the unprotected nested workload namespace: %q", stderr)
			}
		})
	}
}

func TestAnnotatedValidationAcceptsOnlyConfiguredDispositions(t *testing.T) {
	t.Parallel()

	input := certApproverBundleFixture()
	annotated, err := annotateBundle(input, bundleTargets["kubelet-serving-cert-approver"])
	if err != nil {
		t.Fatalf("annotate fixture: %v", err)
	}
	if err := validateAnnotatedBundle([]byte(annotated), bundleTargets["kubelet-serving-cert-approver"]); err != nil {
		t.Fatalf("configured dispositions were rejected: %v", err)
	}
}

func TestPinnedSourceValidationAcceptsAnnotatedExactSource(t *testing.T) {
	t.Parallel()

	input := certApproverBundleFixture()
	annotated, err := annotateBundle(input, bundleTargets["kubelet-serving-cert-approver"])
	if err != nil {
		t.Fatalf("annotate fixture: %v", err)
	}
	expectedSHA256 := fmt.Sprintf("%x", sha256.Sum256([]byte(input)))
	if err := validatePinnedSource(
		[]byte(annotated),
		bundleTargets["kubelet-serving-cert-approver"],
		expectedSHA256,
		"v0.12.1",
	); err != nil {
		t.Fatalf("exact pinned source was rejected: %v", err)
	}
}

func TestPinnedSourceStrippingPreservesMetadataComment(t *testing.T) {
	t.Parallel()

	input := strings.Replace(
		bundleFixture("certificates:kubelet-serving-cert-approver", "kubelet-serving-cert-approver"),
		"kind: ClusterRole\nmetadata:\n  name:",
		"kind: ClusterRole\nmetadata:\n  # upstream metadata comment\n  name:",
		1,
	)
	annotated, err := annotateBundle(input, bundleTargets["kubelet-serving-cert-approver"])
	if err != nil {
		t.Fatalf("annotate fixture: %v", err)
	}
	stripped, err := stripConfiguredDispositions(annotated, bundleTargets["kubelet-serving-cert-approver"])
	if err != nil {
		t.Fatalf("strip configured dispositions: %v", err)
	}
	if stripped != input {
		t.Fatalf("stripped source did not preserve the exact commented metadata:\n%s", stripped)
	}
}

func TestPinnedSourceValidationBindsOperatorImageVersion(t *testing.T) {
	t.Parallel()

	input := certApproverBundleFixture()
	if err := validateOperatorImageVersion([]byte(input), bundleTargets["kubelet-serving-cert-approver"], "v0.12.1"); err != nil {
		t.Fatalf("matching release version was rejected: %v", err)
	}
	if err := validateOperatorImageVersion([]byte(input), bundleTargets["kubelet-serving-cert-approver"], "v0.12.2"); err == nil {
		t.Fatal("operator-image validator accepted a mismatched release version")
	} else if !strings.Contains(err.Error(), "operator image") {
		t.Fatalf("error did not name the mismatched operator image: %v", err)
	}
}

func TestPinnedSourceValidationSupportsTargetsNestedInList(t *testing.T) {
	t.Parallel()

	input := `apiVersion: v1
kind: List
items:
- apiVersion: rbac.authorization.k8s.io/v1
  kind: ClusterRole
  metadata:
    name: certificates:kubelet-serving-cert-approver
  rules: []
- apiVersion: rbac.authorization.k8s.io/v1
  kind: RoleBinding
  metadata:
    name: events:kubelet-serving-cert-approver
    namespace: default
- apiVersion: apps/v1
  kind: Deployment
  metadata:
    name: kubelet-serving-cert-approver
    namespace: kubelet-serving-cert-approver
  spec:
    template:
      spec:
        containers:
        - name: kubelet-serving-cert-approver
          image: ghcr.io/alex1989hu/kubelet-serving-cert-approver:v0.12.1
`
	annotated, err := annotateBundle(input, bundleTargets["kubelet-serving-cert-approver"])
	if err != nil {
		t.Fatalf("annotate List fixture: %v", err)
	}
	expectedSHA256 := fmt.Sprintf("%x", sha256.Sum256([]byte(input)))
	if err := validatePinnedSource(
		[]byte(annotated),
		bundleTargets["kubelet-serving-cert-approver"],
		expectedSHA256,
		"v0.12.1",
	); err != nil {
		t.Fatalf("nested List targets did not validate as pinned source: %v", err)
	}
}

func TestAnnotatorInsertsAfterNestedListBlockScalarAnnotations(t *testing.T) {
	t.Parallel()

	input := `apiVersion: v1
kind: List
items:
- apiVersion: rbac.authorization.k8s.io/v1
  kind: ClusterRole
  metadata:
    name: certificates:kubelet-serving-cert-approver
    annotations:
      release-note: |
        first line
        second line
  rules: []
- apiVersion: rbac.authorization.k8s.io/v1
  kind: RoleBinding
  metadata:
    name: events:kubelet-serving-cert-approver
    namespace: default
- apiVersion: apps/v1
  kind: Deployment
  metadata:
    name: kubelet-serving-cert-approver
    namespace: kubelet-serving-cert-approver
  spec:
    template:
      spec:
        containers:
        - name: kubelet-serving-cert-approver
          image: ghcr.io/alex1989hu/kubelet-serving-cert-approver:v0.12.1
`
	output, err := annotateBundle(input, bundleTargets["kubelet-serving-cert-approver"])
	if err != nil {
		t.Fatalf("annotate List block-scalar fixture: %v", err)
	}
	if !strings.Contains(
		output,
		"      release-note: |\n        first line\n        second line\n      checkov.io/skip1:",
	) {
		t.Fatalf("disposition was not inserted after the complete block scalar:\n%s", output)
	}
	if err := validateAnnotatedBundle([]byte(output), bundleTargets["kubelet-serving-cert-approver"]); err != nil {
		t.Fatalf("annotated List block-scalar fixture is invalid: %v", err)
	}
}

func TestPinnedSourceValidationRejectsNonAnnotationChange(t *testing.T) {
	t.Parallel()

	input := certApproverBundleFixture()
	annotated, err := annotateBundle(input, bundleTargets["kubelet-serving-cert-approver"])
	if err != nil {
		t.Fatalf("annotate fixture: %v", err)
	}
	expectedSHA256 := fmt.Sprintf("%x", sha256.Sum256([]byte(input)))
	annotated = strings.Replace(
		annotated,
		"ghcr.io/alex1989hu/kubelet-serving-cert-approver:v0.12.1",
		"ghcr.io/alex1989hu/kubelet-serving-cert-approver:v9.99.0",
		1,
	)
	if err := validatePinnedSource(
		[]byte(annotated),
		bundleTargets["kubelet-serving-cert-approver"],
		expectedSHA256,
		"v0.12.1",
	); err == nil {
		t.Fatal("pinned-source validator accepted a non-annotation bundle change")
	} else if !strings.Contains(err.Error(), "source SHA-256") {
		t.Fatalf("error did not name the pinned source digest: %v", err)
	}
}

func TestAnnotatedValidationRejectsSuppressionOnUnrelatedResource(t *testing.T) {
	t.Parallel()

	input := bundleFixture("certificates:kubelet-serving-cert-approver", "kubelet-serving-cert-approver")
	annotated, err := annotateBundle(input, bundleTargets["kubelet-serving-cert-approver"])
	if err != nil {
		t.Fatalf("annotate fixture: %v", err)
	}
	annotated = strings.Replace(
		annotated,
		"    owner: platform",
		"    owner: platform\n    checkov.io/skip1: \"CKV_K8S_99=unreviewed\"",
		1,
	)
	if err := validateAnnotatedBundle([]byte(annotated), bundleTargets["kubelet-serving-cert-approver"]); err == nil {
		t.Fatal("committed-bundle validator accepted a suppression on an unrelated resource")
	} else if !strings.Contains(err.Error(), "unexpected Checkov disposition") {
		t.Fatalf("error did not name the unexpected disposition: %v", err)
	}
}

func TestAnnotatedValidationRejectsChangedDisposition(t *testing.T) {
	t.Parallel()

	input := bundleFixture("certificates:kubelet-serving-cert-approver", "kubelet-serving-cert-approver")
	annotated, err := annotateBundle(input, bundleTargets["kubelet-serving-cert-approver"])
	if err != nil {
		t.Fatalf("annotate fixture: %v", err)
	}
	annotated = strings.Replace(annotated, bundleTargets["kubelet-serving-cert-approver"][0].reason, "different reason", 1)
	if err := validateAnnotatedBundle([]byte(annotated), bundleTargets["kubelet-serving-cert-approver"]); err == nil {
		t.Fatal("committed-bundle validator accepted a changed disposition")
	} else if !strings.Contains(err.Error(), "does not match the configured disposition") {
		t.Fatalf("error did not name the changed disposition: %v", err)
	}
}

func TestAnnotatorRejectsUnknownBundle(t *testing.T) {
	t.Parallel()

	_, stderr, err := runAnnotator(t, "other", bundleFixture("role", "deployment"))
	if err == nil {
		t.Fatal("annotator accepted an unknown bundle")
	}
	if !strings.Contains(stderr, "unsupported bundle") {
		t.Fatalf("stderr did not explain the rejected bundle: %q", stderr)
	}
}
