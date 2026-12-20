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

func TestAWSWorkloadIdentityIssuerAdmission(t *testing.T) {
	root := os.Getenv("PLATFORM_TEST_ROOT")
	if !filepath.IsAbs(root) || os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Fatal("explicit source root and verified API-server assets are required")
	}
	const namespace = "aws"
	const denial = "Only Platform may manage its AWS workload identity issuer and readback."
	gvr := schema.GroupVersionResource{Group: "iam.aws.m.upbound.io", Version: "v1beta1", Resource: "openidconnectproviders"}
	preserveSpec := true
	crd := &extv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: gvr.Resource + "." + gvr.Group},
		Spec: extv1.CustomResourceDefinitionSpec{
			Group: gvr.Group,
			Names: extv1.CustomResourceDefinitionNames{Kind: "OpenIDConnectProvider", Plural: gvr.Resource},
			Scope: extv1.NamespaceScoped,
			Versions: []extv1.CustomResourceDefinitionVersion{{
				Name: gvr.Version, Served: true, Storage: true,
				Schema: &extv1.CustomResourceValidation{OpenAPIV3Schema: &extv1.JSONSchemaProps{
					Type: "object",
					Properties: map[string]extv1.JSONSchemaProps{
						"spec": {Type: "object", XPreserveUnknownFields: &preserveSpec},
					},
				}},
			}},
		},
	}
	environment := newCompilerEnvironment(t, []*extv1.CustomResourceDefinition{crd})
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
	rbac := api.RbacV1()
	var role rbacv1.Role
	var tenantBinding rbacv1.RoleBinding
	tenantDir := filepath.Join(root, "k8s/bases/infrastructure/tenants/aws")
	readYAML(t, filepath.Join(tenantDir, "role.yaml"), &role)
	readYAML(t, filepath.Join(tenantDir, "role-binding.yaml"), &tenantBinding)
	if _, err := rbac.Roles(namespace).Create(ctx, &role, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := rbac.RoleBindings(namespace).Create(ctx, &tenantBinding, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	policyDir := filepath.Join(root, "k8s/providers/hetzner/infrastructure/operations/aws-workload-identity")
	var policy admissionv1.ValidatingAdmissionPolicy
	var binding admissionv1.ValidatingAdmissionPolicyBinding
	readYAML(t, filepath.Join(policyDir, "validating-admission-policy-aws-workload-identity.yaml"), &policy)
	readYAML(t, filepath.Join(policyDir, "validating-admission-policy-binding-aws-workload-identity.yaml"), &binding)
	if _, err := api.AdmissionregistrationV1().ValidatingAdmissionPolicies().Create(ctx, &policy, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := api.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Create(ctx, &binding, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	tenantConfig := rest.CopyConfig(config)
	tenantConfig.Impersonate = rest.ImpersonationConfig{UserName: "system:serviceaccount:aws:aws"}
	tenant := dynamic.NewForConfigOrDie(tenantConfig).Resource(gvr).Namespace(namespace)
	platform := dynamic.NewForConfigOrDie(config).Resource(gvr).Namespace(namespace)
	var issuer, readback unstructured.Unstructured
	readYAML(t, filepath.Join(policyDir, "open-id-connect-provider.yaml"), &issuer)
	readYAML(t, filepath.Join(policyDir, "open-id-connect-provider-readback.yaml"), &readback)
	dryRun := metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}}
	rejected := func(err error) bool { return err != nil && strings.Contains(err.Error(), denial) }
	if err := wait.PollUntilContextCancel(ctx, 100*time.Millisecond, true, func(ctx context.Context) (bool, error) {
		_, err := tenant.Create(ctx, issuer.DeepCopy(), dryRun)
		return rejected(err), nil
	}); err != nil {
		t.Fatal("the API server never enforced the reserved AWS issuer")
	}

	ordinary := issuer.DeepCopy()
	ordinary.SetName("tenant-issuer")
	if err := unstructured.SetNestedField(ordinary.Object, "https://oidc.eks.eu-west-1.amazonaws.com/id/example", "spec", "forProvider", "url"); err != nil {
		t.Fatal(err)
	}
	if _, err := tenant.Create(ctx, ordinary, dryRun); err != nil {
		t.Fatalf("the tenant could not register its own issuer: %v", err)
	}
	aliasURL := issuer.DeepCopy()
	aliasURL.SetName("tenant-url-alias")
	aliasAtCreation := issuer.DeepCopy()
	aliasAtCreation.SetName("tenant-creation-alias")
	issuerURL, found, err := unstructured.NestedString(aliasAtCreation.Object, "spec", "forProvider", "url")
	if err != nil || !found {
		t.Fatal("the Platform issuer needs a URL")
	}
	unstructured.RemoveNestedField(aliasAtCreation.Object, "spec", "forProvider", "url")
	if err := unstructured.SetNestedField(aliasAtCreation.Object, issuerURL, "spec", "initProvider", "url"); err != nil {
		t.Fatal(err)
	}
	aliasARN := ordinary.DeepCopy()
	aliasARN.SetName("tenant-arn-alias")
	aliasARN.SetAnnotations(readback.GetAnnotations())
	for _, candidate := range []*unstructured.Unstructured{&readback, aliasURL, aliasAtCreation, aliasARN} {
		if _, err := tenant.Create(ctx, candidate, dryRun); !rejected(err) {
			t.Fatalf("tenant registration of %q must be rejected by the issuer policy: %v", candidate.GetName(), err)
		}
	}
	for _, candidate := range []*unstructured.Unstructured{&issuer, &readback, aliasAtCreation, aliasARN} {
		owned, err := platform.Create(ctx, candidate, metav1.CreateOptions{})
		if err != nil {
			t.Fatalf("Platform could not apply %q: %v", candidate.GetName(), err)
		}
		owned.SetAnnotations(nil)
		owned.Object["spec"] = ordinary.DeepCopy().Object["spec"]
		if _, err := tenant.Update(ctx, owned, metav1.UpdateOptions{}); !rejected(err) {
			t.Fatalf("tenant update of %q must be rejected even when it clears the reserved target: %v", owned.GetName(), err)
		}
		if err := tenant.Delete(ctx, owned.GetName(), metav1.DeleteOptions{}); !rejected(err) {
			t.Fatalf("tenant deletion of %q must be rejected by the issuer policy: %v", owned.GetName(), err)
		}
	}
}
