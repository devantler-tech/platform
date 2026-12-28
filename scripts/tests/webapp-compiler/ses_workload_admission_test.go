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
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

func TestBusinessSiteSESWorkloadAdmission(t *testing.T) {
	root := os.Getenv("PLATFORM_TEST_ROOT")
	if !filepath.IsAbs(root) {
		t.Fatal("an absolute fixture source root is required")
	}
	dir := filepath.Join(root, "k8s/providers/hetzner/apps/business-site-ses")
	policies := filepath.Join(root, "k8s/bases/infrastructure/cluster-policies/best-practices")
	var mutation admissionv1.MutatingAdmissionPolicy
	var mutationBinding admissionv1.MutatingAdmissionPolicyBinding
	var guard admissionv1.ValidatingAdmissionPolicy
	var guardBinding admissionv1.ValidatingAdmissionPolicyBinding
	var account corev1.ServiceAccount
	readYAML(t, filepath.Join(dir, "mutating-admission-policy.yaml"), &mutation)
	readYAML(t, filepath.Join(dir, "mutating-admission-policy-binding.yaml"), &mutationBinding)
	readYAML(t, filepath.Join(policies, "restrict-business-site-ses-workload.yaml"), &guard)
	readYAML(t, filepath.Join(policies, "bind-business-site-ses-workload-policy.yaml"), &guardBinding)
	readYAML(t, filepath.Join(dir, "service-account.yaml"), &account)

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
	const namespace = "business-site"
	const accountName = "business-site-ses"
	const foreign = "other-tenant"
	for _, ns := range []string{namespace, foreign} {
		if _, err := api.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: ns},
		}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if account.Namespace != namespace || account.Name != accountName ||
		account.AutomountServiceAccountToken == nil || *account.AutomountServiceAccountToken {
		t.Fatal("the dedicated account differs or permits automatic API token mounts")
	}
	if _, err := api.CoreV1().ServiceAccounts(namespace).Create(ctx, &account, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	as := func(name string) kubernetes.Interface {
		fixture := rest.CopyConfig(config)
		fixture.Impersonate = rest.ImpersonationConfig{UserName: name, Groups: []string{"system:masters"}}
		return kubernetes.NewForConfigOrDie(fixture)
	}
	kro := as("system:serviceaccount:kro-system:kro")
	deployer := as("system:serviceaccount:kube-system:deployment-controller")
	replicator := as("system:serviceaccount:kube-system:replicaset-controller")
	base := func(name string) *appsv1.Deployment {
		return &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{
				"kro.run/instance-kind": "WebApp", "kro.run/instance-name": "business-site", "kro.run/node-id": "deployment",
			}},
			Spec: appsv1.DeploymentSpec{
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": name}},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app.kubernetes.io/name": name}},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{
							Name: "business-site", Image: "example.invalid/not-executed:v1",
							VolumeMounts: []corev1.VolumeMount{{Name: "webapp-inputs", MountPath: "/run/webapp-inputs", ReadOnly: true}},
						}},
						Volumes: []corev1.Volume{{Name: "webapp-inputs",
							VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "fixture-inputs"}}}},
					},
				},
			},
		}
	}
	dryRun := metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}}
	deployments := kro.AppsV1().Deployments(namespace)
	admission := api.AdmissionregistrationV1()
	if _, err := admission.ValidatingAdmissionPolicies().Create(ctx, &guard, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := admission.ValidatingAdmissionPolicyBindings().Create(ctx, &guardBinding, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := admission.MutatingAdmissionPolicies().Create(ctx, &mutation, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	desired := base(namespace)
	desired.TypeMeta = metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"}
	before, err := json.Marshal(desired)
	if err != nil {
		t.Fatal(err)
	}
	disabled, err := deployments.Patch(ctx, namespace, types.ApplyPatchType, before, metav1.PatchOptions{FieldManager: "kro"})
	if err != nil || disabled.Spec.Template.Spec.ServiceAccountName != "" || len(disabled.Spec.Template.Spec.Volumes) != 1 {
		t.Fatalf("the unbound policy affected the existing workload: %v", err)
	}
	if _, err := admission.MutatingAdmissionPolicyBindings().Create(ctx, &mutationBinding, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	desired.Spec.Template.Spec.Containers[0].Image = "example.invalid/not-executed:v2"
	patch, err := json.Marshal(desired)
	if err != nil {
		t.Fatal(err)
	}
	var active *appsv1.Deployment
	if err := wait.PollUntilContextCancel(ctx, 100*time.Millisecond, true, func(ctx context.Context) (bool, error) {
		active, err = deployments.Patch(ctx, namespace, types.ApplyPatchType, patch, metav1.PatchOptions{FieldManager: "kro"})
		return err == nil && active.Spec.Template.Spec.ServiceAccountName == accountName, err
	}); err != nil {
		t.Fatalf("the real Deployment admission did not bind the workload identity: %v", err)
	}
	checkSESProjection(t, active.Spec.Template.Spec)

	refused := func(err error) bool {
		return apierrors.IsInvalid(err) && strings.Contains(err.Error(), guard.Name)
	}
	denied := func(err error) {
		t.Helper()
		if !refused(err) {
			t.Fatalf("expected the workload admission policy to refuse the operation: %v", err)
		}
	}
	forged := base(namespace)
	forged.Spec.Template.Spec.ServiceAccountName = accountName
	data, err := json.Marshal(map[string]appsv1.DeploymentSpec{"spec": forged.Spec})
	if err != nil {
		t.Fatal(err)
	}
	// The API server refreshes validating and mutating policies on separate
	// timers, so an active mutation does not prove that the guard is enforced.
	// Wait for its own refusal before relying on any later verdict.
	if err := wait.PollUntilContextCancel(ctx, 100*time.Millisecond, true, func(ctx context.Context) (bool, error) {
		_, err := api.AppsV1().Deployments(namespace).Patch(ctx, namespace, types.MergePatchType,
			data, metav1.PatchOptions{DryRun: []string{metav1.DryRunAll}})
		if err != nil && !refused(err) {
			return false, err
		}
		return refused(err), nil
	}); err != nil {
		t.Fatalf("the workload admission policy did not refuse a forged identity: %v", err)
	}

	repeat, err := deployments.Patch(ctx, namespace, types.ApplyPatchType, patch, metav1.PatchOptions{FieldManager: "kro"})
	if err != nil {
		t.Fatal(err)
	}
	checkSESProjection(t, repeat.Spec.Template.Spec)
	if repeat.Generation != active.Generation {
		t.Fatal("an unchanged WebApp apply rolled the Deployment again")
	}
	repeat.Spec.Template.Annotations = map[string]string{"fixture/reload": "v1"}
	reloader := as("system:serviceaccount:reloader:reloader")
	if _, err := reloader.AppsV1().Deployments(namespace).Update(ctx, repeat, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("the admission policy refused a template annotation update: %v", err)
	}
	for _, item := range []struct {
		name string
		ns   string
		api  kubernetes.Interface
	}{
		{name: namespace, ns: foreign, api: kro},
		{name: "another-workload", ns: namespace, api: kro},
		{name: "another-author", ns: namespace, api: api},
	} {
		ordinary, err := item.api.AppsV1().Deployments(item.ns).Create(ctx, base(item.name), dryRun)
		if err != nil || ordinary.Spec.Template.Spec.ServiceAccountName != "" || len(ordinary.Spec.Template.Spec.Volumes) != 1 {
			t.Fatalf("the projection affected an unrelated Deployment: %v", err)
		}
	}
	controller := true
	replica := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{Name: "business-site-fixture", OwnerReferences: []metav1.OwnerReference{{
			APIVersion: "apps/v1", Kind: "Deployment", Name: namespace, UID: "fixture-deployment", Controller: &controller,
		}}},
		Spec: appsv1.ReplicaSetSpec{Selector: active.Spec.Selector, Template: active.Spec.Template},
	}
	if _, err := deployer.AppsV1().ReplicaSets(namespace).Create(ctx, replica, dryRun); err != nil {
		t.Fatalf("the authorized Deployment controller could not create the ReplicaSet: %v", err)
	}
	_, err = api.AppsV1().ReplicaSets(namespace).Create(ctx, replica, dryRun)
	denied(err)
	differentParent := replica.DeepCopy()
	differentParent.OwnerReferences[0].Name = "another-deployment"
	_, err = deployer.AppsV1().ReplicaSets(namespace).Create(ctx, differentParent, dryRun)
	denied(err)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "business-site-fixture-pod", OwnerReferences: []metav1.OwnerReference{{
			APIVersion: "apps/v1", Kind: "ReplicaSet", Name: replica.Name, UID: "fixture-replicaset", Controller: &controller,
		}}},
		Spec: active.Spec.Template.Spec,
	}
	if _, err := replicator.CoreV1().Pods(namespace).Create(ctx, pod, dryRun); err != nil {
		t.Fatalf("the authorized ReplicaSet controller could not create the Pod: %v", err)
	}
	_, err = api.CoreV1().Pods(namespace).Create(ctx, pod, dryRun)
	denied(err)

	// The daily project code check runs as the same account, from a Job, and may
	// hold a proof for the token broker but never a mail token.
	jobs := as("system:serviceaccount:kube-system:job-controller")
	check := func(owner, audience string) *corev1.Pod {
		automount := false
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "project-code-check-fixture", OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "batch/v1", Kind: "Job", Name: owner, UID: "fixture-job", Controller: &controller,
			}}},
			Spec: corev1.PodSpec{
				ServiceAccountName: accountName, AutomountServiceAccountToken: &automount, RestartPolicy: corev1.RestartPolicyNever,
				Containers: []corev1.Container{{Name: "check", Image: "example.invalid/not-executed:v1"}},
				Volumes: []corev1.Volume{{Name: "identity", VolumeSource: corev1.VolumeSource{
					Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{{
						ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Audience: audience, Path: "token"},
					}}},
				}}},
			},
		}
	}
	const (
		checkJob = "business-site-project-code-check-29000000"
		broker   = "sts.platform.devantler.tech"
	)
	if _, err := jobs.CoreV1().Pods(namespace).Create(ctx, check(checkJob, broker), dryRun); err != nil {
		t.Fatalf("the Job controller could not create the project code check: %v", err)
	}
	withMail := check(checkJob, broker)
	withMail.Spec.Volumes = append(withMail.Spec.Volumes, check(checkJob, "sts.amazonaws.com").Spec.Volumes...)
	withMail.Spec.Volumes[1].Name = "mail"
	for _, item := range []struct {
		name string
		api  kubernetes.Interface
		pod  *corev1.Pod
	}{
		{name: "another author", api: api, pod: check(checkJob, broker)},
		{name: "another Job", api: jobs, pod: check("business-site-another-job", broker)},
		{name: "a mail token", api: jobs, pod: check(checkJob, "sts.amazonaws.com")},
		{name: "a mail token beside the proof", api: jobs, pod: withMail},
		{name: "an API server token", api: jobs, pod: check(checkJob, "")},
	} {
		_, err := item.api.CoreV1().Pods(namespace).Create(ctx, item.pod, dryRun)
		if !refused(err) {
			t.Errorf("the project code check admitted %s: %v", item.name, err)
		}
	}
}

func checkSESProjection(t *testing.T, spec corev1.PodSpec) {
	t.Helper()
	if spec.AutomountServiceAccountToken == nil || *spec.AutomountServiceAccountToken ||
		len(spec.Volumes) != 2 || len(spec.Containers) != 1 || len(spec.Containers[0].VolumeMounts) != 2 {
		t.Fatal("the Deployment must preserve its existing inputs and add one identity mount")
	}
	volume := spec.Volumes[1]
	p := volume.Projected
	if spec.Volumes[0].Name != "webapp-inputs" || volume.Name != "ses-identity" || p == nil ||
		p.DefaultMode == nil || *p.DefaultMode != 0440 || len(p.Sources) != 2 {
		t.Fatal("the dedicated projection differs")
	}
	token := p.Sources[0].ServiceAccountToken
	if token == nil || token.Audience != "sts.amazonaws.com" || token.Path != "token" ||
		token.ExpirationSeconds == nil || *token.ExpirationSeconds != 3600 {
		t.Fatal("the Pod must request one rotating STS token")
	}
	proof := p.Sources[1].ServiceAccountToken
	if proof == nil || proof.Audience != "sts.platform.devantler.tech" || proof.Path != "broker-token" ||
		proof.ExpirationSeconds == nil || *proof.ExpirationSeconds != 600 {
		t.Fatal("the Pod must request one short-lived proof for the GitHub token broker")
	}
	mounts := spec.Containers[0].VolumeMounts
	if mounts[0].Name != "webapp-inputs" || mounts[1].Name != "ses-identity" ||
		mounts[1].MountPath != "/run/ses-identity" || !mounts[1].ReadOnly || mounts[1].SubPath != "" {
		t.Fatal("the rotating token must be mounted as a read-only directory")
	}
}
