package main

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	policiesv1beta1 "github.com/kyverno/api/api/policies.kyverno.io/v1beta1"
	"golang.org/x/mod/modfile"
	"golang.org/x/mod/semver"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

// otlpRetryAdvisory is the one ignored advisory that govulncheck cannot name: the
// Go database has no record of it yet. See platform#9088.
const otlpRetryAdvisory = "GHSA-fjhj-hvgg-j937"

var (
	osvIgnoredID     = regexp.MustCompile(`^id = "([A-Z]+-[0-9]{4}-[0-9]+|GHSA(?:-[0-9a-z]{4}){3})"$`)
	osvIgnoredReason = regexp.MustCompile(`^reason = "[^"\\]+"$`)
)

// osvIgnoredIDs reads osv-scanner.toml line by line and accepts only comments
// and [[IgnoredVulns]] tables holding exactly one id and one reason. Any other
// line, such as a [[PackageOverrides]] table, a single-quoted id or a trailing
// comment, could make osv-scanner ignore more than the listed IDs, so it fails
// the test instead of being skipped.
func osvIgnoredIDs(t *testing.T, data string) []string {
	t.Helper()
	var ids []string
	idsInTable, reasonsInTable, inTable := 0, 0, false
	closeTable := func() {
		if inTable && (idsInTable != 1 || reasonsInTable != 1) {
			t.Fatalf("osv-scanner.toml: each [[IgnoredVulns]] table needs exactly one id and one reason")
		}
		idsInTable, reasonsInTable = 0, 0
	}
	for number, line := range strings.Split(data, "\n") {
		switch {
		case line == "" || strings.HasPrefix(line, "#"):
		case line == "[[IgnoredVulns]]":
			closeTable()
			inTable = true
		case inTable && osvIgnoredID.MatchString(line):
			ids = append(ids, osvIgnoredID.FindStringSubmatch(line)[1])
			idsInTable++
		case inTable && osvIgnoredReason.MatchString(line):
			reasonsInTable++
		default:
			t.Fatalf("osv-scanner.toml line %d is not a reviewed ignore entry: %q", number+1, line)
		}
	}
	closeTable()
	return ids
}

// readOptional returns a file's contents, or nothing when the file is absent.
func readOptional(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(name)
	if os.IsNotExist(err) {
		return ""
	} else if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// These acceptances adjudicate overbroad database ranges, not an unpatched
// runtime. A dependency update must re-read the upstream ranges before carrying
// them forward. Removing the acceptances after database correction is allowed.
// govulncheck and osv-scanner each read their own list, so both must name the
// same advisories, apart from otlpRetryAdvisory.
func TestAdvisoryAcceptancePinsReviewedRelease(t *testing.T) {
	var accepted, ignored []string
	for _, line := range strings.Split(readOptional(t, ".govulncheck-allow.txt"), "\n") {
		line, _, _ = strings.Cut(line, "#")
		accepted = append(accepted, strings.Fields(line)...)
	}
	ignored = osvIgnoredIDs(t, readOptional(t, "osv-scanner.toml"))
	ignored = slices.DeleteFunc(ignored, func(id string) bool { return id == otlpRetryAdvisory })
	slices.Sort(accepted)
	slices.Sort(ignored)
	if !slices.Equal(accepted, ignored) {
		t.Fatalf("osv-scanner.toml ignores %v but .govulncheck-allow.txt accepts %v", ignored, accepted)
	}
	if len(accepted) == 0 {
		return
	}
	data, err := os.ReadFile("go.mod")
	if err != nil {
		t.Fatal(err)
	}
	m, err := modfile.Parse("go.mod", data, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range m.Replace {
		if r.Old.Path == "github.com/kyverno/kyverno" {
			t.Fatal("re-read advisory ranges before replacing the reviewed Kyverno release")
		}
	}
	for _, r := range m.Require {
		if r.Mod.Path == "github.com/kyverno/kyverno" && r.Mod.Version == "v1.19.2" {
			return
		}
	}
	t.Fatal("re-read advisory ranges before carrying the acceptances to another Kyverno release; see platform#5154")
}

// The database lists every otlptrace version for this advisory, but only releases
// before 1.3.0 hold the faulty code. It moved to the exporters, which are patched
// in 1.48.0, and an ignored ID covers them too. So no OTLP module may be older.
func TestOTLPRetryAdvisoryStaysPatched(t *testing.T) {
	if !slices.Contains(osvIgnoredIDs(t, readOptional(t, "osv-scanner.toml")), otlpRetryAdvisory) {
		return
	}
	data, err := os.ReadFile("go.mod")
	if err != nil {
		t.Fatal(err)
	}
	m, err := modfile.Parse("go.mod", data, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range m.Replace {
		if strings.HasPrefix(r.Old.Path, "go.opentelemetry.io/otel/exporters/otlp/") {
			t.Fatalf("remove the %s acceptance before replacing %s", otlpRetryAdvisory, r.Old.Path)
		}
	}
	for _, r := range m.Require {
		if strings.HasPrefix(r.Mod.Path, "go.opentelemetry.io/otel/exporters/otlp/") && semver.Compare(r.Mod.Version, "v1.48.0") < 0 {
			t.Fatalf("%s %s is affected by %s", r.Mod.Path, r.Mod.Version, otlpRetryAdvisory)
		}
	}
}

func TestAdapterPreservesOldObjectAndSubresource(t *testing.T) {
	var policy policiesv1beta1.ValidatingPolicy
	if err := yaml.UnmarshalStrict([]byte(`apiVersion: policies.kyverno.io/v1
kind: ValidatingPolicy
metadata: {name: adapter-control}
spec:
  validationActions: [Deny]
  matchConstraints:
    resourceRules:
      - apiGroups: [kro.run]
        apiVersions: [v1alpha1]
        operations: [UPDATE]
        resources: [webapps/status]
  validations:
    - expression: "object.spec == oldObject.spec && request.subResource == 'status'"
      message: distinct updates are denied
`), &policy); err != nil {
		t.Fatal(err)
	}
	policies := map[string]*policiesv1beta1.ValidatingPolicy{"adapter-control": &policy}
	old := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kro.run/v1alpha1", "kind": "WebApp",
		"metadata": map[string]any{"name": "fixture", "namespace": "fixture"}, "spec": map[string]any{"value": "before"},
	}}
	changed := old.DeepCopy()
	changed.Object["spec"] = map[string]any{"value": "after"}
	f := fixture{Label: "distinct update", Policy: "adapter-control", Actor: "fixture", Object: changed, OldObject: old, Operation: "UPDATE", Subresource: "status", Expected: "fail"}
	if err := evaluate(f, policies); err != nil {
		t.Fatal(err)
	}
	f.Object, f.Expected = old.DeepCopy(), "pass"
	if err := evaluate(f, policies); err != nil {
		t.Fatal(err)
	}
	f.Subresource = ""
	if err := evaluate(f, policies); err == nil {
		t.Fatal("a non-matching policy must not count as an evaluated control")
	}
	f.Subresource, f.OldObject = "status", nil
	if err := evaluate(f, policies); err == nil {
		t.Fatal("an UPDATE without its old object must be refused")
	}
}

func TestAdapterMatchesBatchWorkloads(t *testing.T) {
	var policy policiesv1beta1.ValidatingPolicy
	if err := yaml.UnmarshalStrict([]byte(`apiVersion: policies.kyverno.io/v1
kind: ValidatingPolicy
metadata: {name: batch-control}
spec:
  validationActions: [Deny]
  matchConstraints:
    resourceRules:
      - apiGroups: [batch]
        apiVersions: [v1]
        operations: [CREATE]
        resources: [jobs, cronjobs]
  validations:
    - expression: "object.metadata.name == 'allowed'"
      message: only the positive fixture is admitted
`), &policy); err != nil {
		t.Fatal(err)
	}
	policies := map[string]*policiesv1beta1.ValidatingPolicy{"batch-control": &policy}
	for _, kind := range []string{"Job", "CronJob"} {
		t.Run(kind, func(t *testing.T) {
			object := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "batch/v1", "kind": kind,
				"metadata": map[string]any{"name": "allowed", "namespace": "fixture"},
			}}
			f := fixture{Label: kind, Policy: "batch-control", Actor: "fixture", Object: object, Operation: "CREATE", Expected: "pass"}
			if err := evaluate(f, policies); err != nil {
				t.Fatal(err)
			}
			f.Object.SetName("denied")
			f.Expected = "fail"
			if err := evaluate(f, policies); err != nil {
				t.Fatal(err)
			}
		})
	}
}
