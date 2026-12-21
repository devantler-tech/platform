package compiler_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	authv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

func TestCustomerMailIdentityAdmission(t *testing.T) {
	root := os.Getenv("PLATFORM_TEST_ROOT")
	if !filepath.IsAbs(root) {
		t.Fatal("an absolute fixture source root is required")
	}
	const namespace = "customer-identity"
	const accountName = "customer-identity-ses"
	const audience = "sts.amazonaws.com"
	const ownershipDenial = "mail account belongs to the ZITADEL release"
	const projectionDenial = "mail relay sidecar may mount"
	const tokenDenial = "Only kubelets may request Pod-bound STS tokens"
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
	if _, err := api.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: namespace},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	var account corev1.ServiceAccount
	readYAML(t, filepath.Join(root, "k8s/providers/hetzner/apps/customer-identity-ses/service-account.yaml"), &account)
	if account.Name != accountName || account.Namespace != namespace ||
		account.AutomountServiceAccountToken == nil || *account.AutomountServiceAccountToken {
		t.Fatal("the mail relay requires its own account without a default token mount")
	}
	accounts := api.CoreV1().ServiceAccounts(namespace)
	if _, err := accounts.Create(ctx, &account, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	policyDir := filepath.Join(root, "k8s/bases/infrastructure/cluster-policies/best-practices")
	admission := api.AdmissionregistrationV1()
	for _, name := range []string{"workload", "token-requests"} {
		var policy admissionv1.ValidatingAdmissionPolicy
		var binding admissionv1.ValidatingAdmissionPolicyBinding
		readYAML(t, filepath.Join(policyDir, "restrict-customer-identity-ses-"+name+".yaml"), &policy)
		bindingName := "bind-customer-identity-ses-workload-policy.yaml"
		if name == "token-requests" {
			bindingName = "bind-customer-identity-ses-token-request-policy.yaml"
		}
		readYAML(t, filepath.Join(policyDir, bindingName), &binding)
		if _, err := admission.ValidatingAdmissionPolicies().Create(ctx, &policy, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := admission.ValidatingAdmissionPolicyBindings().Create(ctx, &binding, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}

	as := func(name string, groups ...string) kubernetes.Interface {
		fixture := rest.CopyConfig(config)
		fixture.Impersonate = rest.ImpersonationConfig{UserName: name, Groups: append([]string{"system:masters"}, groups...)}
		return kubernetes.NewForConfigOrDie(fixture)
	}
	candidate := mailRelayDeployment(accountName, audience)
	dryRun := metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}}
	deployer := as("system:serviceaccount:flux-system:helm-controller").AppsV1().Deployments(namespace)
	unrelated := as("unrelated-fixture").AppsV1().Deployments(namespace)
	if err := wait.PollUntilContextCancel(ctx, 100*time.Millisecond, true, func(ctx context.Context) (bool, error) {
		_, err := unrelated.Create(ctx, candidate, dryRun)
		return err != nil && strings.Contains(err.Error(), ownershipDenial), nil
	}); err != nil {
		t.Fatal("the API server never enforced the reserved Deployment identity")
	}
	if _, err := deployer.Create(ctx, candidate, dryRun); err != nil {
		t.Fatalf("the named Helm release could not reserve the relay token: %v", err)
	}
	for _, test := range []struct {
		name   string
		mutate func(*corev1.PodSpec)
	}{
		{"main container borrows the token", func(spec *corev1.PodSpec) {
			spec.Containers[0].VolumeMounts = spec.InitContainers[0].VolumeMounts
		}},
		{"wrong audience", func(spec *corev1.PodSpec) {
			spec.Volumes[0].Projected.Sources[0].ServiceAccountToken.Audience = "different"
		}},
		{"relay not pinned", func(spec *corev1.PodSpec) {
			spec.InitContainers[0].Image = "ghcr.io/devantler-tech/platform-zitadel-ses-relay:latest"
		}},
		{"host network", func(spec *corev1.PodSpec) {
			spec.HostNetwork = true
		}},
		{"another projected identity", func(spec *corev1.PodSpec) {
			extra := *spec.Volumes[0].DeepCopy()
			extra.Name = "extra-token"
			spec.Volumes = append(spec.Volumes, extra)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			bad := candidate.DeepCopy()
			test.mutate(&bad.Spec.Template.Spec)
			if _, err := deployer.Create(ctx, bad, dryRun); err == nil || !strings.Contains(err.Error(), projectionDenial) {
				t.Fatalf("expected the relay projection to be refused: %v", err)
			}
		})
	}
	controller := true
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "zitadel-fixture", OwnerReferences: []metav1.OwnerReference{{
			APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "zitadel-fixture", UID: "fixture-controller", Controller: &controller,
		}}},
		Spec: *candidate.Spec.Template.Spec.DeepCopy(),
	}
	pod.Spec.NodeName = "fixture-node"
	pod, err = as("system:serviceaccount:kube-system:replicaset-controller").CoreV1().Pods(namespace).Create(ctx, pod, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("the replica controller could not start the dedicated relay: %v", err)
	}
	token := &authv1.TokenRequest{Spec: authv1.TokenRequestSpec{
		Audiences: []string{audience},
		BoundObjectRef: &authv1.BoundObjectReference{
			APIVersion: "v1", Kind: "Pod", Name: pod.Name, UID: pod.UID,
		},
	}}
	if _, err := accounts.CreateToken(ctx, accountName, token, metav1.CreateOptions{}); err == nil || !strings.Contains(err.Error(), tokenDenial) {
		t.Fatalf("a non-node identity could request the relay token: %v", err)
	}
	kubelet := as("system:node:fixture-node", "system:nodes").CoreV1().ServiceAccounts(namespace)
	if _, err := kubelet.CreateToken(ctx, accountName, token, metav1.CreateOptions{}); err != nil {
		t.Fatalf("the kubelet could not project the relay token: %v", err)
	}
	token.Spec.Audiences = append(token.Spec.Audiences, "additional")
	if _, err := kubelet.CreateToken(ctx, accountName, token, metav1.CreateOptions{}); err == nil || !strings.Contains(err.Error(), tokenDenial) {
		t.Fatalf("the kubelet could request an additional relay token audience: %v", err)
	}
}

func mailRelayDeployment(account, audience string) *appsv1.Deployment {
	disabled := false
	duration := int64(3600)
	restart := corev1.ContainerRestartPolicyAlways
	labels := map[string]string{"app.kubernetes.io/name": "zitadel"}
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "zitadel", Labels: map[string]string{
			"helm.toolkit.fluxcd.io/name": "zitadel", "helm.toolkit.fluxcd.io/namespace": "customer-identity",
		}},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					ServiceAccountName: account, AutomountServiceAccountToken: &disabled,
					Containers: []corev1.Container{{Name: "zitadel", Image: "example.invalid/not-executed:v1"}},
					InitContainers: []corev1.Container{{
						Name:          "ses-relay",
						Image:         "ghcr.io/devantler-tech/platform-zitadel-ses-relay@sha256:" + strings.Repeat("a", 64),
						RestartPolicy: &restart,
						VolumeMounts:  []corev1.VolumeMount{{Name: "ses-identity", MountPath: "/var/run/secrets/aws", ReadOnly: true}},
					}},
					Volumes: []corev1.Volume{{
						Name: "ses-identity",
						VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{{
							ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Audience: audience, ExpirationSeconds: &duration, Path: "token"},
						}}}},
					}},
				},
			},
		},
	}
}
