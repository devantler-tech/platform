package compiler_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

func TestSESWorkloadIdentityReadbackAdmission(t *testing.T) {
	root := os.Getenv("PLATFORM_TEST_ROOT")
	if !filepath.IsAbs(root) || os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Fatal("explicit source root and verified API-server assets are required")
	}
	const namespace = "aws"
	const group = "sesv2.aws.m.upbound.io"
	const version = "v1beta1"
	const denial = "Only Platform may manage the SES workload identity readback."
	resources := []struct{ resource, kind, manifest string }{
		{"emailidentities", "EmailIdentity", "email-identity-readback.yaml"},
		{"emailidentitymailfromattributes", "EmailIdentityMailFromAttributes", "email-identity-mail-from-attributes-readback.yaml"},
	}
	preserveSpec := true
	var crds []*extv1.CustomResourceDefinition
	for _, resource := range resources {
		crds = append(crds, &extv1.CustomResourceDefinition{
			ObjectMeta: metav1.ObjectMeta{Name: resource.resource + "." + group},
			Spec: extv1.CustomResourceDefinitionSpec{
				Group: group,
				Names: extv1.CustomResourceDefinitionNames{Kind: resource.kind, Plural: resource.resource},
				Scope: extv1.NamespaceScoped,
				Versions: []extv1.CustomResourceDefinitionVersion{{
					Name: version, Served: true, Storage: true,
					Schema: &extv1.CustomResourceValidation{OpenAPIV3Schema: &extv1.JSONSchemaProps{
						Type: "object",
						Properties: map[string]extv1.JSONSchemaProps{
							"spec": {Type: "object", XPreserveUnknownFields: &preserveSpec},
						},
					}},
				}},
			},
		})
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
	api := kubernetes.NewForConfigOrDie(config)
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	if _, err := api.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	tenantDir := filepath.Join(root, "k8s/bases/infrastructure/tenants/aws")
	var role rbacv1.Role
	var tenantBinding rbacv1.RoleBinding
	readYAML(t, filepath.Join(tenantDir, "role.yaml"), &role)
	readYAML(t, filepath.Join(tenantDir, "role-binding.yaml"), &tenantBinding)
	if _, err := api.RbacV1().Roles(namespace).Create(ctx, &role, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := api.RbacV1().RoleBindings(namespace).Create(ctx, &tenantBinding, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "k8s/providers/hetzner/infrastructure/operations/aws-ses-workload-identity")
	var policy admissionv1.ValidatingAdmissionPolicy
	var binding admissionv1.ValidatingAdmissionPolicyBinding
	readYAML(t, filepath.Join(path, "validating-admission-policy-ses-workload-identity.yaml"), &policy)
	readYAML(t, filepath.Join(path, "validating-admission-policy-binding-ses-workload-identity.yaml"), &binding)
	if _, err := api.AdmissionregistrationV1().ValidatingAdmissionPolicies().Create(ctx, &policy, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := api.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Create(ctx, &binding, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	tenantConfig := rest.CopyConfig(config)
	tenantConfig.Impersonate = rest.ImpersonationConfig{UserName: "system:serviceaccount:aws:aws"}
	tenantClient := dynamic.NewForConfigOrDie(tenantConfig)
	platformClient := dynamic.NewForConfigOrDie(config)
	rejected := func(err error) bool { return err != nil && strings.Contains(err.Error(), denial) }
	dryRun := metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}}
	for _, resource := range resources {
		t.Run(resource.kind, func(t *testing.T) {
			gvr := schema.GroupVersionResource{Group: group, Version: version, Resource: resource.resource}
			tenant := tenantClient.Resource(gvr).Namespace(namespace)
			platform := platformClient.Resource(gvr).Namespace(namespace)
			var readback unstructured.Unstructured
			readYAML(t, filepath.Join(path, resource.manifest), &readback)
			policies, _, err := unstructured.NestedStringSlice(readback.Object, "spec", "managementPolicies")
			if err != nil || len(policies) != 1 || policies[0] != "Observe" {
				t.Fatal("the SES workload identity readback must stay observe-only")
			}
			identity, _, err := unstructured.NestedString(readback.Object, "spec", "providerConfigRef", "name")
			if err != nil || identity != "ses-workload-identity-canary" {
				t.Fatal("the SES readback must use the dedicated workload identity")
			}
			if err := wait.PollUntilContextCancel(ctx, 100*time.Millisecond, true, func(ctx context.Context) (bool, error) {
				_, err := tenant.Create(ctx, readback.DeepCopy(), dryRun)
				return rejected(err), nil
			}); err != nil {
				t.Fatal("the API server did not reserve the SES workload identity readback")
			}
			alias := readback.DeepCopy()
			alias.SetName("tenant-mail-identity")
			if _, err := tenant.Create(ctx, alias.DeepCopy(), dryRun); !rejected(err) {
				t.Fatalf("the tenant could use the reserved canary configuration: %v", err)
			}
			for _, candidate := range []*unstructured.Unstructured{&readback, alias} {
				created, err := platform.Create(ctx, candidate.DeepCopy(), metav1.CreateOptions{})
				if err != nil {
					t.Fatalf("Platform could not create the readback: %v", err)
				}
				if err := unstructured.SetNestedField(created.Object, "default", "spec", "providerConfigRef", "name"); err != nil {
					t.Fatal(err)
				}
				if _, err := tenant.Update(ctx, created, metav1.UpdateOptions{}); !rejected(err) {
					t.Fatalf("the tenant could change the readback configuration: %v", err)
				}
				if err := tenant.Delete(ctx, created.GetName(), metav1.DeleteOptions{}); !rejected(err) {
					t.Fatalf("the tenant could delete the reserved readback: %v", err)
				}
			}
			ordinary := readback.DeepCopy()
			ordinary.SetName("company-mail-domain")
			if err := unstructured.SetNestedField(ordinary.Object, "default", "spec", "providerConfigRef", "name"); err != nil {
				t.Fatal(err)
			}
			if _, err := tenant.Create(ctx, ordinary, dryRun); err != nil {
				t.Fatalf("the tenant could not reconcile its existing SES resource: %v", err)
			}
		})
	}
}
