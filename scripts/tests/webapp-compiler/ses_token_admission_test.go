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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

func TestBusinessSiteSESTokenAdmission(t *testing.T) {
	root := os.Getenv("PLATFORM_TEST_ROOT")
	if !filepath.IsAbs(root) {
		t.Fatal("an absolute fixture source root is required")
	}
	dir := filepath.Join(root, "k8s/bases/infrastructure/cluster-policies/best-practices")
	var policy admissionv1.ValidatingAdmissionPolicy
	var binding admissionv1.ValidatingAdmissionPolicyBinding
	readYAML(t, filepath.Join(dir, "restrict-business-site-ses-token-requests.yaml"), &policy)
	readYAML(t, filepath.Join(dir, "bind-business-site-ses-token-request-policy.yaml"), &binding)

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
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	const namespace = "business-site"
	const account = "business-site-ses"
	const audience = "sts.amazonaws.com"
	if _, err := api.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: namespace},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	accounts := api.CoreV1().ServiceAccounts(namespace)
	for _, name := range []string{account, "ordinary-fixture"} {
		if _, err := accounts.Create(ctx, &corev1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{Name: name},
		}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	pod, err := api.CoreV1().Pods(namespace).Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "business-site-fixture"},
		Spec: corev1.PodSpec{
			ServiceAccountName: account,
			NodeName:           "fixture-node",
			Containers:         []corev1.Container{{Name: "web", Image: "example.invalid/not-executed:v1"}},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	registration := api.AdmissionregistrationV1()
	if _, err := registration.ValidatingAdmissionPolicies().Create(ctx, &policy, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := registration.ValidatingAdmissionPolicyBindings().Create(ctx, &binding, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	tokenRequest := func(audiences ...string) *authv1.TokenRequest {
		return &authv1.TokenRequest{Spec: authv1.TokenRequestSpec{
			Audiences: audiences,
			BoundObjectRef: &authv1.BoundObjectReference{
				APIVersion: "v1", Kind: "Pod", Name: pod.Name, UID: pod.UID,
			},
		}}
	}
	policyDenied := func(err error) bool {
		return apierrors.IsInvalid(err) && strings.Contains(err.Error(), policy.Name)
	}
	// Policy and binding evaluation starts after the API server's watch caches
	// observe both objects. Check for this specific admission verdict.
	if err := wait.PollUntilContextCancel(ctx, 100*time.Millisecond, true, func(ctx context.Context) (bool, error) {
		_, err := accounts.CreateToken(ctx, account, tokenRequest(audience), metav1.CreateOptions{})
		if err != nil && !policyDenied(err) {
			return false, err
		}
		return policyDenied(err), nil
	}); err != nil {
		t.Fatalf("the API server did not deny a non-kubelet request: %v", err)
	}

	// The disposable server authorizes the requests independently of the policy.
	// These identities exercise the node claim checks without needing a kubelet.
	nodeConfig := rest.CopyConfig(config)
	nodeConfig.Impersonate = rest.ImpersonationConfig{
		UserName: "system:node:fixture-node",
		Groups:   []string{"system:masters", "system:nodes"},
	}
	node := kubernetes.NewForConfigOrDie(nodeConfig).CoreV1().ServiceAccounts(namespace)
	for _, tc := range []struct {
		name    string
		request *authv1.TokenRequest
	}{
		{name: "unbound", request: &authv1.TokenRequest{Spec: authv1.TokenRequestSpec{Audiences: []string{audience}}}},
		{name: "different audience", request: tokenRequest("fixture.invalid")},
		{name: "both services at once", request: tokenRequest(audience, "sts.platform.devantler.tech")},
		{name: "additional audience", request: tokenRequest(audience, "fixture.invalid")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := node.CreateToken(ctx, account, tc.request, metav1.CreateOptions{}); !policyDenied(err) {
				t.Fatalf("expected the token policy to deny the request: %v", err)
			}
		})
	}
	for _, service := range []string{audience, "sts.platform.devantler.tech"} {
		if result, err := node.CreateToken(ctx, account, tokenRequest(service), metav1.CreateOptions{}); err != nil || result.Status.Token == "" {
			t.Fatalf("a kubelet could not get the Pod-bound token for %s: %v", service, err)
		}
	}
	ordinary := &authv1.TokenRequest{Spec: authv1.TokenRequestSpec{Audiences: []string{"fixture.invalid"}}}
	if result, err := accounts.CreateToken(ctx, "ordinary-fixture", ordinary, metav1.CreateOptions{}); err != nil || result.Status.Token == "" {
		t.Fatalf("the policy affected an ordinary service account: %v", err)
	}
}
