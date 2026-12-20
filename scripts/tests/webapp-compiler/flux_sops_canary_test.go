package compiler_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	authv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

func TestFluxSOPSCanaryTokenAdmission(t *testing.T) {
	root := os.Getenv("PLATFORM_TEST_ROOT")
	if !filepath.IsAbs(root) || os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Fatal("explicit source root and verified API-server assets are required")
	}
	const namespace = "flux-system"
	const accountName = "flux-sops-canary"
	const controllerName = "kustomize-controller"
	const audience = "https://openbao-arc.openbao.svc.cluster.local:8204"
	const denial = "Only Flux may request a token for the SOPS canary at the approved OpenBao address."
	environment := newCompilerEnvironment(t, nil)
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
	bootstrap := filepath.Join(root, "k8s/clusters/prod/bootstrap")
	var account corev1.ServiceAccount
	readYAML(t, filepath.Join(bootstrap, "service-account-flux-sops-canary.yaml"), &account)
	if account.Name != accountName || account.Namespace != namespace || account.AutomountServiceAccountToken == nil || *account.AutomountServiceAccountToken {
		t.Fatal("Flux SOPS needs its own ServiceAccount with token automount disabled")
	}
	if _, err := api.CoreV1().ServiceAccounts(namespace).Create(ctx, &account, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	rbac := api.RbacV1()
	roleName := "fixture-flux-token-creator"
	if _, err := rbac.Roles(namespace).Create(ctx, &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: roleName},
		Rules: []rbacv1.PolicyRule{{
			APIGroups: []string{""}, Resources: []string{"serviceaccounts/token"}, Verbs: []string{"create"},
			ResourceNames: []string{accountName},
		}},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	for _, requester := range []string{controllerName, "other-controller"} {
		if _, err := rbac.RoleBindings(namespace).Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: requester},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: roleName},
			Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Namespace: namespace, Name: requester}},
		}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	var policy admissionv1.ValidatingAdmissionPolicy
	var binding admissionv1.ValidatingAdmissionPolicyBinding
	readYAML(t, filepath.Join(bootstrap, "validating-admission-policy-flux-sops-canary.yaml"), &policy)
	readYAML(t, filepath.Join(bootstrap, "validating-admission-policy-binding-flux-sops-canary.yaml"), &binding)
	if _, err := api.AdmissionregistrationV1().ValidatingAdmissionPolicies().Create(ctx, &policy, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := api.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Create(ctx, &binding, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	requestToken := func(ctx context.Context, requester string, audiences ...string) (*authv1.TokenRequest, error) {
		clientConfig := rest.CopyConfig(config)
		clientConfig.Impersonate = rest.ImpersonationConfig{UserName: "system:serviceaccount:" + namespace + ":" + requester}
		accounts := kubernetes.NewForConfigOrDie(clientConfig).CoreV1().ServiceAccounts(namespace)
		return accounts.CreateToken(ctx, accountName, &authv1.TokenRequest{
			Spec: authv1.TokenRequestSpec{Audiences: audiences},
		}, metav1.CreateOptions{})
	}
	if err := wait.PollUntilContextCancel(ctx, 100*time.Millisecond, true, func(ctx context.Context) (bool, error) {
		_, err := requestToken(ctx, "other-controller", audience)
		return err != nil && strings.Contains(err.Error(), denial), nil
	}); err != nil {
		t.Fatal("the API server did not enforce the reserved Flux token")
	}
	if result, err := requestToken(ctx, controllerName, audience); err != nil || result.Status.Token == "" {
		t.Fatalf("Flux could not request its approved token: %v", err)
	}
	if _, err := requestToken(ctx, controllerName, audience, "https://other.invalid"); err == nil || !strings.Contains(err.Error(), denial) {
		t.Fatalf("the API server did not reject an expanded audience: %v", err)
	}
}
