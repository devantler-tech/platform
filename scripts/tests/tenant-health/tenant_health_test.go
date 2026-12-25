// Package tenanthealth_test pins ADR 0019's blast-radius rule (monorepo#5094):
// a tenant's own health never fails the merge-queue deploy, while the
// platform's own workloads stay gated.
package tenanthealth_test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"cel.dev/cel-go/cel"
	"gopkg.in/yaml.v3"
)

// tenantKinds are the Flux kinds a tenant is delivered through.
var tenantKinds = map[string]bool{
	"kustomize.toolkit.fluxcd.io/Kustomization": true,
	"source.toolkit.fluxcd.io/OCIRepository":    true,
	"source.toolkit.fluxcd.io/GitRepository":    true,
}

func root() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Clean(filepath.Join(filepath.Dir(file), "../../.."))
}

func render(t *testing.T, path string) []map[string]any {
	t.Helper()
	out, err := exec.Command("kubectl", "kustomize", filepath.Join(root(), path)).CombinedOutput()
	if err != nil {
		t.Fatalf("%s must render: %v: %s", path, err, out)
	}
	decoder := yaml.NewDecoder(bytes.NewReader(out))
	var result []map[string]any
	for {
		var object map[string]any
		if err := decoder.Decode(&object); errors.Is(err, io.EOF) {
			return result
		} else if err != nil {
			t.Fatal(err)
		}
		if object != nil {
			result = append(result, object)
		}
	}
}

func group(apiVersion any) string {
	value, _ := apiVersion.(string)
	if index := bytes.IndexByte([]byte(value), '/'); index >= 0 {
		return value[:index]
	}
	return ""
}

func tenantStage(t *testing.T, name string) map[string]any {
	t.Helper()
	for _, object := range render(t, "k8s/clusters/prod") {
		metadata, _ := object["metadata"].(map[string]any)
		if object["kind"] == "Kustomization" && metadata["name"] == name {
			spec, _ := object["spec"].(map[string]any)
			return spec
		}
	}
	t.Fatalf("prod must render the %s Kustomization", name)
	return nil
}

func onTenantStages(t *testing.T, run func(*testing.T, map[string]any)) {
	t.Helper()
	for _, name := range []string{"apps", "infrastructure-tenants"} {
		t.Run(name, func(t *testing.T) { run(t, tenantStage(t, name)) })
	}
}

func tenantStageResources(t *testing.T, spec map[string]any) []map[string]any {
	t.Helper()
	path, _ := spec["path"].(string)
	if !filepath.IsLocal(path) {
		t.Fatalf("tenant stage must declare a repository-relative path, got %q", path)
	}
	return render(t, filepath.Join("k8s", path))
}

type infrastructureCredential struct {
	apiGroup, kind, namespace, name string
}

func TestInfrastructureTenantCredentialsMustReconcile(t *testing.T) {
	testInfrastructureCredentials(t, "infrastructure-tenants", []infrastructureCredential{
		{"external-secrets.io", "SecretStore", "anthropic", "openbao"},
		{"external-secrets.io", "SecretStore", "aws", "openbao"},
		{"external-secrets.io", "SecretStore", "cloudflare", "openbao"},
		{"external-secrets.io", "SecretStore", "healthchecks", "openbao"},
		{"external-secrets.io", "SecretStore", "unifi", "openbao"},
		{"external-secrets.io", "ExternalSecret", "anthropic", "anthropic-federation"},
		{"external-secrets.io", "ExternalSecret", "cloudflare", "cloudflare-provider-token"},
		{"external-secrets.io", "ExternalSecret", "cloudflare", "cloudflare-tenant-variables"},
		{"external-secrets.io", "ExternalSecret", "healthchecks", "healthchecks-credentials"},
		{"external-secrets.io", "PushSecret", "aws", "email-smtp-credentials"},
		{"kubernetes.vault.m.upbound.io", "AuthBackendRole", "openbao", "anthropic"},
		{"kubernetes.vault.m.upbound.io", "AuthBackendRole", "openbao", "cloudflare"},
		{"kubernetes.vault.m.upbound.io", "AuthBackendRole", "openbao", "healthchecks"},
		{"vault.vault.m.upbound.io", "Policy", "openbao", "infra-anthropic-readonly"},
		{"vault.vault.m.upbound.io", "Policy", "openbao", "infra-cloudflare-readonly"},
		{"vault.vault.m.upbound.io", "Policy", "openbao", "infra-healthchecks-readonly"},
	})
}

// Only the model proxy's Anthropic IDs may wait without failing a stage. After a
// rebuild the provider signs in only after a manual step in the Claude Console,
// and the stage that reads the IDs runs before the one that writes them.
func TestOnlyTheModelProxyIDsMayWaitForTheirSource(t *testing.T) {
	for _, check := range []struct{ stage, kind, exempt string }{
		{"infrastructure", "ExternalSecret", "kagent-credentials/anthropic-federation"},
		{"infrastructure-tenants", "PushSecret", "anthropic/model-proxy-anthropic-federation"},
	} {
		t.Run(check.stage, func(t *testing.T) {
			spec := tenantStage(t, check.stage)
			found := false
			for _, object := range tenantStageResources(t, spec) {
				if object["kind"] != check.kind {
					continue
				}
				metadata, _ := object["metadata"].(map[string]any)
				name := fmt.Sprintf("%v/%v", metadata["namespace"], metadata["name"])
				want := "InProgress"
				if name == check.exempt {
					want, found = "Current", true
				}
				object["status"] = map[string]any{
					"conditions": []any{map[string]any{"type": "Ready", "status": "False"}},
				}
				if result := healthOf(t, spec, "external-secrets.io", check.kind, object); result != want {
					t.Errorf("%s %s with Ready=False: got %s, want %s", check.kind, name, result, want)
				}
			}
			if !found {
				t.Fatalf("the stage must render %s %s", check.kind, check.exempt)
			}
		})
	}
}

// AWS might refuse the witness trial's sign-in provider while the trial's public
// address is off, and nothing in production uses the trial (platform#6395). Only its
// three objects may wait. Every other AWS identity still holds the stage.
func TestOnlyTheWitnessTrialIdentityMayWaitForAWS(t *testing.T) {
	spec := tenantStage(t, "infrastructure-tenants")
	exempt := map[string]bool{
		"OpenIDConnectProvider/world-at-ruin-witness-trial": true,
		"Role/world-at-ruin-witness-trial-custodian":        true,
		"Role/world-at-ruin-witness-trial-lifecycle":        true,
	}
	waiting, gated := 0, 0
	for _, object := range tenantStageResources(t, spec) {
		kind, _ := object["kind"].(string)
		if group(object["apiVersion"]) != "iam.aws.m.upbound.io" || (kind != "OpenIDConnectProvider" && kind != "Role") {
			continue
		}
		metadata, _ := object["metadata"].(map[string]any)
		name := fmt.Sprintf("%s/%v", kind, metadata["name"])
		want := "InProgress"
		if exempt[name] {
			want = "Current"
			waiting++
		} else {
			gated++
		}
		object["status"] = map[string]any{
			"conditions": []any{map[string]any{"type": "Ready", "status": "False"}},
		}
		if result := healthOf(t, spec, "iam.aws.m.upbound.io", kind, object); result != want {
			t.Errorf("%s with Ready=False: got %s, want %s", name, result, want)
		}
	}
	if waiting != len(exempt) || gated == 0 {
		t.Fatalf("checked %d exempt and %d gated identities, want %d and at least one", waiting, gated, len(exempt))
	}
}

func TestPlatformServiceAccessMustReconcile(t *testing.T) {
	testInfrastructureCredentials(t, "infrastructure-services", []infrastructureCredential{
		{"external-secrets.io", "ExternalSecret", "umami", "umami-provider-credentials"},
		{"kubernetes.vault.m.upbound.io", "AuthBackendRole", "openbao", "email-drift-check"},
		{"kubernetes.vault.m.upbound.io", "AuthBackendRole", "openbao", "email-storage"},
		{"vault.vault.m.upbound.io", "Policy", "openbao", "infra-email-aliases-readonly"},
		{"vault.vault.m.upbound.io", "Policy", "openbao", "infra-email-drift-readonly"},
		{"vault.vault.m.upbound.io", "Policy", "openbao", "infra-email-storage-readonly"},
	})
}

func TestInfrastructureTenantOwnership(t *testing.T) {
	tenantObjects := tenantStageResources(t, tenantStage(t, "infrastructure-tenants"))
	tenantProviderConfigs := 0
	for _, object := range tenantObjects {
		metadata, _ := object["metadata"].(map[string]any)
		name, _ := metadata["name"].(string)
		namespace, _ := metadata["namespace"].(string)
		if namespace == "umami" || namespace == "private-mail" || name == "cluster-heartbeat" {
			t.Errorf("tenant stage must not own platform service object %s/%s", namespace, name)
		}
		if namespace != "openbao" {
			continue
		}
		switch object["kind"] {
		case "ProviderConfig":
			tenantProviderConfigs++
			if name != "infrastructure-tenants" {
				t.Errorf("tenant stage must own a tenant-specific ProviderConfig, got %s", name)
			}
		case "AuthBackendRole", "Policy":
			spec, _ := object["spec"].(map[string]any)
			reference, _ := spec["providerConfigRef"].(map[string]any)
			if reference["name"] != "infrastructure-tenants" {
				t.Errorf("tenant access %s must use the tenant ProviderConfig", name)
			}
		default:
			t.Errorf("tenant stage must not own shared OpenBao object %s/%s", object["kind"], name)
		}
	}
	if tenantProviderConfigs != 1 {
		t.Errorf("tenant stage must render one OpenBao ProviderConfig, got %d", tenantProviderConfigs)
	}
}

func testInfrastructureCredentials(t *testing.T, stage string, checks []infrastructureCredential) {
	t.Helper()
	spec := tenantStage(t, stage)
	resources := tenantStageResources(t, spec)
	for _, check := range checks {
		t.Run(check.kind+"/"+check.namespace+"/"+check.name, func(t *testing.T) {
			for _, object := range resources {
				metadata, _ := object["metadata"].(map[string]any)
				if group(object["apiVersion"]) != check.apiGroup || object["kind"] != check.kind ||
					metadata["namespace"] != check.namespace || metadata["name"] != check.name {
					continue
				}
				pending := map[string]any{"metadata": metadata, "status": map[string]any{}}
				if result := healthOf(t, spec, check.apiGroup, check.kind, pending); result != "InProgress" {
					t.Errorf("before the controller reports status: got %s, want InProgress", result)
				}
				unready := map[string]any{"metadata": metadata, "status": map[string]any{
					"conditions": []any{map[string]any{"type": "Ready", "status": "False"}},
				}}
				if result := healthOf(t, spec, check.apiGroup, check.kind, unready); result != "InProgress" {
					t.Errorf("with Ready=False: got %s, want InProgress", result)
				}
				ready := map[string]any{"metadata": metadata, "status": map[string]any{
					"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
				}}
				if result := healthOf(t, spec, check.apiGroup, check.kind, ready); result != "Current" {
					t.Errorf("with Ready=True: got %s, want Current", result)
				}
				return
			}
			t.Fatalf("%s must render this prerequisite", stage)
		})
	}
}

// healthOf evaluates the stage's health expressions for one object the way Flux does:
// inProgress, then failed, then current; the first that holds decides.
func healthOf(t *testing.T, spec map[string]any, apiGroup, kind string, object map[string]any) string {
	t.Helper()
	checks, _ := spec["healthCheckExprs"].([]any)
	for _, item := range checks {
		check, _ := item.(map[string]any)
		if group(check["apiVersion"]) != apiGroup || check["kind"] != kind {
			continue
		}
		for _, stage := range []struct{ key, result string }{{"inProgress", "InProgress"}, {"failed", "Failed"}, {"current", "Current"}} {
			if expression, ok := check[stage.key].(string); ok && evaluate(t, expression, object) {
				return stage.result
			}
		}
		return "InProgress"
	}
	return "kstatus"
}

func evaluate(t *testing.T, expression string, object map[string]any) bool {
	t.Helper()
	env, err := cel.NewEnv(
		cel.Variable("metadata", cel.DynType),
		cel.Variable("spec", cel.DynType),
		cel.Variable("status", cel.DynType),
	)
	if err != nil {
		t.Fatal(err)
	}
	ast, issues := env.Compile(expression)
	if issues.Err() != nil {
		t.Fatal(issues.Err())
	}
	program, err := env.Program(ast)
	if err != nil {
		t.Fatal(err)
	}
	result, _, err := program.Eval(object)
	if err != nil {
		t.Fatal(err)
	}
	value, ok := result.Value().(bool)
	return ok && value
}

const tenantSourceLabel = "platform.devantler.tech/tenant-source"

func fluxObject(labelled bool, ready, stalled string, observed int) map[string]any {
	metadata := map[string]any{"name": "fixture", "namespace": "fixture", "generation": 7}
	if labelled {
		metadata["labels"] = map[string]any{tenantSourceLabel: "true"}
	}
	return map[string]any{
		"metadata": metadata,
		"spec":     map[string]any{},
		"status": map[string]any{
			"observedGeneration": observed,
			"conditions": []any{
				map[string]any{"type": "Ready", "status": ready},
				map[string]any{"type": "Stalled", "status": stalled},
			},
		},
	}
}

func TestFailingTenantDoesNotFailPlatformStages(t *testing.T) {
	onTenantStages(t, func(t *testing.T, spec map[string]any) {
		if spec["wait"] != true {
			t.Fatal("the stage must keep waiting on the platform's own workloads")
		}
		failing := fluxObject(true, "False", "True", 6)
		if got := healthOf(t, spec, "kustomize.toolkit.fluxcd.io", "Kustomization", fluxObject(false, "False", "True", 6)); got != "Current" {
			t.Errorf("a failing tenant Kustomization must count as healthy for the platform stage, got %s", got)
		}
		for _, kind := range []string{"OCIRepository", "GitRepository"} {
			if got := healthOf(t, spec, "source.toolkit.fluxcd.io", kind, failing); got != "Current" {
				t.Errorf("a failing labelled tenant %s must count as healthy for the platform stage, got %s", kind, got)
			}
		}
	})
}

// A platform chart source carries no tenant label and keeps Flux's usual readiness.
func TestPlatformSourcesStayGated(t *testing.T) {
	onTenantStages(t, func(t *testing.T, spec map[string]any) {
		for _, kind := range []string{"OCIRepository", "GitRepository"} {
			for _, tc := range []struct {
				name   string
				object map[string]any
				want   string
			}{
				{"stalled", fluxObject(false, "False", "True", 7), "Failed"},
				{"not yet observed", fluxObject(false, "True", "False", 6), "InProgress"},
				{"failing but retrying", fluxObject(false, "False", "False", 7), "InProgress"},
				{"ready", fluxObject(false, "True", "False", 7), "Current"},
			} {
				if got := healthOf(t, spec, "source.toolkit.fluxcd.io", kind, tc.object); got != tc.want {
					t.Errorf("an unlabelled %s that is %s must be %s for the platform stage, got %s", kind, tc.name, tc.want, got)
				}
			}
		}
	})
}

func TestPlatformReleasesStayGated(t *testing.T) {
	onTenantStages(t, func(t *testing.T, spec map[string]any) {
		checks, _ := spec["healthCheckExprs"].([]any)
		for _, item := range checks {
			check, _ := item.(map[string]any)
			apiGroup := group(check["apiVersion"])
			if apiGroup != "kustomize.toolkit.fluxcd.io" && apiGroup != "source.toolkit.fluxcd.io" && apiGroup != "helm.toolkit.fluxcd.io" {
				continue
			}
			if kind, _ := check["kind"].(string); !tenantKinds[apiGroup+"/"+kind] {
				t.Errorf("only tenant delivery kinds may skip the stage gate; platform HelmReleases and other Flux objects keep theirs, got %s %v", apiGroup, check["kind"])
			}
		}
	})
}

type sourceKey struct{ kind, namespace, name string }

// Every source a tenant Kustomization reads carries the tenant label, and no source a
// platform HelmRelease reads does: the label is what lets a source skip its stage gate.
func TestTenantSourcesAreLabelled(t *testing.T) {
	onTenantStages(t, func(t *testing.T, spec map[string]any) {
		objects := tenantStageResources(t, spec)
		labelled := map[sourceKey]bool{}
		for _, object := range objects {
			if group(object["apiVersion"]) != "source.toolkit.fluxcd.io" {
				continue
			}
			metadata, _ := object["metadata"].(map[string]any)
			labels, _ := metadata["labels"].(map[string]any)
			kind, _ := object["kind"].(string)
			namespace, _ := metadata["namespace"].(string)
			name, _ := metadata["name"].(string)
			labelled[sourceKey{kind, namespace, name}] = labels[tenantSourceLabel] == "true"
		}
		read := map[sourceKey]bool{}
		for _, object := range objects {
			metadata, _ := object["metadata"].(map[string]any)
			namespace, _ := metadata["namespace"].(string)
			spec, _ := object["spec"].(map[string]any)
			switch {
			case group(object["apiVersion"]) == "kustomize.toolkit.fluxcd.io" && object["kind"] == "Kustomization":
				ref, _ := spec["sourceRef"].(map[string]any)
				key := sourceKey{fmt.Sprint(ref["kind"]), namespace, fmt.Sprint(ref["name"])}
				if ns, ok := ref["namespace"].(string); ok {
					key.namespace = ns
				}
				read[key] = true
				if !labelled[key] {
					t.Errorf("tenant Kustomization %s/%v reads %v, which is not a labelled tenant source", namespace, metadata["name"], key)
				}
			case group(object["apiVersion"]) == "helm.toolkit.fluxcd.io" && object["kind"] == "HelmRelease":
				ref, _ := spec["chartRef"].(map[string]any)
				if ref == nil {
					continue
				}
				key := sourceKey{fmt.Sprint(ref["kind"]), namespace, fmt.Sprint(ref["name"])}
				if ns, ok := ref["namespace"].(string); ok {
					key.namespace = ns
				}
				if labelled[key] {
					t.Errorf("platform HelmRelease %s/%v reads %v, which is labelled as a tenant source and would skip the stage gate", namespace, metadata["name"], key)
				}
			}
		}
		for key, isTenant := range labelled {
			if isTenant && !read[key] {
				t.Errorf("%v is labelled as a tenant source but no tenant Kustomization reads it", key)
			}
		}
		if len(read) == 0 {
			t.Fatal("the stage renders no tenant Kustomization; the census proves nothing")
		}
	})
}

// Every Flux Kustomization registered by these stages must be a tenant. A
// nested platform component would silently lose its health gate.
func TestEveryTenantStageKustomizationIsATenant(t *testing.T) {
	onTenantStages(t, func(t *testing.T, spec map[string]any) {
		seen := 0
		for _, object := range tenantStageResources(t, spec) {
			if group(object["apiVersion"]) != "kustomize.toolkit.fluxcd.io" || object["kind"] != "Kustomization" {
				continue
			}
			seen++
			metadata, _ := object["metadata"].(map[string]any)
			annotations, _ := metadata["annotations"].(map[string]any)
			if annotations["ksail.devantler.tech/reconcile-exclude"] != "true" {
				t.Errorf("Kustomization %v/%v is not marked as a tenant (ksail.devantler.tech/reconcile-exclude); a platform component must not hide behind the tenant health rule", metadata["namespace"], metadata["name"])
			}
			if metadata["namespace"] == "flux-system" {
				t.Errorf("Kustomization %v in flux-system is a platform layer, not a tenant", metadata["name"])
			}
		}
		if seen == 0 {
			t.Fatal("the stage renders no tenant Kustomization; the census proves nothing")
		}
	})
}
