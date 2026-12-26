package compiler_test

import (
	"context"
	"encoding/json"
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
	"k8s.io/apimachinery/pkg/util/strategicpatch"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/yaml"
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
	candidate := mailRelayDeployment(t, root)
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

	// Kyverno may add placement fields to the same request before the guard sees it.
	running, err := deployer.Create(ctx, candidate, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	running.Spec.Template.Annotations = map[string]string{"fixture/reload": "v1"}
	running.Spec.Template.Spec.TopologySpreadConstraints = []corev1.TopologySpreadConstraint{{
		MaxSkew: 1, TopologyKey: "kubernetes.io/hostname", WhenUnsatisfiable: corev1.ScheduleAnyway,
		LabelSelector: running.Spec.Selector,
	}}
	reloader := as("system:serviceaccount:reloader:reloader").AppsV1().Deployments(namespace)
	restarted, err := reloader.Update(ctx, running, metav1.UpdateOptions{})
	if err != nil {
		t.Fatalf("the admission policy refused a restart: %v", err)
	}
	for name, change := range map[string]func(*corev1.PodSpec){
		"relay arguments": func(spec *corev1.PodSpec) {
			spec.InitContainers[0].Args = append(spec.InitContainers[0].Args, "--added")
		},
		"image": func(spec *corev1.PodSpec) { spec.Containers[0].Image = "example.invalid/other:v1" },
		"environment": func(spec *corev1.PodSpec) {
			spec.Containers[0].Env = append(spec.Containers[0].Env, corev1.EnvVar{Name: "ADDED"})
		},
		"volumes":      func(spec *corev1.PodSpec) { spec.Volumes = append(spec.Volumes, corev1.Volume{Name: "added"}) },
		"account":      func(spec *corev1.PodSpec) { spec.ServiceAccountName = "default" },
		"host network": func(spec *corev1.PodSpec) { spec.HostNetwork = true },
		"host aliases": func(spec *corev1.PodSpec) {
			spec.HostAliases = []corev1.HostAlias{{IP: "192.0.2.1", Hostnames: []string{"example.invalid"}}}
		},
		"assigned node": func(spec *corev1.PodSpec) { spec.NodeName = "fixture-node" },
	} {
		changed := restarted.DeepCopy()
		change(&changed.Spec.Template.Spec)
		if _, err := reloader.Update(ctx, changed, metav1.UpdateOptions{DryRun: []string{metav1.DryRunAll}}); err == nil || !strings.Contains(err.Error(), ownershipDenial) {
			t.Fatalf("a restart could also change the %s: %v", name, err)
		}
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

// mailRelayDeployment is the ZITADEL Deployment as the committed Helm
// post-render patch leaves it, so admission judges what production runs.
func mailRelayDeployment(t *testing.T, root string) *appsv1.Deployment {
	t.Helper()
	var operations []struct {
		Path  string `json:"path"`
		Value []struct {
			Kustomize struct {
				Patches []struct {
					Target struct{ Group, Version, Kind, Name string } `json:"target"`
					Patch  string                                      `json:"patch"`
				} `json:"patches"`
			} `json:"kustomize"`
		} `json:"value"`
	}
	data, err := os.ReadFile(filepath.Join(root, "k8s/providers/hetzner/apps/customer-identity/patches/run-mail-relay.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(data, &operations); err != nil {
		t.Fatal(err)
	}
	if len(operations) != 1 || operations[0].Path != "/spec/postRenderers" || len(operations[0].Value) != 1 ||
		len(operations[0].Value[0].Kustomize.Patches) != 1 {
		t.Fatal("the mail relay needs exactly one post-render patch")
	}
	target := operations[0].Value[0].Kustomize.Patches[0].Target
	if target.Group != "apps" || target.Version != "v1" || target.Kind != "Deployment" || target.Name != "zitadel" {
		t.Fatalf("the mail relay patch must target the ZITADEL Deployment, not %+v", target)
	}
	labels := map[string]string{"app.kubernetes.io/name": "zitadel"}
	base, err := json.Marshal(&appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "zitadel", Labels: map[string]string{
			"helm.toolkit.fluxcd.io/name": "zitadel", "helm.toolkit.fluxcd.io/namespace": "customer-identity",
		}},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					ServiceAccountName: "zitadel",
					Containers:         []corev1.Container{{Name: "zitadel", Image: "example.invalid/not-executed:v1"}},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	patch, err := yaml.YAMLToJSON([]byte(operations[0].Value[0].Kustomize.Patches[0].Patch))
	if err != nil {
		t.Fatal(err)
	}
	merged, err := strategicpatch.StrategicMergePatch(base, patch, appsv1.Deployment{})
	if err != nil {
		t.Fatal(err)
	}
	var deployment appsv1.Deployment
	if err := json.Unmarshal(merged, &deployment); err != nil {
		t.Fatal(err)
	}
	return &deployment
}
