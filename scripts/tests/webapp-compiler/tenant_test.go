package compiler_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/testr"
	kroapi "github.com/kubernetes-sigs/kro/api/v1alpha1"
	kroclient "github.com/kubernetes-sigs/kro/pkg/client"
	"github.com/kubernetes-sigs/kro/pkg/features"
	"github.com/kubernetes-sigs/kro/pkg/graph"
	gecompiler "github.com/kubernetes-sigs/kro/pkg/graphengine/compiler"
	krometadata "github.com/kubernetes-sigs/kro/pkg/metadata"
	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

// A tenant follows its own stable releases (ADR 0019): a semver range, stable `X.Y.Z` only,
// signed by its own repository's release workflow on a release tag.
const stableReleases = `^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`
const defaultTenantSubject = `^https://github\.com/devantler-tech/tenant\-fixture/\.github/workflows/cd\.yaml@refs/tags/v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-((0|[1-9][0-9]*)|[0-9]*[A-Za-z-][0-9A-Za-z-]*)(\.((0|[1-9][0-9]*)|[0-9]*[A-Za-z-][0-9A-Za-z-]*))*)?$`

func releaseRef() map[string]interface{} {
	return map[string]interface{}{"semver": ">=0.0.0", "semverFilter": stableReleases}
}

// TestCommittedTenant exercises the actual graph compiler and generated API.
// Desired objects are expression evidence, not Flux or signature verification.
func TestCommittedTenant(t *testing.T) {
	root := os.Getenv("PLATFORM_TEST_ROOT")
	if root == "" || os.Getenv("KUBEBUILDER_ASSETS") == "" || os.Getenv("TENANT_BASE_RGD") == "" {
		t.Fatal("explicit source root, installed Tenant graph and verified API-server assets are required")
	}
	if features.FeatureGate.Enabled(features.CELOmitFunction) {
		t.Fatal("Tenant compilation must use the deployed omission feature gate")
	}
	if features.FeatureGate.Enabled(features.ConservativeCRDComparison) {
		t.Fatal("Tenant upgrades must use the deployed CRD comparison")
	}
	var release map[string]interface{}
	readYAML(t, filepath.Join(root, "k8s/bases/infrastructure/controllers/kro/helm-release.yaml"), &release)
	retain, _, err := unstructured.NestedBool(release, "spec", "values", "config", "featureGates", "DeletionPolicy")
	if err != nil {
		t.Fatal(err)
	}
	featuregatetesting.SetFeatureGateDuringTest(t, features.FeatureGate, features.DeletionPolicy, retain)
	var definition kroapi.ResourceGraphDefinition
	readYAML(t, filepath.Join(root, "k8s/bases/infrastructure/resource-graph-definitions/tenant/resource-graph-definition.yaml"), &definition)
	if definition.APIVersion != "kro.run/v1alpha1" || definition.Kind != "ResourceGraphDefinition" || definition.Name != "tenant.kro.run" {
		t.Fatal("expected the committed Tenant graph")
	}
	var crds []*extv1.CustomResourceDefinition
	for _, fixture := range []struct {
		variable, name, group, version string
		scope                          extv1.ResourceScope
	}{
		{"KRO_GRAPH_CRD", "resourcegraphdefinitions.kro.run", "kro.run", "v1alpha1", extv1.ClusterScoped},
		{"FLUX_OCI_CRD", "ocirepositories.source.toolkit.fluxcd.io", "source.toolkit.fluxcd.io", "v1", extv1.NamespaceScoped},
		{"FLUX_KUSTOMIZATION_CRD", "kustomizations.kustomize.toolkit.fluxcd.io", "kustomize.toolkit.fluxcd.io", "v1", extv1.NamespaceScoped},
		{"EXTERNAL_SECRET_CRD", "externalsecrets.external-secrets.io", "external-secrets.io", "v1", extv1.NamespaceScoped},
	} {
		var crd extv1.CustomResourceDefinition
		readYAML(t, os.Getenv(fixture.variable), &crd)
		if crd.Name != fixture.name || crd.Spec.Group != fixture.group || crd.Spec.Scope != fixture.scope {
			t.Fatalf("wrong actual schema for %s: %s", fixture.variable, crd.Name)
		}
		if !slices.ContainsFunc(crd.Spec.Versions, func(version extv1.CustomResourceDefinitionVersion) bool {
			return version.Name == fixture.version && version.Served && version.Schema != nil && version.Schema.OpenAPIV3Schema != nil
		}) {
			t.Fatalf("actual schema %s does not serve the compiled version %s", fixture.name, fixture.version)
		}
		crds = append(crds, &crd)
	}
	environment := newCompilerEnvironment(t, crds)
	config, err := startCompilerEnvironment(environment)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := environment.Stop(); err != nil {
			t.Error(err)
		}
	})
	config.Timeout = 15 * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	scheme := runtime.NewScheme()
	if err := kroapi.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := extv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	apiClient, err := client.New(config, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	if err := apiClient.Create(ctx, &definition); err != nil {
		t.Fatal(err)
	}
	discover, err := discovery.NewDiscoveryClientForConfig(config)
	if err != nil {
		t.Fatal(err)
	}
	for _, group := range []string{"source.toolkit.fluxcd.io/v1", "kustomize.toolkit.fluxcd.io/v1", "external-secrets.io/v1"} {
		if err := wait.PollUntilContextCancel(ctx, 100*time.Millisecond, true, func(context.Context) (bool, error) {
			paths, err := discover.OpenAPIV3().Paths()
			if err != nil {
				return false, err
			}
			path, ok := paths["apis/"+group]
			if !ok {
				return false, nil
			}
			_, err = path.Schema("application/json")
			return err == nil, err
		}); err != nil {
			t.Fatalf("actual dependency OpenAPI %s: %v", group, err)
		}
	}
	httpClient, err := rest.HTTPClientFor(config)
	if err != nil {
		t.Fatal(err)
	}
	builder, err := graph.NewBuilder(config, httpClient)
	if err != nil {
		t.Fatal(err)
	}
	// The instance controller renders children with the graph-engine compiler.
	engine, err := gecompiler.NewCompiler(config, httpClient)
	if err != nil {
		t.Fatal(err)
	}
	compiled, err := builder.NewResourceGraphDefinition(&definition, graph.Config{MaxCollectionDimensionSize: 5})
	if err != nil {
		t.Fatal(err)
	}
	if err := completeTenant(compiled); err != nil {
		t.Fatal(err)
	}
	t.Run("installed-api-receives-the-change", func(t *testing.T) {
		var base kroapi.ResourceGraphDefinition
		readYAML(t, os.Getenv("TENANT_BASE_RGD"), &base)
		if base.Name != definition.Name {
			t.Fatalf("expected the installed Tenant graph, got %q", base.Name)
		}
		// Default it through the API server exactly as the committed graph was.
		base.Name = "installed." + definition.Name
		if err := apiClient.Create(ctx, &base, client.DryRunAll); err != nil {
			t.Fatalf("default the installed Tenant graph: %v", err)
		}
		installed, err := builder.NewResourceGraphDefinition(&base, graph.Config{MaxCollectionDimensionSize: 5})
		if err != nil {
			t.Fatalf("compile the installed Tenant graph: %v", err)
		}
		if err := uninstalledAPIChange(installed.CRD, compiled.CRD); err != nil {
			t.Fatal(err)
		}
	})
	if err := apiClient.Create(ctx, compiled.CRD); err != nil {
		t.Fatal(err)
	}
	if err := wait.PollUntilContextCancel(ctx, 100*time.Millisecond, true, func(context.Context) (bool, error) {
		resources, err := discover.ServerResourcesForGroupVersion("kro.run/v1alpha1")
		if err != nil {
			return false, err
		}
		for _, resource := range resources.APIResources {
			if resource.Name == "tenants" && resource.Kind == "Tenant" && resource.Namespaced {
				return true, nil
			}
		}
		return false, nil
	}); err != nil {
		t.Fatal(err)
	}
	apiClient, err = client.New(config, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	instance := func(name string, spec map[string]interface{}) *unstructured.Unstructured {
		spec["name"] = "tenant-fixture"
		return &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "kro.run/v1alpha1", "kind": "Tenant",
			"metadata": map[string]interface{}{"name": name, "namespace": "default"}, "spec": spec,
		}}
	}
	admit := func(input *unstructured.Unstructured) error {
		return apiClient.Create(ctx, input, &client.CreateOptions{FieldValidation: "Strict", DryRun: []string{metav1.DryRunAll}})
	}
	t.Run("legacy-sops-input-is-ignored", func(t *testing.T) {
		input := instance("tenant-fixture", map[string]interface{}{"sops": true})
		if err := admit(input); err != nil {
			t.Fatalf("admit the historical Tenant field: %v", err)
		}
		objects, ignored := desiredTenant(t, engine, &definition, input)
		assertTenantChildren(t, objects, ignored, true)
	})
	t.Run("preview-isolated-and-source-only", func(t *testing.T) {
		var prod unstructured.Unstructured
		readYAML(t, filepath.Join(root, "k8s/bases/apps/tenants/business-site/tenant.yaml"), &prod)
		prod.SetNamespace("default")
		if err := admit(&prod); err != nil {
			t.Fatal(err)
		}
		var preview unstructured.Unstructured
		readYAML(t, filepath.Join(root, "k8s/bases/apps/tenants/business-site/practice/tenant.yaml"), &preview)
		preview.SetNamespace("default")
		if err := admit(&preview); err != nil {
			t.Fatal(err)
		}
		previewChildren, _ := desiredTenant(t, engine, &definition, &preview)
		for _, id := range []string{"tenantNamespace", "defaultDeny", "ociRepository"} {
			if previewChildren[id] == nil {
				t.Fatalf("missing child for the committed preview Tenant: %s", id)
			}
		}
		if len(previewChildren) != 3 {
			t.Fatal("the committed preview Tenant must provision only its namespace, default deny and signed source; the platform generates the standard namespace quota")
		}
		assertPreviewSourceVerifier(t, root, previewChildren["ociRepository"])
		productChildren, _ := desiredTenant(t, engine, &definition, &prod)
		if got := krometadata.DeletionPolicyOf(previewChildren["tenantNamespace"]); got != krometadata.DeletionPolicyOrphaned {
			t.Fatalf("the practice namespace must survive its Tenant handoff, got %q", got)
		}
		if got := krometadata.DeletionPolicyOf(productChildren["tenantNamespace"]); got != krometadata.DeletionPolicyDelete {
			t.Fatalf("the production tenant namespace must keep its normal deletion policy, got %q", got)
		}
		input := preview.DeepCopy()
		// Even an admitted object that asks for these capabilities must render only
		// the isolated source. The admission policy also rejects those requests.
		for _, field := range [][]string{{"source", "reconcileApplication"}, {"externalDns"}, {"webApp"}, {"resourceQuota", "enabled"}} {
			if err := unstructured.SetNestedField(input.Object, true, append([]string{"spec"}, field...)...); err != nil {
				t.Fatal(err)
			}
		}
		if err := admit(input); err != nil {
			t.Fatal(err)
		}
		children, _ := desiredTenant(t, engine, &definition, input)
		namespace := children["tenantNamespace"]
		if namespace == nil || namespace.GetName() != "business-site-dev" {
			t.Fatalf("preview and production share a namespace: %v", namespace)
		}
		for id, child := range children {
			switch id {
			case "tenantNamespace":
				continue
			case "defaultDeny", "resourceQuota", "limitRange", "ociRepository":
				if child.GetNamespace() != namespace.GetName() {
					t.Fatalf("preview child %s left the preview namespace", id)
				}
			default:
				t.Fatalf("source-only preview rendered %s", id)
			}
		}
		for _, id := range []string{"defaultDeny", "resourceQuota", "ociRepository"} {
			if children[id] == nil {
				t.Fatalf("missing preview child %s", id)
			}
		}
		for _, field := range []string{"url", "ref", "verify"} {
			production, present, err := unstructured.NestedFieldNoCopy(productChildren["ociRepository"].Object, "spec", field)
			value, found, valueErr := unstructured.NestedFieldNoCopy(children["ociRepository"].Object, "spec", field)
			if err != nil || valueErr != nil || !present || !found || !reflect.DeepEqual(production, value) {
				t.Fatalf("preview changed the signed release source %s", field)
			}
		}
	})
	// The tenant name is also the repository the release signature must come from,
	// so the graph validates it as a DNS label itself (#6306) rather than relying on
	// the Namespace it later names.
	t.Run("tenant-name-is-a-dns-label", func(t *testing.T) {
		for name, valid := range map[string]bool{
			"tenant-fixture":        true,
			"a":                     true,
			"0tenant":               true,
			strings.Repeat("a", 63): true,
			strings.Repeat("a", 64): false,
			"Tenant-Fixture":        false,
			"tenant.fixture":        false,
			"tenant_fixture":        false,
			"-tenant":               false,
			"tenant-":               false,
			"":                      false,
		} {
			input := instance("name-check", map[string]interface{}{})
			if err := unstructured.SetNestedField(input.Object, name, "spec", "name"); err != nil {
				t.Fatal(err)
			}
			err := admit(input)
			if valid && err != nil {
				t.Fatalf("tenant name %q must be admitted: %v", name, err)
			}
			if !valid && (!apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "spec.name")) {
				t.Fatalf("tenant name %q must be refused by the graph's name rule: %v", name, err)
			}
		}
	})
	t.Run("omitted-source", func(t *testing.T) {
		input := instance("default-fixture", map[string]interface{}{})
		if err := admit(input); err != nil {
			t.Fatal(err)
		}
		objects, ignored := desiredTenant(t, engine, &definition, input)
		assertTenantChildren(t, objects, ignored, true)
		source := objects["ociRepository"]
		ref, _, _ := unstructured.NestedMap(source.Object, "spec", "ref")
		if !reflect.DeepEqual(ref, releaseRef()) {
			t.Fatalf("omitted source must follow every stable release: %v", ref)
		}
		assertTenantIdentity(t, source, defaultTenantSubject)
		assertDefaultSubjectRefusesSharedPublishers(t, source)
		assertDefaultSubjectTrustsOnlyOwnRelease(t, source, "tenant-fixture")
		writeTenantFixture(t, "default", objects)
	})
	// A project can exist before its first release: with its application off it has
	// no source either, which could never become ready (#7926).
	t.Run("application-off-has-no-source", func(t *testing.T) {
		input := instance("application-off-fixture", map[string]interface{}{
			"source": map[string]interface{}{"reconcileApplication": false},
		})
		if err := admit(input); err != nil {
			t.Fatalf("a Tenant with its application off must be admitted: %v", err)
		}
		objects, ignored := desiredTenant(t, engine, &definition, input)
		assertTenantChildren(t, objects, ignored, false)
		t.Run("controller-ownership", func(t *testing.T) {
			assertTenantNetworkFloor(ctx, t, config, root, objects)
		})
	})
	// The own-release alternative is built from the tenant name, regex-escaped. A
	// name carrying `.` must not become a wildcard. The graph refuses such a name at
	// admission (#6306); compile one directly to check the subject on its own.
	t.Run("own-release-escapes-tenant-name", func(t *testing.T) {
		input := instance("escaped-fixture", map[string]interface{}{})
		// Admission supplies the schema defaults the graph reads.
		if err := admit(input); err != nil {
			t.Fatal(err)
		}
		refused := instance("escaped-refusal", map[string]interface{}{})
		if err := unstructured.SetNestedField(refused.Object, "tenant.fixture", "spec", "name"); err != nil {
			t.Fatal(err)
		}
		if err := admit(refused); !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "spec.name") {
			t.Fatalf("the graph must refuse a dotted tenant name itself: %v", err)
		}
		if err := unstructured.SetNestedField(input.Object, "tenant.fixture", "spec", "name"); err != nil {
			t.Fatal(err)
		}
		objects, _ := desiredTenant(t, engine, &definition, input)
		matcher := compiledSubject(t, objects["ociRepository"])
		for identity, want := range map[string]bool{
			"https://github.com/devantler-tech/tenant.fixture/.github/workflows/cd.yaml@refs/tags/v1.2.3": true,
			"https://github.com/devantler-tech/tenantXfixture/.github/workflows/cd.yaml@refs/tags/v1.2.3": false,
			"https://github.com/devantler-tech/tenant-fixture/.github/workflows/cd.yaml@refs/tags/v1.2.3": false,
		} {
			if got := matcher.MatchString(identity); got != want {
				t.Fatalf("compiled subject for a dotted tenant name accepts %s = %t, want %t", identity, got, want)
			}
		}
	})
	t.Run("all-opt-ins", func(t *testing.T) {
		input := instance("opt-in-fixture", map[string]interface{}{
			"externalDns": true, "webApp": true,
			"resourceQuota": map[string]interface{}{"enabled": true},
			"limitRange":    map[string]interface{}{"enabled": true},
		})
		if err := admit(input); err != nil {
			t.Fatal(err)
		}
		objects, ignored := desiredTenant(t, engine, &definition, input)
		optional := []string{"externalDnsGateway", "externalDnsHttproutes", "externalDnsNamespaces", "limitRange", "resourceQuota", "webAppBinding"}
		want := append([]string{"defaultDeny", "ociRepository", "roleBinding", "serviceAccount", "tenantNamespace"}, optional...)
		want = append(want, "kustomization")
		slices.Sort(want)
		var got []string
		for id := range objects {
			got = append(got, id)
		}
		slices.Sort(got)
		if !slices.Equal(got, want) || len(ignored) != 0 {
			t.Fatalf("opt-ins included=%v ignored=%v; want included=%v ignored=[]", got, ignored, want)
		}
		assertTenantControllerMetadata(t, objects)
		for _, id := range append(optional, "kustomization") {
			t.Run("reject-obsolete-ownership-"+id, func(t *testing.T) {
				changed := objects[id].DeepCopy()
				labels := changed.GetLabels()
				labels["app.kubernetes.io/managed-by"] = "ksail"
				changed.SetLabels(labels)
				if tenantControllerMetadataError(map[string]*unstructured.Unstructured{id: changed}) == nil {
					t.Fatal("obsolete ownership was not detected on the actual compiled child")
				}
			})
		}
	})
	for _, tc := range []struct {
		name string
		spec map[string]interface{}
	}{
		{"obsolete top-level lifecycle", map[string]interface{}{"reconcileApplication": false}},
		{"obsolete digest pin", map[string]interface{}{"source": map[string]interface{}{"digest": "sha256:" + strings.Repeat("0", 64)}}},
		{"obsolete publisher pin", map[string]interface{}{"source": map[string]interface{}{"publisherRevision": "a76d5df9371cf712a8f60307fde060825a34cf35"}}},
		{"release-range override", map[string]interface{}{"source": map[string]interface{}{"version": "3.12.0"}}},
		{"source URL override", map[string]interface{}{"source": map[string]interface{}{"url": "oci://example.invalid/other"}}},
		{"identity override", map[string]interface{}{"source": map[string]interface{}{"subject": ".*"}}},
		{"wrong lifecycle type", map[string]interface{}{"source": map[string]interface{}{"reconcileApplication": "false"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := admit(instance("invalid-fixture", tc.spec))
			if !apierrors.IsInvalid(err) && !apierrors.IsBadRequest(err) {
				t.Fatalf("expected strict API refusal, not success or an operational error: %v", err)
			}
		})
	}
	for _, mode := range []string{"explicit", "omitted"} {
		t.Run("cannot-prune-active-"+mode, func(t *testing.T) {
			spec := map[string]interface{}{}
			if mode == "explicit" {
				spec["source"] = map[string]interface{}{"reconcileApplication": true}
			}
			input := instance("active-"+mode, spec)
			if err := apiClient.Create(ctx, input, &client.CreateOptions{FieldValidation: "Strict"}); err != nil {
				t.Fatal(err)
			}
			if err := unstructured.SetNestedMap(input.Object, map[string]interface{}{"reconcileApplication": false}, "spec", "source"); err != nil {
				t.Fatal(err)
			}
			err := apiClient.Update(ctx, input, &client.UpdateOptions{FieldValidation: "Strict"})
			if !apierrors.IsInvalid(err) {
				t.Fatalf("disabling an active child must be refused, not pruned: %v", err)
			}
		})
	}
	// Every committed Tenant, as written and with an omitted source, accepts only its
	// own repository's release workflow (#6265, ADR 0019). A repository named `actions`
	// is no tenant's own, and neither `.github` tags nor shared-publisher revisions are
	// ever accepted.
	t.Run("own-release-for-every-committed-tenant", func(t *testing.T) {
		tenants := committedTenants(t, root)
		if len(tenants) < 2 {
			t.Fatalf("found %d committed Tenant instances; the repository holds at least two", len(tenants))
		}
		names := make([]string, 0, len(tenants))
		for _, committed := range tenants {
			name, _, _ := unstructured.NestedString(committed.Object, "spec", "name")
			names = append(names, name)
		}
		for _, committed := range tenants {
			name, _, _ := unstructured.NestedString(committed.Object, "spec", "name")
			for _, mode := range []string{"as-committed", "unpinned"} {
				t.Run(committed.GetName()+"/"+mode, func(t *testing.T) {
					input := committed.DeepCopy()
					input.SetNamespace("default")
					if input.GetName() != name+"-dev" {
						input.SetName(name + "-" + mode)
					}
					if mode == "unpinned" {
						unstructured.RemoveNestedField(input.Object, "spec", "source")
					}
					if err := admit(input); err != nil {
						t.Fatal(err)
					}
					objects, _ := desiredTenant(t, engine, &definition, input)
					// A project committed with its app off and no preview has no package source.
					reconcile, set, _ := unstructured.NestedBool(input.Object, "spec", "source", "reconcileApplication")
					if set && !reconcile && input.GetName() != name+"-dev" {
						if objects["ociRepository"] != nil || objects["kustomization"] != nil {
							t.Fatalf("committed tenant %s has its app off but still gets a package source", name)
						}
						return
					}
					if objects["ociRepository"] == nil {
						t.Fatalf("committed tenant %s (%s) has no package source", name, mode)
					}
					matcher := compiledSubject(t, objects["ociRepository"])
					// Each tenant trusts only the workflow it releases from (#6306):
					// cd.yaml, and publish-runtime.yaml for business-site.
					release, alien := "cd.yaml", "publish-runtime.yaml"
					if name == "business-site" {
						release, alien = alien, release
					}
					want := map[string]bool{
						"https://github.com/devantler-tech/" + name + "/.github/workflows/" + release + "@refs/tags/v1.2.3":                     true,
						"https://github.com/devantler-tech/" + name + "/.github/workflows/" + alien + "@refs/tags/v1.2.3":                       false,
						"https://github.com/devantler-tech/" + name + "/.github/workflows/release.yaml@refs/tags/v1.2.3":                        false,
						"https://github.com/devantler-tech/.github/.github/workflows/publish-app.yaml@a76d5df9371cf712a8f60307fde060825a34cf35": false,
						"https://github.com/devantler-tech/actions/.github/workflows/publish-app.yaml@refs/tags/v1.2.3":                         false,
						"https://github.com/devantler-tech/actions/.github/workflows/publish-manifests.yaml@refs/tags/v5.4.0":                   false,
						"https://github.com/devantler-tech/actions/.github/workflows/cd.yaml@refs/tags/v1.2.3":                                  false,
						"https://github.com/devantler-tech/actions/.github/workflows/publish-app.yaml@" + strings.Repeat("e", 40):               false,
						"https://github.com/devantler-tech/.github/.github/workflows/publish-app.yaml@refs/tags/v1.2.3":                         false,
					}
					for _, other := range names {
						if other != name {
							want["https://github.com/devantler-tech/"+other+"/.github/workflows/cd.yaml@refs/tags/v1.2.3"] = false
						}
					}
					for identity, accepted := range want {
						if got := matcher.MatchString(identity); got != accepted {
							t.Fatalf("committed tenant %s (%s) accepts %s = %t, want %t", name, mode, identity, got, accepted)
						}
					}
				})
			}
		}
	})
	// The emergency pin in docs/TENANTS.md, rehearsed on the deployed KRO engine: pin one
	// tenant, let recovery restore the previous graph, and follow stable releases again.
	t.Run("emergency-pin-and-resume", func(t *testing.T) {
		const pinned = "3.12.0"
		following := definition.DeepCopy()
		setSourceVersion(t, following, ">=0.0.0")
		pin := definition.DeepCopy()
		setSourceVersion(t, pin, `${schema.spec.name == "business-site" ? "`+pinned+`" : ">=0.0.0"}`)

		api := func(definition *kroapi.ResourceGraphDefinition) extv1.CustomResourceDefinitionSpec {
			got, err := builder.NewResourceGraphDefinition(definition, graph.Config{MaxCollectionDimensionSize: 5})
			if err != nil {
				t.Fatalf("compile the graph: %v", err)
			}
			if err := completeTenant(got); err != nil {
				t.Fatal(err)
			}
			return got.CRD.Spec
		}
		// The pin adds no API field. KRO refuses to remove one, so a field would block recovery.
		if got, want := api(pin), api(following); !reflect.DeepEqual(got, want) {
			t.Fatalf("an emergency pin must not change the Tenant API: got %+v, want %+v", got, want)
		}

		versions := func(graph *kroapi.ResourceGraphDefinition) map[string]interface{} {
			got := map[string]interface{}{}
			for label, file := range map[string]string{"production": "tenant.yaml", "preview": "practice/tenant.yaml"} {
				var tenant unstructured.Unstructured
				readYAML(t, filepath.Join(root, "k8s/bases/apps/tenants/business-site", file), &tenant)
				tenant.SetNamespace("default")
				if err := admit(&tenant); err != nil {
					t.Fatal(err)
				}
				children, _ := desiredTenant(t, engine, graph, &tenant)
				got[label], _, _ = unstructured.NestedMap(children["ociRepository"].Object, "spec", "ref")
			}
			other := instance("pin-bystander", map[string]interface{}{})
			if err := admit(other); err != nil {
				t.Fatal(err)
			}
			children, _ := desiredTenant(t, engine, graph, other)
			got["other"], _, _ = unstructured.NestedMap(children["ociRepository"].Object, "spec", "ref")
			assertTenantIdentity(t, children["ociRepository"], defaultTenantSubject)
			return got
		}
		held := map[string]interface{}{"semver": pinned, "semverFilter": stableReleases}
		if got, want := versions(pin), map[string]interface{}{"production": held, "preview": held, "other": releaseRef()}; !reflect.DeepEqual(got, want) {
			t.Fatalf("the pin must hold only its tenant: got %v, want %v", got, want)
		}
		if got, want := versions(following), map[string]interface{}{"production": releaseRef(), "preview": releaseRef(), "other": releaseRef()}; !reflect.DeepEqual(got, want) {
			t.Fatalf("removing the pin must resume every stable release: got %v, want %v", got, want)
		}
	})
	t.Run("application-off-can-activate", func(t *testing.T) {
		input := instance("activation-fixture", map[string]interface{}{
			"source": map[string]interface{}{"reconcileApplication": false},
		})
		if err := apiClient.Create(ctx, input, &client.CreateOptions{FieldValidation: "Strict"}); err != nil {
			t.Fatal(err)
		}
		if err := unstructured.SetNestedField(input.Object, true, "spec", "source", "reconcileApplication"); err != nil {
			t.Fatal(err)
		}
		if err := apiClient.Update(ctx, input, &client.UpdateOptions{FieldValidation: "Strict"}); err != nil {
			t.Fatal(err)
		}
		objects, ignored := desiredTenant(t, engine, &definition, input)
		assertTenantChildren(t, objects, ignored, true)
		ref, _, _ := unstructured.NestedMap(objects["ociRepository"].Object, "spec", "ref")
		if !reflect.DeepEqual(ref, releaseRef()) {
			t.Fatal("activation must follow every stable release")
		}
		assertTenantIdentity(t, objects["ociRepository"], defaultTenantSubject)
	})
	t.Run("upgrade-clears-stored-digest-pin", func(t *testing.T) {
		key := client.ObjectKey{Name: compiled.CRD.Name}
		var legacy extv1.CustomResourceDefinition
		if err := apiClient.Get(ctx, key, &legacy); err != nil {
			t.Fatal(err)
		}
		spec := legacy.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
		source := spec.Properties["source"]
		// The installed schema admitted paired pins and prevented clearing them.
		source.Description = ""
		source.XValidations = []extv1.ValidationRule{
			{Rule: "((!has(self.digest) || self.digest == '') == (!has(self.publisherRevision) || self.publisherRevision == '')) && (!has(self.reconcileApplication) || self.reconcileApplication || (has(self.digest) && self.digest != ''))", Message: "validation failed"},
			{Rule: "!has(oldSelf.digest) || oldSelf.digest == '' || (has(self.digest) && self.digest != '')", Message: "validation failed"},
		}
		spec.Properties["source"] = source
		legacy.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"] = spec
		legacy.Labels = map[string]string{
			krometadata.OwnedLabel:                       "true",
			krometadata.ResourceGraphDefinitionNameLabel: definition.Name,
		}
		if err := apiClient.Update(ctx, &legacy); err != nil {
			t.Fatal(err)
		}
		pin := map[string]interface{}{"digest": "sha256:" + strings.Repeat("0", 64), "publisherRevision": strings.Repeat("1", 40)}
		legacyInput := func(name string) *unstructured.Unstructured {
			return instance(name, map[string]interface{}{"source": pin})
		}
		if err := wait.PollUntilContextCancel(ctx, 100*time.Millisecond, true, func(context.Context) (bool, error) {
			return admit(legacyInput("legacy-pin-dry-run")) == nil, nil
		}); err != nil {
			t.Fatal(err)
		}
		input := legacyInput("legacy-pin")
		if err := apiClient.Create(ctx, input, &client.CreateOptions{FieldValidation: "Strict", FieldManager: "legacy-pin-owner"}); err != nil {
			t.Fatal(err)
		}
		kroClients, err := kroclient.NewSet(kroclient.Config{RestConfig: rest.CopyConfig(config)})
		if err != nil {
			t.Fatal(err)
		}
		kroCRDs := kroClients.CRD(kroclient.CRDWrapperConfig{})
		kroCtx := logr.NewContext(ctx, testr.New(t))
		ensureSourceRules := func(target extv1.CustomResourceDefinition) {
			t.Helper()
			if err := kroCRDs.Ensure(kroCtx, target, kroclient.EnsureOptions{}); err != nil {
				t.Fatalf("KRO rejected the Tenant CRD transition: %v", err)
			}
			installed, err := kroCRDs.Get(ctx, target.Name)
			if err != nil {
				t.Fatal(err)
			}
			got := installed.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties["source"]
			want := target.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties["source"]
			if !reflect.DeepEqual(got.XValidations, want.XValidations) {
				t.Fatalf("KRO reported success without installing the requested Tenant source validation: got %v, want %v", got.XValidations, want.XValidations)
			}
		}
		upgraded := compiled.CRD.DeepCopy()
		upgraded.Labels = legacy.Labels
		ensureSourceRules(*upgraded)
		if err := wait.PollUntilContextCancel(ctx, 100*time.Millisecond, true, func(context.Context) (bool, error) {
			return apierrors.IsInvalid(admit(legacyInput("new-pin-dry-run"))), nil
		}); err != nil {
			t.Fatal(err)
		}
		var committed unstructured.Unstructured
		readYAML(t, filepath.Join(root, "k8s/bases/apps/tenants/business-site/tenant.yaml"), &committed)
		migratedSource, found, err := unstructured.NestedMap(committed.Object, "spec", "source")
		if err != nil || !found {
			t.Fatalf("read the committed Business Site source: found=%t, error=%v", found, err)
		}
		desired := instance(input.GetName(), map[string]interface{}{"source": migratedSource})
		payload, err := json.Marshal(desired)
		if err != nil {
			t.Fatal(err)
		}
		patch := client.RawPatch(types.ApplyPatchType, payload)
		options := []client.PatchOption{client.FieldOwner("kustomize-controller"), client.ForceOwnership, &client.PatchOptions{FieldValidation: "Strict"}}
		if err := apiClient.Patch(ctx, desired, patch, append(options, client.DryRunAll)...); err != nil {
			t.Fatalf("Flux dry-run must clear a pin owned by another manager: %v", err)
		}
		if err := apiClient.Patch(ctx, desired, patch, options...); err != nil {
			t.Fatalf("Flux apply must clear a stored pin: %v", err)
		}
		for _, field := range []string{"digest", "publisherRevision"} {
			value, _, err := unstructured.NestedString(desired.Object, "spec", "source", field)
			if err != nil || value != "" {
				t.Fatalf("Flux apply left %s set: value=%q, error=%v", field, value, err)
			}
		}
		objects, ignored := desiredTenant(t, engine, &definition, desired)
		assertTenantChildren(t, objects, ignored, true)
		assertTenantIdentity(t, objects["ociRepository"], defaultTenantSubject)

		ensureSourceRules(legacy)
		rollback := legacyInput(input.GetName())
		payload, err = json.Marshal(rollback)
		if err != nil {
			t.Fatal(err)
		}
		rollbackPatch := client.RawPatch(types.ApplyPatchType, payload)
		if err := wait.PollUntilContextCancel(ctx, 100*time.Millisecond, true, func(context.Context) (bool, error) {
			err := apiClient.Patch(ctx, rollback, rollbackPatch, append(options, client.DryRunAll)...)
			if apierrors.IsInvalid(err) {
				return false, nil
			}
			return err == nil, err
		}); err != nil {
			t.Fatalf("Flux dry-run must accept the old pins after the schema rollback: %v", err)
		}
		if err := apiClient.Patch(ctx, rollback, rollbackPatch, options...); err != nil {
			t.Fatalf("Flux apply must restore the old pins after the schema rollback: %v", err)
		}
		ensureSourceRules(*upgraded)
	})
	t.Run("pre-upgrade-active-tenant-cannot-be-disabled", func(t *testing.T) {
		// Store an actual legacy object under a schema without the new fields.
		// Creating an omitted field under the new schema would only test defaults.
		var current extv1.CustomResourceDefinition
		if err := apiClient.Get(ctx, client.ObjectKey{Name: compiled.CRD.Name}, &current); err != nil {
			t.Fatal(err)
		}
		legacy := current.DeepCopy()
		for index := range legacy.Spec.Versions {
			spec := legacy.Spec.Versions[index].Schema.OpenAPIV3Schema.Properties["spec"]
			delete(spec.Properties, "source")
			legacy.Spec.Versions[index].Schema.OpenAPIV3Schema.Properties["spec"] = spec
		}
		if err := apiClient.Update(ctx, legacy); err != nil {
			t.Fatal(err)
		}
		if err := wait.PollUntilContextCancel(ctx, 100*time.Millisecond, true, func(context.Context) (bool, error) {
			err := admit(instance("legacy-readiness", map[string]interface{}{"source": map[string]interface{}{"reconcileApplication": true}}))
			return apierrors.IsBadRequest(err), nil
		}); err != nil {
			t.Fatal(err)
		}
		input := instance("pre-upgrade-fixture", map[string]interface{}{})
		if err := apiClient.Create(ctx, input, &client.CreateOptions{FieldValidation: "Strict"}); err != nil {
			t.Fatal(err)
		}
		if _, found, err := unstructured.NestedBool(input.Object, "spec", "source", "reconcileApplication"); err != nil || found {
			t.Fatalf("fixture was not stored before the new default existed: found=%t error=%v", found, err)
		}
		if err := apiClient.Get(ctx, client.ObjectKey{Name: compiled.CRD.Name}, &current); err != nil {
			t.Fatal(err)
		}
		current.Spec = *compiled.CRD.Spec.DeepCopy()
		if err := apiClient.Update(ctx, &current); err != nil {
			t.Fatal(err)
		}
		if err := wait.PollUntilContextCancel(ctx, 100*time.Millisecond, true, func(context.Context) (bool, error) {
			return admit(instance("upgrade-readiness", map[string]interface{}{"source": map[string]interface{}{"reconcileApplication": false}})) == nil, nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := apiClient.Get(ctx, client.ObjectKeyFromObject(input), input); err != nil {
			t.Fatal(err)
		}
		objects, ignored := desiredTenant(t, engine, &definition, input)
		assertTenantChildren(t, objects, ignored, true)
		if err := unstructured.SetNestedMap(input.Object, map[string]interface{}{"reconcileApplication": false}, "spec", "source"); err != nil {
			t.Fatal(err)
		}
		if err := apiClient.Update(ctx, input, &client.UpdateOptions{FieldValidation: "Strict"}); !apierrors.IsInvalid(err) {
			t.Fatalf("legacy active tenant must not become a pruning toggle: %v", err)
		}
	})
	t.Run("partial-graph-is-not-complete", func(t *testing.T) {
		input := definition.DeepCopy()
		input.Spec.Resources = input.Spec.Resources[:1]
		partial, err := builder.NewResourceGraphDefinition(input, graph.Config{MaxCollectionDimensionSize: 5})
		if err != nil {
			t.Fatal(err)
		}
		if completeTenant(partial) == nil {
			t.Fatal("one examined child cannot claim complete Tenant coverage")
		}
	})
}

func completeTenant(compiled *graph.Graph) error {
	if compiled == nil || compiled.CRD == nil || compiled.CRD.Spec.Scope != extv1.NamespaceScoped ||
		compiled.CRD.Spec.Group != "kro.run" || compiled.CRD.Spec.Names.Kind != "Tenant" {
		return fmt.Errorf("missing generated namespaced Tenant API")
	}
	var ids []string
	for id := range compiled.Resources {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	want := []string{"defaultDeny", "externalDnsGateway", "externalDnsHttproutes", "externalDnsNamespaces", "kustomization", "limitRange", "ociRepository", "resourceQuota", "roleBinding", "serviceAccount", "tenantNamespace", "webAppBinding"}
	if !slices.Equal(ids, want) {
		return fmt.Errorf("incomplete Tenant graph: %v", ids)
	}
	return nil
}

// setSourceVersion changes only the release the graph's source follows.
func setSourceVersion(t *testing.T, definition *kroapi.ResourceGraphDefinition, version string) {
	t.Helper()
	for _, resource := range definition.Spec.Resources {
		if resource.ID != "ociRepository" {
			continue
		}
		var template map[string]interface{}
		if err := json.Unmarshal(resource.Template.Raw, &template); err != nil {
			t.Fatal(err)
		}
		if err := unstructured.SetNestedField(template, version, "spec", "ref", "semver"); err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(template)
		if err != nil {
			t.Fatal(err)
		}
		resource.Template.Raw = raw
		return
	}
	t.Fatal("the Tenant graph has no ociRepository resource")
}

// desiredTenant renders the Tenant's children through the controller's instance
// runtime and reports the children its inclusion conditions leave out.
func desiredTenant(t *testing.T, engine *gecompiler.Compiler, definition *kroapi.ResourceGraphDefinition, input *unstructured.Unstructured) (map[string]*unstructured.Unstructured, []string) {
	t.Helper()
	return resolveChildren(t, engine, definition, input)
}

func assertTenantChildren(t *testing.T, objects map[string]*unstructured.Unstructured, ignored []string, reconcile bool) {
	t.Helper()
	assertTenantControllerMetadata(t, objects)
	want := []string{"defaultDeny", "roleBinding", "serviceAccount", "tenantNamespace"}
	wantIgnored := []string{"externalDnsGateway", "externalDnsHttproutes", "externalDnsNamespaces", "limitRange", "resourceQuota", "webAppBinding"}
	if reconcile {
		want = append(want, "kustomization", "ociRepository")
	} else {
		wantIgnored = append(wantIgnored, "kustomization", "ociRepository")
	}
	slices.Sort(want)
	slices.Sort(wantIgnored)
	var got []string
	for id := range objects {
		got = append(got, id)
	}
	slices.Sort(got)
	if !slices.Equal(got, want) || !slices.Equal(ignored, wantIgnored) {
		t.Fatalf("included=%v ignored=%v; want included=%v ignored=%v", got, ignored, want, wantIgnored)
	}
	for id, object := range objects {
		if id == "tenantNamespace" {
			if object.GetName() != "tenant-fixture" || object.GetLabels()["pod-security.kubernetes.io/enforce"] != "restricted" {
				t.Fatal("tenant namespace or restricted policy changed")
			}
		} else if object.GetNamespace() != "tenant-fixture" {
			t.Fatalf("child %s escaped the exact tenant namespace", id)
		}
	}
	if object := objects["kustomization"]; object != nil {
		prune, _, _ := unstructured.NestedBool(object.Object, "spec", "prune")
		force, _, _ := unstructured.NestedBool(object.Object, "spec", "force")
		sa, _, _ := unstructured.NestedString(object.Object, "spec", "serviceAccountName")
		if !prune || force || sa != "tenant-fixture" {
			t.Fatal("activation changed prune, force or impersonation")
		}
		if _, present, _ := unstructured.NestedMap(object.Object, "spec", "decryption"); present {
			t.Fatal("tenant reconciliation should use ordinary manifests")
		}
	}
}

func assertTenantIdentity(t *testing.T, source *unstructured.Unstructured, subject string) {
	t.Helper()
	url, _, _ := unstructured.NestedString(source.Object, "spec", "url")
	verify, _, _ := unstructured.NestedMap(source.Object, "spec", "verify")
	want := map[string]interface{}{"provider": "cosign", "matchOIDCIdentity": []interface{}{map[string]interface{}{
		"issuer": `^https://token\.actions\.githubusercontent\.com$`, "subject": subject,
	}}}
	if url != "oci://ghcr.io/devantler-tech/tenant-fixture/manifests" || !reflect.DeepEqual(verify, want) {
		t.Fatalf("source escaped fixed URL or signer boundary: url=%s verify=%v", url, verify)
	}
}

// assertDefaultSubjectRefusesDeletedPublisher evaluates the compiled default
// subject as the regex cosign applies: the reviewed maintained revisions are
// accepted and the deleted legacy publisher repository is refused at any
// commit, including the one its final release was cut from (#6264).
func assertDefaultSubjectRefusesSharedPublishers(t *testing.T, source *unstructured.Unstructured) {
	t.Helper()
	identities, _, _ := unstructured.NestedSlice(source.Object, "spec", "verify", "matchOIDCIdentity")
	if len(identities) != 1 {
		t.Fatalf("default source must carry exactly one identity, got %d", len(identities))
	}
	subject, _ := identities[0].(map[string]interface{})["subject"].(string)
	matcher, err := regexp.Compile(subject)
	if err != nil {
		t.Fatalf("compiled default subject is not a regex: %v", err)
	}
	for identity, want := range map[string]bool{
		"https://github.com/devantler-tech/.github/.github/workflows/publish-app.yaml@af042c540ce8db4d64add98c34b5c57691e0e812": false,
		"https://github.com/devantler-tech/.github/.github/workflows/publish-app.yaml@a76d5df9371cf712a8f60307fde060825a34cf35": false,
		"https://github.com/devantler-tech/actions/.github/workflows/publish-app.yaml@ea4df9004d4ab43b6c9af5b0c5f55712f7211328": false,
		"https://github.com/devantler-tech/actions/.github/workflows/publish-app.yaml@" + strings.Repeat("b", 40):               false,
		"https://github.com/devantler-tech/actions/.github/workflows/publish-app.yaml@af042c540ce8db4d64add98c34b5c57691e0e812": false,
	} {
		if got := matcher.MatchString(identity); got != want {
			t.Fatalf("compiled default subject accepts %s = %t, want %t", identity, got, want)
		}
	}
}

// committedTenants returns every Tenant instance committed under k8s/, read from
// each YAML document's own apiVersion and kind.
func committedTenants(t *testing.T, root string) []*unstructured.Unstructured {
	t.Helper()
	separator := regexp.MustCompile(`(?m)^---[ \t]*$`)
	var tenants []*unstructured.Unstructured
	err := filepath.WalkDir(filepath.Join(root, "k8s"), func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || (!strings.HasSuffix(path, ".yaml") && !strings.HasSuffix(path, ".yml")) {
			return err
		}
		data, err := os.ReadFile(path) //nolint:gosec // Repository-owned manifests.
		if err != nil {
			return err
		}
		for _, document := range separator.Split(string(data), -1) {
			// A document may be a list, such as a patch file; only a mapping can be a Tenant.
			var parsed interface{}
			if err := yaml.Unmarshal([]byte(document), &parsed); err != nil {
				return fmt.Errorf("%s: %w", path, err)
			}
			object, ok := parsed.(map[string]interface{})
			if ok && object["apiVersion"] == "kro.run/v1alpha1" && object["kind"] == "Tenant" {
				tenants = append(tenants, &unstructured.Unstructured{Object: object})
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return tenants
}

// The positive admission fixture must use the exact trust emitted by KRO.
func assertPreviewSourceVerifier(t *testing.T, root string, source *unstructured.Unstructured) {
	t.Helper()
	path := filepath.Join(root, "tests/restrict-tenant-image-repositories/resources.yaml")
	data, err := os.ReadFile(path) //nolint:gosec // Repository-owned admission fixtures.
	if err != nil {
		t.Fatal(err)
	}
	actual, found, err := unstructured.NestedMap(source.Object, "spec", "verify")
	if err != nil || !found {
		t.Fatalf("compiled preview source does not declare verification: %v", err)
	}
	matches := 0
	for _, document := range regexp.MustCompile("(?m)^---[ \t]*$").Split(string(data), -1) {
		var fixture unstructured.Unstructured
		if err := yaml.Unmarshal([]byte(document), &fixture.Object); err != nil {
			t.Fatal(err)
		}
		if fixture.GetKind() != "OCIRepository" || fixture.GetName() != source.GetName() || fixture.GetNamespace() != source.GetNamespace() {
			continue
		}
		matches++
		expected, found, err := unstructured.NestedMap(fixture.Object, "spec", "verify")
		if err != nil || !found || !reflect.DeepEqual(expected, actual) {
			t.Fatalf("the preview source fixture must admit the exact compiled release verifier: %v", err)
		}
	}
	if matches != 1 {
		t.Fatalf("expected one admission fixture for the compiled preview source, got %d", matches)
	}
}

// compiledSubject returns the one compiled source subject as the regex Flux
// applies to the signing certificate's identity.
func compiledSubject(t *testing.T, source *unstructured.Unstructured) *regexp.Regexp {
	t.Helper()
	identities, _, _ := unstructured.NestedSlice(source.Object, "spec", "verify", "matchOIDCIdentity")
	if len(identities) != 1 {
		t.Fatalf("source must carry exactly one identity, got %d", len(identities))
	}
	subject, _ := identities[0].(map[string]interface{})["subject"].(string)
	matcher, err := regexp.Compile(subject)
	if err != nil {
		t.Fatalf("compiled subject is not a regex: %v", err)
	}
	return matcher
}

// assertDefaultSubjectTrustsOnlyOwnRelease evaluates the compiled default
// subject against release identities (#6265): the tenant's own repository's
// release workflow on a release tag verifies, pre-releases included, and the
// shared publisher keeps its reviewed revisions. A lookalike or another
// tenant's repository, a branch, a non-release or suffixed tag, a workflow
// outside .github/workflows/ and a tag of the shared publisher all fail.
func assertDefaultSubjectTrustsOnlyOwnRelease(t *testing.T, source *unstructured.Unstructured, tenant string) {
	t.Helper()
	matcher := compiledSubject(t, source)
	own := "https://github.com/devantler-tech/" + tenant
	for identity, want := range map[string]bool{
		own + "/.github/workflows/cd.yaml@refs/tags/v1.2.3":                                                                         true,
		own + "/.github/workflows/cd.yaml@refs/tags/v1.2.3-rc.1":                                                                    true,
		own + "/.github/workflows/cd.yml@refs/tags/v1.2.3":                                                                          false,
		own + "/.github/workflows/release.yaml@refs/tags/v1.2.3":                                                                    false,
		own + "/.github/workflows/publish-runtime.yaml@refs/tags/v1.2.3":                                                            false,
		own + "/.github/workflows/lint.yaml@refs/tags/v1.2.3":                                                                       false,
		own + "/.github/workflows/cd.yaml@refs/tags/v0.0.0-alpha.0.beta-2":                                                          true,
		"https://github.com/devantler-tech/.github/.github/workflows/publish-app.yaml@a76d5df9371cf712a8f60307fde060825a34cf35":     false,
		own + "-x/.github/workflows/cd.yaml@refs/tags/v1.2.3":                                                                       false,
		"https://github.com/devantler-tech/x" + tenant + "/.github/workflows/cd.yaml@refs/tags/v1.2.3":                              false,
		"https://github.com/devantler-tech/" + strings.ReplaceAll(tenant, "-", "X") + "/.github/workflows/cd.yaml@refs/tags/v1.2.3": false,
		"https://github.com/devantler-tech/wedding-app/.github/workflows/cd.yaml@refs/tags/v1.2.3":                                  false,
		"https://github.com/devantler-tech/ascoachingogvaner/.github/workflows/cd.yaml@refs/tags/v1.2.3":                            false,
		"https://github.com/another-org/" + tenant + "/.github/workflows/cd.yaml@refs/tags/v1.2.3":                                  false,
		own + "/.github/workflows/cd.yaml@refs/heads/main":                                                                          false,
		own + "/.github/workflows/cd.yaml@refs/pull/1/merge":                                                                        false,
		own + "/.github/workflows/cd.yaml@" + strings.Repeat("a", 40):                                                               false,
		own + "/.github/workflows/cd.yaml@refs/tags/v1.2":                                                                           false,
		own + "/.github/workflows/cd.yaml@refs/tags/1.2.3":                                                                          false,
		own + "/.github/workflows/cd.yaml@refs/tags/latest":                                                                         false,
		own + "/.github/workflows/cd.yaml@refs/tags/v01.2.3":                                                                        false,
		own + "/.github/workflows/cd.yaml@refs/tags/v1.2.3+build.1":                                                                 false,
		own + "/.github/workflows/cd.yaml@refs/tags/v1.2.3-":                                                                        false,
		own + "/.github/workflows/cd.yaml@refs/tags/v1.2.3/../evil":                                                                 false,
		own + "/.github/workflows/cd.yaml@refs/tags/v1.2.3-rc.1/x":                                                                  false,
		own + "/.github/workflows/cd.yaml@refs/tags/v1.2.3x":                                                                        false,
		own + "/.github/workflows/nested/cd.yaml@refs/tags/v1.2.3":                                                                  false,
		own + "/.github/workflows/../actions/cd.yaml@refs/tags/v1.2.3":                                                              false,
		own + "/.github/actions/cd.yaml@refs/tags/v1.2.3":                                                                           false,
		own + "/release.yaml@refs/tags/v1.2.3":                                                                                      false,
		own + "/.github/workflows/release.json@refs/tags/v1.2.3":                                                                    false,
		"https://github.com/devantler-tech/.github/.github/workflows/publish-app.yaml@refs/tags/v21.3.4":                            false,
		"https://github.com/devantler-tech/.github/.github/workflows/publish-app.yaml@refs/tags/v1.2.3":                             false,
		// A repository named `actions` is not this tenant's own: its release tags and
		// the deleted publisher's commits are refused here, whatever the image rules do.
		"https://github.com/devantler-tech/actions/.github/workflows/publish-app.yaml@refs/tags/v1.2.3":                         false,
		"https://github.com/devantler-tech/actions/.github/workflows/publish-manifests.yaml@refs/tags/v5.4.0":                   false,
		"https://github.com/devantler-tech/actions/.github/workflows/publish-app.yaml@ea4df9004d4ab43b6c9af5b0c5f55712f7211328": false,
	} {
		if got := matcher.MatchString(identity); got != want {
			t.Fatalf("compiled default subject accepts %s = %t, want %t", identity, got, want)
		}
	}
}

func writeTenantFixture(t *testing.T, name string, objects map[string]*unstructured.Unstructured) {
	t.Helper()
	directory := os.Getenv("PLATFORM_COMPILED_TENANT_DIR")
	if directory == "" {
		return
	}
	if !filepath.IsAbs(directory) {
		t.Fatal("an explicit absolute fixture output directory is required")
	}
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(objects)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, name+".json"), data, 0600); err != nil {
		t.Fatal(err)
	}
}
