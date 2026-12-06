package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/clientcmd"
)

var (
	helmReleases = schema.GroupVersionResource{Group: "helm.toolkit.fluxcd.io", Version: "v2", Resource: "helmreleases"}
	sources      = schema.GroupVersionResource{Group: "source.toolkit.fluxcd.io", Version: "v1", Resource: "ocirepositories"}
	fluxRoots    = schema.GroupVersionResource{Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Resource: "kustomizations"}
	certificates = schema.GroupVersionResource{Group: "cert-manager.io", Version: "v1", Resource: "certificates"}
	crds         = schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}
	deployments  = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	pods         = schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	secrets      = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}

	sourceSHA = regexp.MustCompile(`^[a-f0-9]{40}$`)
	revision  = regexp.MustCompile(`^latest@sha256:[a-f0-9]{64}$`)
)

const operation = "retire-origin-ca-release"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	if !confirmedDispatch(os.Getenv) || len(os.Args) != 1 {
		return errors.New("the named first production retirement dispatch is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	config, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		clientcmd.NewDefaultClientConfigLoadingRules(), &clientcmd.ConfigOverrides{CurrentContext: "admin@prod"},
	).ClientConfig()
	if err != nil {
		return errors.New("the protected production client is unavailable")
	}
	config.Timeout = 15 * time.Second
	client, err := dynamic.NewForConfig(config)
	if err != nil {
		return errors.New("the protected production client is invalid")
	}
	if err := retire(ctx, client, requireCurrentSource); err != nil {
		return err
	}
	fmt.Println("ORIGIN_CA_RELEASE=ABSENT certificate_readiness=verified")
	return nil
}

func confirmedDispatch(env func(string) string) bool {
	for key, expected := range map[string]string{
		"GITHUB_ACTIONS": "true", "GITHUB_REPOSITORY": "devantler-tech/platform", "GITHUB_REF": "refs/heads/main",
		"GITHUB_WORKFLOW_REF": "devantler-tech/platform/.github/workflows/retire-origin-ca-release.yaml@refs/heads/main",
		"GITHUB_EVENT_NAME":   "workflow_dispatch", "GITHUB_RUN_ATTEMPT": "1", "GITHUB_ACTOR": "devantler",
		"GITHUB_TRIGGERING_ACTOR": "devantler", "RUNNER_ENVIRONMENT": "github-hosted",
		"PROD_OPERATION": operation, "PROD_OPERATION_CONFIRM": operation,
	} {
		if env(key) != expected {
			return false
		}
	}
	return sourceSHA.MatchString(env("GITHUB_SHA"))
}

func requireCurrentSource(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "git", "ls-remote", "--exit-code",
		"https://github.com/devantler-tech/platform.git", "refs/heads/main").Output()
	if err != nil || strings.TrimSpace(string(out)) != os.Getenv("GITHUB_SHA")+"\trefs/heads/main" {
		return errors.New("main changed before orphan retirement")
	}
	return nil
}

func retire(ctx context.Context, client dynamic.Interface, requireMain func(context.Context) error) error {
	before, err := readPrerequisites(ctx, client)
	if err != nil {
		return err
	}
	releases := client.Resource(helmReleases).Namespace(releaseNS)
	release, err := releases.Get(ctx, releaseName, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		return confirmRetirement(ctx, client, before)
	case err != nil:
		return errors.New("the orphaned HelmRelease could not be read")
	}
	if !expectedRelease(release) {
		return errors.New("the HelmRelease no longer matches the retired Origin CA release")
	}
	if release.GetDeletionTimestamp() != nil {
		return waitAndVerifyRetirement(ctx, client, releases, release.GetUID(), before)
	}
	if err := inactiveController(ctx, client); err != nil {
		return err
	}
	stored, err := client.Resource(secrets).Namespace(releaseNS).Get(ctx, releaseStored, metav1.GetOptions{})
	if err != nil || qualifyInstalledRelease(stored) != nil {
		return errInstalledChart
	}
	// All guards are read with the ordinary production lock held. Check the
	// serving certificate path again before the only write.
	checked, err := readPrerequisites(ctx, client)
	if err != nil {
		return err
	}
	if !checked.includes(before) {
		return errors.New("the Flux owner or a serving certificate changed")
	}
	if err := requireMain(ctx); err != nil {
		return err
	}
	active, err := protectedOrphan(ctx, client)
	if err != nil {
		return err
	}
	if active.fluxRevision != checked.fluxRevision || active.rootUID != checked.rootUID {
		return errors.New("the verified Flux owner changed before deletion")
	}
	uid, resourceVersion := release.GetUID(), release.GetResourceVersion()
	policy := metav1.DeletePropagationForeground
	err = releases.Delete(ctx, releaseName, metav1.DeleteOptions{
		Preconditions:     &metav1.Preconditions{UID: &uid, ResourceVersion: &resourceVersion},
		PropagationPolicy: &policy,
	})
	if err != nil && !apierrors.IsNotFound(err) {
		return errors.New("the exact HelmRelease deletion was not accepted")
	}
	return waitAndVerifyRetirement(ctx, client, releases, uid, before)
}

func waitAndVerifyRetirement(ctx context.Context, client dynamic.Interface, releases dynamic.ResourceInterface, uid types.UID, before prereqs) error {
	if err := wait.PollUntilContextTimeout(ctx, 5*time.Second, 8*time.Minute, true, func(ctx context.Context) (bool, error) {
		got, err := releases.Get(ctx, releaseName, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		if err != nil || got.GetUID() != uid || got.GetDeletionTimestamp() == nil {
			return false, errors.New("retirement no longer observes the original terminating HelmRelease")
		}
		return false, nil
	}); err != nil {
		return errors.New("the HelmRelease finalizer has not completed")
	}
	return confirmRetirement(ctx, client, before)
}

func expectedRelease(hr *unstructured.Unstructured) bool {
	history, _, _ := unstructured.NestedSlice(hr.Object, "status", "history")
	replicas, found, _ := unstructured.NestedInt64(hr.Object, "spec", "values", "controller", "replicaCount")
	if hr.GetUID() == "" || hr.GetResourceVersion() == "" ||
		hr.GetLabels()["kustomize.toolkit.fluxcd.io/name"] != "infrastructure-controllers" ||
		hr.GetLabels()["kustomize.toolkit.fluxcd.io/namespace"] != "flux-system" ||
		hr.GetAnnotations()["kustomize.toolkit.fluxcd.io/prune"] != "disabled" ||
		field(hr, "spec", "chartRef", "kind") != "OCIRepository" ||
		field(hr, "spec", "chartRef", "name") != releaseName ||
		!found || replicas != 0 || len(history) == 0 {
		return false
	}
	for key, expected := range map[string]string{"releaseName": releaseName, "targetNamespace": releaseNS, "storageNamespace": releaseNS} {
		if got := field(hr, "spec", key); got != "" && got != expected {
			return false
		}
	}
	installed, ok := history[0].(map[string]any)
	if !ok {
		return false
	}
	v := &unstructured.Unstructured{Object: installed}
	version, _, _ := unstructured.NestedInt64(installed, "version")
	return field(v, "name") == releaseName && field(v, "namespace") == releaseNS &&
		field(v, "chartName") == releaseName && field(v, "ociDigest") == chartDigest &&
		field(v, "status") == "deployed" && version == 6 && field(hr, "status", "storageNamespace") == releaseNS
}
