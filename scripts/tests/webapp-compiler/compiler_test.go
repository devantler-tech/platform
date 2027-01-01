package compiler_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	kroapi "github.com/kubernetes-sigs/kro/api/v1alpha1"
	"github.com/kubernetes-sigs/kro/pkg/features"
	"github.com/kubernetes-sigs/kro/pkg/graph"
	crdcompat "github.com/kubernetes-sigs/kro/pkg/graph/crd/compat"
	gecompiler "github.com/kubernetes-sigs/kro/pkg/graphengine/compiler"
	appsv1 "k8s.io/api/apps/v1"
	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	yamlutil "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	// Keep the module that supplies the actual pinned HTTPRoute CRD fixture.
	_ "sigs.k8s.io/gateway-api/apis/v1"
	"sigs.k8s.io/yaml"
)

// TestCommittedWebApp compiles the actual source against an isolated API server.
// No controller, scheduler, kubelet, ambient kubeconfig or production client is used.
func TestCommittedWebApp(t *testing.T) {
	root := os.Getenv("PLATFORM_TEST_ROOT")
	if root == "" || os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Fatal("explicit source root and verified API-server assets are required")
	}
	definition := readGraph(t, filepath.Join(root,
		"k8s/bases/infrastructure/resource-graph-definitions/webapp/resource-graph-definition.yaml"))
	var release map[string]interface{}
	readYAML(t, filepath.Join(root, "k8s/bases/infrastructure/controllers/kro/helm-release.yaml"), &release)
	gates, found, err := unstructured.NestedMap(release, "spec", "values", "config", "featureGates")
	if err != nil {
		t.Fatal(err)
	}
	if !found {
		gates = map[string]interface{}{}
	}
	for name, value := range gates {
		enabled, ok := value.(bool)
		if !ok {
			t.Fatalf("feature gate %s is not boolean", name)
		}
		if err := features.FeatureGate.SetFromMap(map[string]bool{name: enabled}); err != nil {
			t.Fatal(err)
		}
	}
	if features.FeatureGate.Enabled(features.CELOmitFunction) {
		t.Fatal("review the omission characterization before enabling the controller feature")
	}

	var route extv1.CustomResourceDefinition
	readYAML(t, os.Getenv("GATEWAY_HTTPROUTE_CRD"), &route)
	if route.Name != "httproutes.gateway.networking.k8s.io" {
		t.Fatal("expected the pinned upstream HTTPRoute schema")
	}
	var graphCRD extv1.CustomResourceDefinition
	readYAML(t, os.Getenv("KRO_GRAPH_CRD"), &graphCRD)
	if graphCRD.Name != "resourcegraphdefinitions.kro.run" {
		t.Fatal("expected the pinned KRO graph admission schema")
	}
	environment := newCompilerEnvironment(t, []*extv1.CustomResourceDefinition{&route, &graphCRD})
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
	// CRD establishment precedes OpenAPI publication. Wait for that real schema,
	// not merely the CRD object; compiling earlier has no HTTPRoute type to check.
	discoveryClient, err := discovery.NewDiscoveryClientForConfig(config)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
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
	// Admission supplies KRO's schema defaults, including its API group.
	// Never emulate those defaults in this fixture or mutate the source template.
	if err := apiClient.Create(ctx, definition); err != nil {
		t.Fatal(err)
	}
	if err := wait.PollUntilContextCancel(ctx, 100*time.Millisecond, true, func(context.Context) (bool, error) {
		paths, err := discoveryClient.OpenAPIV3().Paths()
		if err != nil {
			return false, err
		}
		path, ok := paths["apis/gateway.networking.k8s.io/v1"]
		if !ok {
			return false, nil
		}
		_, err = path.Schema("application/json")
		return err == nil, err
	}); err != nil {
		t.Fatalf("HTTPRoute OpenAPI publication did not complete: %v", err)
	}
	httpClient, err := rest.HTTPClientFor(config)
	if err != nil {
		t.Fatal(err)
	}
	builder, err := graph.NewBuilder(config, httpClient)
	if err != nil {
		t.Fatal(err)
	}
	// The ResourceGraphDefinition controller compiles with the builder above;
	// the instance controller renders children with this graph-engine compiler.
	engine, err := gecompiler.NewCompiler(config, httpClient)
	if err != nil {
		t.Fatal(err)
	}
	compile := func(t *testing.T, input *kroapi.ResourceGraphDefinition) (*graph.Graph, error) {
		t.Helper()
		return builder.NewResourceGraphDefinition(input, graph.Config{MaxCollectionDimensionSize: 5})
	}
	installedDefinition := readGraph(t, os.Getenv("WEBAPP_BASE_RGD"))
	if installedDefinition.Name != definition.Name {
		t.Fatal("expected the installed WebApp graph")
	}
	installedDefinition.Name = "installed." + definition.Name
	if err := apiClient.Create(ctx, installedDefinition, client.DryRunAll); err != nil {
		t.Fatalf("default the installed WebApp graph: %v", err)
	}
	t.Run("installed API accepts the change without breaking existing WebApps", func(t *testing.T) {
		installed, err := compile(t, installedDefinition)
		if err != nil {
			t.Fatal(err)
		}
		desired, err := compile(t, definition)
		if err != nil {
			t.Fatal(err)
		}
		if err := uninstalledAPIChange(installed.CRD, desired.CRD); err != nil {
			t.Fatal(err)
		}
		report, err := crdcompat.CompareVersions(installed.CRD.Spec.Versions, desired.CRD.Spec.Versions)
		if err != nil || len(refusedAPIChanges(report)) > 0 {
			t.Fatalf("the controller would refuse the WebApp API update: %v\n%+v", err, report)
		}
	})
	t.Run("committed graph includes all three children and namespaced schema", func(t *testing.T) {
		got, err := compile(t, definition)
		if err != nil {
			t.Fatal(err)
		}
		if err := completeWebApp(got); err != nil {
			t.Fatal(err)
		}
		if got.CRD.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties["port"].Type != "integer" {
			t.Fatal("the wrong-output-type control requires spec.port to be an integer")
		}
	})
	t.Run("confined inputs produce the complete application workload", func(t *testing.T) {
		compiled, err := compile(t, definition)
		if err != nil {
			t.Fatal(err)
		}
		if err := apiClient.Create(ctx, compiled.CRD); err != nil {
			t.Fatal(err)
		}
		if err := wait.PollUntilContextCancel(ctx, 100*time.Millisecond, true, func(context.Context) (bool, error) {
			resources, err := discoveryClient.ServerResourcesForGroupVersion("kro.run/v1alpha1")
			if err != nil {
				if apierrors.IsNotFound(err) {
					return false, nil
				}
				return false, err
			}
			if !webAppServed(resources) {
				return false, nil
			}
			paths, err := discoveryClient.OpenAPIV3().Paths()
			if err != nil {
				return false, err
			}
			path, exists := paths["apis/kro.run/v1alpha1"]
			if !exists {
				return false, nil
			}
			_, err = path.Schema("application/json")
			return err == nil, err
		}); err != nil {
			t.Fatal(err)
		}
		// The prior client may have discovered this group when it contained only
		// ResourceGraphDefinitions. A fresh mapper must bind the generated resource.
		apiClient, err := client.New(config, client.Options{Scheme: scheme})
		if err != nil {
			t.Fatal(err)
		}
		if source := os.Getenv("WEBAPP_ADMISSION_INPUT"); source != "" {
			renderWebAppAdmissionChildren(ctx, t, apiClient, engine, definition, source, os.Getenv("WEBAPP_ADMISSION_OUTPUT"))
		}
		instance := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "kro.run/v1alpha1", "kind": "WebApp",
			"metadata": map[string]interface{}{"name": "runtime-fixture", "namespace": "default"},
			"spec": map[string]interface{}{
				"name": "runtime-fixture", "image": "registry.k8s.io/pause:3.10.2", "host": "fixture.invalid",
				"args":      []interface{}{"--public", "/app/public", "--company-disclosure-projection", "/run/webapp-inputs/company-address"},
				"runAsUser": int64(65532), "runAsGroup": int64(65532), "readOnlyRootFilesystem": true,
				"secretProjections": []interface{}{map[string]interface{}{
					"secretName": "public-disclosure", "items": []interface{}{map[string]interface{}{"key": "address", "path": "company-address"}},
				}},
			},
		}}
		// Strict API admission, not pruning, establishes that every source field is
		// understood. The runtime below receives real API-defaulted input.
		if err := apiClient.Create(ctx, instance, &client.CreateOptions{FieldValidation: "Strict"}); err != nil {
			t.Fatal(err)
		}
		t.Run("exports the admitted workload with controller ownership", func(t *testing.T) {
			input := instance.DeepCopy()
			input.Object["metadata"] = map[string]any{"name": "admission-fixture", "namespace": "admission-fixture"}
			if err := unstructured.SetNestedField(input.Object, "admission-fixture", "spec", "name"); err != nil {
				t.Fatal(err)
			}
			verifyWebAppAdmissionExport(ctx, t, apiClient, engine, definition, input)
		})
		deployment := desiredDeployment(t, engine, definition, instance)
		writeDesiredFixture(t, "enabled", deployment)
		if deployment.Annotations["reloader.stakater.com/auto"] != "true" {
			t.Fatal("startup file inputs must trigger a rollout when their Secret changes")
		}
		if deployment.Spec.Template.Annotations["platform.devantler.tech/input-reloader"] != "v1" {
			t.Fatal("installing the input watcher must also roll existing input consumers")
		}
		pod := deployment.Spec.Template.Spec
		if pod.SecurityContext == nil || pod.SecurityContext.RunAsUser == nil || *pod.SecurityContext.RunAsUser != 65532 ||
			pod.SecurityContext.RunAsGroup == nil || *pod.SecurityContext.RunAsGroup != 65532 ||
			pod.SecurityContext.FSGroup == nil || *pod.SecurityContext.FSGroup != 65532 {
			t.Fatal("resolved workload must use the exact non-root user, primary group and projected-file group")
		}
		if len(pod.Containers) != 1 || len(pod.Volumes) != 1 {
			t.Fatal("one application container and one confined projection are required")
		}
		container := pod.Containers[0]
		if !slices.Equal(container.Args, []string{"--public", "/app/public", "--company-disclosure-projection", "/run/webapp-inputs/company-address"}) ||
			container.SecurityContext.ReadOnlyRootFilesystem == nil || !*container.SecurityContext.ReadOnlyRootFilesystem {
			t.Fatal("actual ordered arguments and read-only root were not applied")
		}
		if container.Lifecycle == nil || container.Lifecycle.PreStop == nil || container.Lifecycle.PreStop.Sleep == nil ||
			container.Lifecycle.PreStop.Sleep.Seconds != secondsBeforeStopping {
			t.Fatal("a replaced Pod must keep answering until the gateway has dropped it")
		}
		if len(container.VolumeMounts) != 1 || container.VolumeMounts[0].MountPath != "/run/webapp-inputs" ||
			!container.VolumeMounts[0].ReadOnly || container.VolumeMounts[0].SubPath != "" {
			t.Fatal("projection must use the fixed read-only directory without subPath")
		}
		secret := pod.Volumes[0].Secret
		if secret == nil || secret.SecretName != "public-disclosure" || secret.DefaultMode == nil || *secret.DefaultMode != 288 ||
			secret.Optional == nil || *secret.Optional || len(secret.Items) != 1 ||
			secret.Items[0].Key != "address" || secret.Items[0].Path != "company-address" {
			t.Fatal("actual selected-key Secret projection must require its input and fixed 0440 permissions")
		}
		candidate := func() *unstructured.Unstructured {
			input := instance.DeepCopy()
			input.Object["metadata"] = map[string]interface{}{"name": "input-control", "namespace": "default"}
			return input
		}
		admit := func(input *unstructured.Unstructured) error {
			return apiClient.Create(ctx, input, &client.CreateOptions{FieldValidation: "Strict", DryRun: []string{metav1.DryRunAll}})
		}
		t.Run("the reserved Business Site preview omits the tenant route", func(t *testing.T) {
			regular := candidate()
			if err := admit(regular); err != nil {
				t.Fatal(err)
			}
			regularChildren, ignored := resolveChildren(t, engine, definition, regular)
			if len(ignored) != 0 || regularChildren["httpRoute"] == nil {
				t.Fatal("an existing WebApp must keep its HTTPRoute")
			}
			previousChildren, _ := resolveChildren(t, engine, installedDefinition, regular)
			waitBeforeStopping(t, previousChildren["deployment"])
			if !reflect.DeepEqual(previousChildren, regularChildren) {
				t.Fatal("the upgraded graph changed resources for an existing WebApp")
			}

			preview := candidate()
			preview.SetName("business-site-dev")
			preview.SetNamespace("business-site-dev")
			spec := preview.Object["spec"].(map[string]interface{})
			spec["name"] = "business-site-dev"
			spec["host"] = "dev.devantler.tech"
			previewChildren, ignored := resolveChildren(t, engine, definition, preview)
			if !slices.Equal(ignored, []string{"httpRoute"}) || previewChildren["httpRoute"] != nil {
				t.Fatal("the reserved preview must never generate a tenant HTTPRoute")
			}
			previousPreview, _ := resolveChildren(t, engine, installedDefinition, preview)
			delete(previousPreview, "httpRoute")
			waitBeforeStopping(t, previousPreview["deployment"])
			if !reflect.DeepEqual(previewChildren, previousPreview) {
				t.Fatal("omitting the preview route changed the deployment or service")
			}
		})
		refused := func(t *testing.T, input *unstructured.Unstructured) {
			t.Helper()
			err := admit(input)
			if !apierrors.IsInvalid(err) && !apierrors.IsBadRequest(err) {
				t.Fatalf("expected actual API validation refusal, not success or an operational error: %v", err)
			}
		}
		t.Run("admits the extra company test credential, invoice key, live card files and GitHub App only for the runtime projection", func(t *testing.T) {
			keys := []string{"disclosure", "portal-settings", "portal-client-secret", "portal-database-ca",
				"smtp-username", "smtp-password", "portal-zitadel-token", "portal-stalwart-booking",
				"portal-company-stripe-key", "portal-company-stripe-webhook-secret"}
			items := make([]interface{}, len(keys))
			for i, key := range keys {
				items[i] = map[string]interface{}{"key": key, "path": key}
			}
			withProjection := func(secret string, selected []interface{}) *unstructured.Unstructured {
				input := candidate()
				projection := map[string]interface{}{"secretName": secret, "items": selected}
				input.Object["spec"].(map[string]interface{})["secretProjections"] = []interface{}{projection}
				return input
			}
			if err := admit(withProjection("business-site-runtime", items)); err != nil {
				t.Fatal(err)
			}
			refused(t, withProjection("another-secret", items))
			refused(t, withProjection("business-site-runtime", items[:9]))
			invoicing := append(slices.Clone(items), map[string]interface{}{"key": "numina-api-key", "path": "numina-api-key"})
			if err := admit(withProjection("business-site-runtime", invoicing)); err != nil {
				t.Fatal(err)
			}
			refused(t, withProjection("another-secret", invoicing))
			refused(t, withProjection("business-site-runtime", append(slices.Clone(items), map[string]interface{}{"key": "another-key", "path": "another-key"})))
			refused(t, withProjection("business-site-runtime", append(slices.Clone(items), map[string]interface{}{"key": "numina-api-key", "path": "another-path"})))
			refused(t, withProjection("business-site-runtime", append(slices.Clone(invoicing), map[string]interface{}{"key": "another-key", "path": "another-key"})))
			cardKey := map[string]interface{}{"key": "stripe-api-key", "path": "stripe-api-key"}
			cardSecret := map[string]interface{}{"key": "stripe-webhook-secret", "path": "stripe-webhook-secret"}
			another := map[string]interface{}{"key": "another-key", "path": "another-key"}
			cards := append(slices.Clone(invoicing), cardKey, cardSecret)
			if err := admit(withProjection("business-site-runtime", cards)); err != nil {
				t.Fatal(err)
			}
			refused(t, withProjection("another-secret", cards))
			refused(t, withProjection("business-site-runtime", append(slices.Clone(invoicing), cardKey)))
			refused(t, withProjection("business-site-runtime", append(slices.Clone(invoicing), cardKey, another)))
			refused(t, withProjection("business-site-runtime", append(slices.Clone(items), another, cardKey, cardSecret)))
			refused(t, withProjection("business-site-runtime", append(slices.Clone(cards), another)))
			refused(t, withProjection("business-site-runtime", []interface{}{cardKey}))
			refused(t, withProjection("business-site-runtime", append(slices.Clone(items[1:]), cardSecret)))
			if err := admit(withProjection("another-secret", []interface{}{cardKey, cardSecret})); err != nil {
				t.Fatal(err)
			}
			app := map[string]interface{}{"key": "portal-github-app", "path": "portal-github-app"}
			repositories := append(slices.Clone(cards), app)
			if err := admit(withProjection("business-site-runtime", repositories)); err != nil {
				t.Fatal(err)
			}
			refused(t, withProjection("another-secret", repositories))
			refused(t, withProjection("business-site-runtime", append(slices.Clone(cards), map[string]interface{}{"key": "portal-github-app", "path": "another-path"})))
			refused(t, withProjection("business-site-runtime", append(slices.Clone(invoicing), cardKey, app)))
			refused(t, withProjection("business-site-runtime", append(slices.Clone(invoicing), cardKey, another, app)))
			refused(t, withProjection("business-site-runtime", append(slices.Clone(repositories), another)))
			refused(t, withProjection("business-site-runtime", []interface{}{app}))
			removal := slices.Clone(repositories)
			for _, key := range []string{"portal-removal-guard", "portal-removal-writer", "portal-removal-journal"} {
				removal = append(removal, map[string]interface{}{"key": key, "path": key})
			}
			if err := admit(withProjection("business-site-runtime", removal)); err != nil {
				t.Fatal(err)
			}
			refused(t, withProjection("another-secret", removal))
			refused(t, withProjection("business-site-runtime", removal[len(repositories):]))
			noApp := slices.Clone(removal)
			noApp[len(cards)] = another
			refused(t, withProjection("business-site-runtime", noApp))
			partial := slices.Clone(repositories)
			partial[0] = removal[len(repositories)]
			refused(t, withProjection("business-site-runtime", partial))
			for i := len(repositories); i < len(removal); i++ {
				refused(t, withProjection("business-site-runtime", slices.Delete(slices.Clone(removal), i, i+1)))
				wrong := slices.Clone(removal)
				wrong[i] = map[string]interface{}{"key": removal[i].(map[string]interface{})["key"], "path": "another-path"}
				refused(t, withProjection("business-site-runtime", wrong))
			}
			items[8].(map[string]interface{})["path"] = "another-path"
			refused(t, withProjection("business-site-runtime", items))
		})
		t.Run("omitted inputs keep effective defaults and no projection", func(t *testing.T) {
			input := candidate()
			spec := input.Object["spec"].(map[string]interface{})
			for _, key := range []string{"args", "runAsUser", "runAsGroup", "readOnlyRootFilesystem", "secretProjections"} {
				delete(spec, key)
			}
			if err := admit(input); err != nil {
				t.Fatal(err)
			}
			defaultDeployment := desiredDeployment(t, engine, definition, input)
			writeDesiredFixture(t, "omitted", defaultDeployment)
			if defaultDeployment.Annotations["reloader.stakater.com/auto"] != "false" || len(defaultDeployment.Spec.Template.Annotations) != 0 {
				t.Fatal("workloads without projected inputs must not opt into input rollouts")
			}
			got := defaultDeployment.Spec.Template.Spec
			if len(got.Containers) != 1 || len(got.Containers[0].Args) != 0 || len(got.Containers[0].VolumeMounts) != 0 || len(got.Volumes) != 0 ||
				got.SecurityContext == nil || got.SecurityContext.RunAsUser == nil || *got.SecurityContext.RunAsUser != 1000 ||
				got.SecurityContext.RunAsGroup == nil || *got.SecurityContext.RunAsGroup != 1000 ||
				got.SecurityContext.FSGroup == nil || *got.SecurityContext.FSGroup != 1000 ||
				got.Containers[0].SecurityContext.ReadOnlyRootFilesystem == nil || *got.Containers[0].SecurityContext.ReadOnlyRootFilesystem {
				t.Fatal("omitted inputs changed effective identity, startup, root access or volume permissions")
			}
		})
		for _, tc := range []struct {
			name, key string
			value     interface{}
		}{
			{"root user", "runAsUser", int64(0)}, {"root group", "runAsGroup", int64(0)},
			{"negative identity", "runAsUser", int64(-1)}, {"oversized identity", "runAsGroup", int64(2147483648)},
			{"fractional identity", "runAsUser", 1.5}, {"string root flag", "readOnlyRootFilesystem", "true"},
			{"unknown command override", "command", []interface{}{"sh"}},
			{"argument expansion", "args", []interface{}{"$(UNTRUSTED)"}},
			{"NUL argument", "args", []interface{}{"before\x00after"}},
			{"oversized ASCII argument", "args", []interface{}{strings.Repeat("x", 257)}},
			{"oversized UTF8 argument", "args", []interface{}{strings.Repeat("é", 129)}},
			{"wrong argument type", "args", []interface{}{true}},
			{"too many arguments", "args", slices.Repeat([]interface{}{"literal"}, 33)},
			{"too many projections", "secretProjections", slices.Repeat([]interface{}{map[string]interface{}{
				"secretName": "input", "items": []interface{}{map[string]interface{}{"key": "a", "path": "a"}},
			}}, 2)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				input := candidate()
				input.Object["spec"].(map[string]interface{})[tc.key] = tc.value
				refused(t, input)
			})
		}
		for _, tc := range []struct {
			name, key string
			value     interface{}
		}{
			{"cross-namespace reference", "namespace", "other"},
			{"optional missing input", "optional", true},
			{"unsafe Secret name", "secretName", "../secret"},
			{"no selected keys", "items", []interface{}{}},
			{"duplicate key and path", "items", []interface{}{map[string]interface{}{"key": "a", "path": "one"}, map[string]interface{}{"key": "a", "path": "one"}}},
			{"duplicate key only", "items", []interface{}{map[string]interface{}{"key": "a", "path": "one"}, map[string]interface{}{"key": "a", "path": "two"}}},
			{"duplicate path only", "items", []interface{}{map[string]interface{}{"key": "a", "path": "one"}, map[string]interface{}{"key": "b", "path": "one"}}},
			{"traversal destination", "items", []interface{}{map[string]interface{}{"key": "a", "path": "../one"}}},
			{"missing selected key", "items", []interface{}{map[string]interface{}{"path": "one"}}},
			{"missing destination", "items", []interface{}{map[string]interface{}{"key": "a"}}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				input := candidate()
				projection := input.Object["spec"].(map[string]interface{})["secretProjections"].([]interface{})[0].(map[string]interface{})
				projection[tc.key] = tc.value
				refused(t, input)
			})
		}
		t.Run("exact UTF8 byte boundary preserves repeated arguments", func(t *testing.T) {
			input := candidate()
			value := strings.Repeat("é", 128)
			input.Object["spec"].(map[string]interface{})["args"] = []interface{}{value, value}
			if err := admit(input); err != nil {
				t.Fatal(err)
			}
			got := desiredDeployment(t, engine, definition, input)
			if !slices.Equal(got.Spec.Template.Spec.Containers[0].Args, []string{value, value}) {
				t.Fatal("admission or expression evaluation changed literal ordered repeated arguments")
			}
		})
	})
	for _, tc := range []struct {
		name, expression, want string
	}{
		{"unknown instance field", "${schema.spec.compilerFixtureMissing}", "undefined field"},
		{"wrong output type", "${schema.spec.port}", `expression "schema.spec.port" returns type "int" but expected "string"`},
		{"disabled conditional omission", "${omit()}", "omit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := definition.DeepCopy()
			// Image is a real typed string field in the committed Deployment.
			mutateImage(t, input, tc.expression)
			_, err := compile(t, input)
			if err == nil || !strings.Contains(strings.ToLower(err.Error()), tc.want) {
				t.Fatalf("expected %q compiler refusal, got %v", tc.want, err)
			}
		})
	}
	t.Run("empty graph is rejected", func(t *testing.T) {
		input := definition.DeepCopy()
		input.Spec.Resources = nil
		got, err := compile(t, input)
		if err == nil && completeWebApp(got) == nil {
			t.Fatal("empty input must not report a successful compile")
		}
	})
	t.Run("missing child is not complete coverage", func(t *testing.T) {
		input := definition.DeepCopy()
		input.Spec.Resources = input.Spec.Resources[:1]
		got, err := compile(t, input)
		// KRO accepts partial graphs. The platform's coverage check must not.
		if err != nil {
			t.Fatal(err)
		}
		if completeWebApp(got) == nil {
			t.Fatal("a partial graph must never claim all three children")
		}
	})
}

func webAppServed(resources *metav1.APIResourceList) bool {
	if resources == nil || resources.GroupVersion != "kro.run/v1alpha1" {
		return false
	}
	for _, resource := range resources.APIResources {
		if resource.Name == "webapps" && resource.Kind == "WebApp" && resource.Namespaced {
			return true
		}
	}
	return false
}

func TestWebAppDiscoveryRequiresGeneratedResource(t *testing.T) {
	for _, tc := range []struct {
		name     string
		resource metav1.APIResource
		want     bool
	}{
		{"preexisting graph resource", metav1.APIResource{Name: "resourcegraphdefinitions", Kind: "ResourceGraphDefinition"}, false},
		{"actual namespaced application", metav1.APIResource{Name: "webapps", Kind: "WebApp", Namespaced: true}, true},
		{"wrong kind", metav1.APIResource{Name: "webapps", Kind: "Other", Namespaced: true}, false},
		{"wrong scope", metav1.APIResource{Name: "webapps", Kind: "WebApp"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := webAppServed(&metav1.APIResourceList{GroupVersion: "kro.run/v1alpha1", APIResources: []metav1.APIResource{tc.resource}}); got != tc.want {
				t.Fatalf("generated API readiness = %v, want %v", got, tc.want)
			}
		})
	}
	if webAppServed(nil) {
		t.Fatal("missing discovery is not readiness")
	}
}

func newCompilerEnvironment(t *testing.T, crds []*extv1.CustomResourceDefinition) *envtest.Environment {
	t.Helper()
	existing := false
	assets := os.Getenv("KUBEBUILDER_ASSETS")
	if !filepath.IsAbs(assets) {
		t.Fatal("an absolute verified API-server asset directory is required")
	}
	return &envtest.Environment{
		UseExistingCluster:    &existing,
		BinaryAssetsDirectory: assets,
		// Per-binary TEST_ASSET_* variables outrank BinaryAssetsDirectory in
		// envtest. Explicit paths bind execution to the wrapper's verified archive.
		ControlPlane: envtest.ControlPlane{
			APIServer:   &envtest.APIServer{Path: filepath.Join(assets, "kube-apiserver")},
			Etcd:        &envtest.Etcd{Path: filepath.Join(assets, "etcd")},
			KubectlPath: filepath.Join(assets, "kubectl"),
		},
		ControlPlaneStartTimeout: time.Minute,
		ControlPlaneStopTimeout:  time.Minute,
		CRDs:                     crds,
	}
}

func startCompilerEnvironment(environment *envtest.Environment) (*rest.Config, error) {
	config, err := environment.Start()
	if err != nil {
		// Start can fail while installing CRDs after both processes are running.
		// The caller's successful-start cleanup has not been registered yet.
		return config, errors.Join(err, environment.Stop())
	}
	return config, nil
}

func TestVerifiedBinarySelection(t *testing.T) {
	assets := os.Getenv("KUBEBUILDER_ASSETS")
	if assets == "" {
		t.Fatal("verified API-server assets are required")
	}
	for _, name := range []string{"TEST_ASSET_KUBE_APISERVER", "TEST_ASSET_ETCD", "TEST_ASSET_KUBECTL"} {
		t.Setenv(name, filepath.Join(t.TempDir(), "unverified-override"))
	}
	environment := newCompilerEnvironment(t, nil)
	// Last-resort cleanup runs after the assertions, so a RED cleanup control
	// cannot leak its own generated certificates or processes.
	t.Cleanup(func() {
		if err := environment.Stop(); err != nil {
			t.Error(err)
		}
	})
	t.Cleanup(func() {
		if err := environment.Stop(); err != nil {
			t.Error(err)
		}
		if directory := environment.WebhookInstallOptions.LocalServingCertDir; directory != "" {
			if _, err := os.Stat(directory); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("generated serving certificates remain after cleanup: %v", err)
			}
		}
	})
	_, err := startCompilerEnvironment(environment)
	if err != nil {
		t.Errorf("ambient overrides must not prevent verified assets from starting: %v", err)
	}
	for name, got := range map[string]string{
		"kube-apiserver": environment.ControlPlane.GetAPIServer().Path,
		"etcd":           environment.ControlPlane.Etcd.Path,
		"kubectl":        environment.ControlPlane.KubectlPath,
	} {
		if want := filepath.Join(assets, name); got != want {
			t.Errorf("%s selected %q, want verified asset %q", name, got, want)
		}
	}
	if err == nil {
		if directory := environment.WebhookInstallOptions.LocalServingCertDir; directory == "" {
			t.Fatal("successful startup must exercise actual serving-certificate creation")
		} else if _, err := os.Stat(directory); err != nil {
			t.Fatalf("serving certificates were not created: %v", err)
		}
		// Exercise kubectl as well as the two long-running binaries.
		user, err := environment.AddUser(envtest.User{Name: "verified-asset-check"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		kubectl, err := user.Kubectl()
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := kubectl.Run("version", "--client"); err != nil {
			t.Errorf("verified kubectl did not run: %v", err)
		}
	}
}

func TestFailedStartupStopsControlPlane(t *testing.T) {
	var invalid extv1.CustomResourceDefinition
	readYAML(t, os.Getenv("GATEWAY_HTTPROUTE_CRD"), &invalid)
	invalid.Spec.Scope = "NotAValidScope"
	environment := newCompilerEnvironment(t, []*extv1.CustomResourceDefinition{&invalid})
	// Backstop only: assertions run before this cleanup, so it cannot mask a leak.
	t.Cleanup(func() {
		if err := environment.Stop(); err != nil {
			t.Error(err)
		}
	})
	config, err := startCompilerEnvironment(environment)
	if err == nil || !strings.Contains(err.Error(), "unable to install CRDs") {
		t.Fatalf("expected a real CRD admission failure after startup, got %v", err)
	}
	if config == nil || environment.ControlPlane.Etcd.URL == nil {
		t.Fatal("failure must follow an actual control-plane startup")
	}
	if directory := environment.WebhookInstallOptions.LocalServingCertDir; directory == "" {
		t.Fatal("failed CRD admission must follow actual serving-certificate creation")
	} else if _, err := os.Stat(directory); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("failed startup left generated serving certificates behind: %v", err)
	}
	for name, address := range map[string]string{
		"kube-apiserver": environment.ControlPlane.GetAPIServer().SecureServing.URL("https", "/").Host,
		"etcd":           environment.ControlPlane.Etcd.URL.Host,
	} {
		connection, dialErr := net.DialTimeout("tcp", address, time.Second)
		if dialErr == nil {
			_ = connection.Close()
			t.Errorf("%s still accepts connections after failed startup", name)
		}
	}
}

// secondsBeforeStopping is how long a replaced Pod keeps answering before it is told to stop.
const secondsBeforeStopping = 10

// waitBeforeStopping puts that wait into the Deployment of the previous graph, the one change that is
// meant to reach an existing WebApp. The comparison after it still refuses every other difference.
// Once the previous graph has the wait itself, this changes nothing.
func waitBeforeStopping(t *testing.T, deployment *unstructured.Unstructured) {
	t.Helper()
	path := []string{"spec", "template", "spec", "containers"}
	containers, found, err := unstructured.NestedSlice(deployment.Object, path...)
	if err != nil || !found || len(containers) != 1 {
		t.Fatalf("the previous Deployment has no single container: %v", err)
	}
	container, ok := containers[0].(map[string]interface{})
	if !ok {
		t.Fatal("the previous container is no object")
	}
	container["lifecycle"] = map[string]interface{}{
		"preStop": map[string]interface{}{"sleep": map[string]interface{}{"seconds": int64(secondsBeforeStopping)}},
	}
	if err := unstructured.SetNestedSlice(deployment.Object, containers, path...); err != nil {
		t.Fatal(err)
	}
}

// desiredDeployment evaluates every actual child in dependency order through the
// controller's instance runtime. Seeding observations from those desired objects
// proves expressions, not reconciliation.
func desiredDeployment(t *testing.T, engine *gecompiler.Compiler, definition *kroapi.ResourceGraphDefinition, instance *unstructured.Unstructured) *appsv1.Deployment {
	t.Helper()
	objects, ignored := resolveChildren(t, engine, definition, instance)
	if len(ignored) != 0 {
		t.Fatalf("required graph children were ignored: %v", ignored)
	}
	if len(objects) != 3 {
		t.Fatalf("expected the three WebApp children, resolved %d", len(objects))
	}
	object, found := objects["deployment"]
	if !found {
		t.Fatal("actual Deployment was not resolved")
	}
	data, err := json.Marshal(object.Object)
	if err != nil {
		t.Fatal(err)
	}
	deployment := &appsv1.Deployment{}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(deployment); err != nil {
		t.Fatalf("strict Deployment decoding: %v", err)
	}
	return deployment
}

func writeDesiredFixture(t *testing.T, name string, deployment *appsv1.Deployment) {
	t.Helper()
	directory := os.Getenv("PLATFORM_COMPILED_WEBAPP_DIR")
	if directory == "" {
		return
	}
	if !filepath.IsAbs(directory) {
		t.Fatal("an explicit absolute compiler fixture output directory is required")
	}
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(deployment)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, name+".json"), data, 0600); err != nil {
		t.Fatal(err)
	}
}

func completeWebApp(got *graph.Graph) error {
	if got == nil {
		return fmt.Errorf("no compiled graph")
	}
	var ids []string
	for id := range got.Resources {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	if !slices.Equal(ids, []string{"deployment", "httpRoute", "service"}) {
		return fmt.Errorf("incomplete graph: %v", ids)
	}
	if got.CRD == nil || got.CRD.Spec.Scope != extv1.NamespaceScoped ||
		got.CRD.Spec.Group != "kro.run" || got.CRD.Spec.Names.Kind != "WebApp" ||
		len(got.CRD.Spec.Versions) != 1 || got.CRD.Spec.Versions[0].Name != "v1alpha1" {
		return fmt.Errorf("missing or wrong generated WebApp API")
	}
	schema := got.CRD.Spec.Versions[0].Schema
	if schema == nil || schema.OpenAPIV3Schema == nil ||
		len(schema.OpenAPIV3Schema.Properties["spec"].Properties) == 0 {
		return fmt.Errorf("generated schema did not examine the instance fields")
	}
	return nil
}

func readYAML(t *testing.T, path string, target interface{}) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.UnmarshalStrict(data, target); err != nil {
		t.Fatal(err)
	}
}

func readGraph(t *testing.T, path string) *kroapi.ResourceGraphDefinition {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	definition, err := decodeGraph(data)
	if err != nil {
		t.Fatal(err)
	}
	return definition
}

func decodeGraph(data []byte) (*kroapi.ResourceGraphDefinition, error) {
	reader := yamlutil.NewYAMLReader(bufio.NewReader(bytes.NewReader(data)))
	document, err := reader.Read()
	if err != nil {
		return nil, fmt.Errorf("read WebApp graph: %w", err)
	}
	if _, err := reader.Read(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("WebApp graph must contain exactly one YAML document")
	}
	var definition kroapi.ResourceGraphDefinition
	if err := yaml.UnmarshalStrict(document, &definition); err != nil {
		return nil, err
	}
	if definition.APIVersion != "kro.run/v1alpha1" ||
		definition.Kind != "ResourceGraphDefinition" || definition.Name != "webapp.kro.run" {
		return nil, fmt.Errorf("expected the committed WebApp graph")
	}
	return &definition, nil
}

func TestDecodeGraph(t *testing.T) {
	valid := "apiVersion: kro.run/v1alpha1\nkind: ResourceGraphDefinition\nmetadata:\n  name: webapp.kro.run\nspec: {}\n"
	for _, tc := range []struct {
		name, body string
		wantError  bool
	}{
		{"valid identity", valid, false},
		{"empty", "", true},
		{"malformed YAML", "metadata: [", true},
		{"unknown typed field", valid + "unexpected: true\n", true},
		{"second document", valid + "---\nother: ignored\n", true},
		{"duplicate field", valid + "kind: ResourceGraphDefinition\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := decodeGraph([]byte(tc.body))
			if (err != nil) != tc.wantError {
				t.Fatalf("want error=%v, got %v", tc.wantError, err)
			}
		})
	}
}

func mutateImage(t *testing.T, input *kroapi.ResourceGraphDefinition, expression string) {
	t.Helper()
	if len(input.Spec.Resources) == 0 || input.Spec.Resources[0].ID != "deployment" {
		t.Fatal("Deployment fixture must be present")
	}
	var body map[string]interface{}
	if err := json.Unmarshal(input.Spec.Resources[0].Template.Raw, &body); err != nil {
		t.Fatal(err)
	}
	containers, found, err := unstructured.NestedSlice(body, "spec", "template", "spec", "containers")
	if err != nil || !found || len(containers) != 1 {
		t.Fatal("expected one actual application container")
	}
	container, ok := containers[0].(map[string]interface{})
	if !ok {
		t.Fatal("invalid application container")
	}
	container["image"] = expression
	if err := unstructured.SetNestedSlice(body, containers, "spec", "template", "spec", "containers"); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	input.Spec.Resources[0].Template.Raw = data
}
