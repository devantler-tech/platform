package compiler_test

import (
	"slices"
	"testing"

	kroapi "github.com/kubernetes-sigs/kro/api/v1alpha1"
	"github.com/kubernetes-sigs/kro/pkg/features"
	krograph "github.com/kubernetes-sigs/kro/pkg/graph"
	"github.com/kubernetes-sigs/kro/pkg/graphengine/compiler"
	testk8s "github.com/kubernetes-sigs/kro/pkg/testutil/k8s"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
)

// Compile only the Namespace projection, avoiding any API server or cluster.
// The template uses ObjectMeta exclusively, common to every core resource.
func TestHostedDomainNamespace(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, features.FeatureGate, features.DeletionPolicy, true)
	var graph kroapi.ResourceGraphDefinition
	readYAML(t, "../../../k8s/bases/infrastructure/resource-graph-definitions/tenant/resource-graph-definition.yaml", &graph)
	if len(graph.Spec.Resources) == 0 || graph.Spec.Resources[0].ID != "tenantNamespace" {
		t.Fatal("expected tenantNamespace first")
	}
	graph.Spec.Resources = graph.Spec.Resources[:1]
	resolver, _ := testk8s.NewFakeResolver()
	gv := schema.GroupVersion{Version: "v1"}
	core, err := resolver.ResolveSchema(gv.WithKind("ConfigMap"))
	if err != nil {
		t.Fatal(err)
	}
	resolver.AddSchema(gv.WithKind("Namespace"), core)
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{gv})
	mapper.Add(gv.WithKind("Namespace"), meta.RESTScopeRoot)
	builder, err := krograph.NewBuilder(nil, nil, krograph.WithSchemaResolver(resolver), krograph.WithRESTMapper(mapper))
	if err != nil {
		t.Fatal(err)
	}
	compiled, err := builder.NewResourceGraphDefinition(&graph, krograph.Config{MaxCollectionDimensionSize: 5})
	if err != nil {
		t.Fatal(err)
	}
	spec := compiled.CRD.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
	field := spec.Properties["hostedDomain"]
	domain := field.Properties["domain"]
	if field.Type != "object" || field.Default != nil || slices.Contains(spec.Required, "hostedDomain") ||
		!slices.Equal(field.Required, []string{"port", "service"}) ||
		field.Properties["service"].Type != "string" || field.Properties["port"].Type != "integer" ||
		domain.Type != "string" || domain.Default == nil || string(domain.Default.Raw) != `""` ||
		domain.MaxLength == nil || *domain.MaxLength != 63 {
		t.Fatal("expected an optional hostedDomain with a service, port and empty-by-default domain that fits a Namespace label")
	}
	// Older clusters have the Tenant API without this field. Check that the
	// deployed KRO version accepts and detects the additive schema change.
	installed := compiled.CRD.DeepCopy()
	delete(installed.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties, "hostedDomain")
	if err := uninstalledAPIChange(installed, compiled.CRD); err != nil {
		t.Fatal(err)
	}
	engine := compiler.NewCompilerWithDependencies(resolver, mapper)
	const key = "platform.devantler.tech/hosted-domain"
	for _, tc := range []struct {
		name        string
		declaration map[string]any
		want        string
	}{
		{"legacy", nil, ""},
		{"omitted", map[string]any{"service": "web", "port": int64(8080)}, ""},
		{"default", map[string]any{"domain": "", "service": "web", "port": int64(8080)}, ""},
		{"enrolled", map[string]any{"domain": "bakery.example", "service": "web", "port": int64(8080)}, "bakery.example"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tenant := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "kro.run/v1alpha1", "kind": "Tenant",
				"metadata": map[string]any{"name": "corner-bakery", "namespace": "flux-system"},
				"spec":     map[string]any{"name": "corner-bakery"},
			}}
			// KRO skips metadata-only updates. The declaration must travel in
			// spec so changing or removing it reconciles the Namespace.
			tenant.SetLabels(map[string]string{key: "ignored.example"})
			if tc.declaration != nil {
				if err := unstructured.SetNestedField(tenant.Object, tc.declaration, "spec", "hostedDomain"); err != nil {
					t.Fatal(err)
				}
			}
			children, _ := resolveChildren(t, engine, &graph, tenant)
			ns := children["tenantNamespace"]
			got, _, err := unstructured.NestedStringMap(ns.Object, "metadata", "labels")
			// Cilium reads namespace labels into each pod's identity, so even an
			// empty label would change every project that has no domain.
			domain, labelled := got[key]
			if err != nil || domain != tc.want || labelled != (tc.want != "") || got["app.kubernetes.io/managed-by"] != "kro" ||
				got["pod-security.kubernetes.io/enforce"] != "restricted" || got["pod-security.kubernetes.io/enforce-version"] != "latest" {
				t.Fatalf("unexpected namespace labels %v, error %v", ns.Object["metadata"], err)
			}
		})
	}
}
