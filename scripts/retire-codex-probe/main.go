// Command retire-codex-probe removes the detached first-generation canary Job.
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	namespace     = "codex-engineer"
	probe         = "codex-engineer-probe"
	fluxNamespace = "flux-system"
	fluxOwner     = "infrastructure"
	fluxPrefix    = "kustomize.toolkit.fluxcd.io/"
)

var (
	jobs           = schema.GroupVersionResource{Group: "batch", Version: "v1", Resource: "jobs"}
	pods           = schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	pvcs           = schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumeclaims"}
	kustomizations = schema.GroupVersionResource{
		Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Resource: "kustomizations",
	}
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	if len(os.Args) != 2 || os.Args[1] != "apply" || os.Getenv("KUBECONFIG") == "" {
		return fmt.Errorf("run through the protected retire-codex-probe workflow")
	}
	config, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		&clientcmd.ClientConfigLoadingRules{ExplicitPath: os.Getenv("KUBECONFIG")},
		&clientcmd.ConfigOverrides{CurrentContext: "admin@prod"},
	).ClientConfig()
	if err != nil || config.Insecure || !strings.HasPrefix(config.Host, "https://") {
		return fmt.Errorf("production Kubernetes configuration unavailable")
	}
	kube, err := dynamic.NewForConfig(config)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if err := retire(ctx, kube); err != nil {
		return err
	}
	fmt.Println("Verified the old probe and its Pods are absent and both sign-in claims are bound.")
	return nil
}

func retire(ctx context.Context, kube dynamic.Interface) error {
	if err := verifyInventory(ctx, kube); err != nil {
		return err
	}
	probeJobs := kube.Resource(jobs).Namespace(namespace)
	job, err := probeJobs.Get(ctx, probe, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return verifyDependents(ctx, kube)
	}
	if err != nil {
		return fmt.Errorf("read old probe: %w", err)
	}
	if err := verifyJob(job); err != nil {
		return err
	}
	if err := verifyDependents(ctx, kube); err != nil {
		return err
	}

	uid, version := job.GetUID(), job.GetResourceVersion()
	// The expected Job has no Pods. Keep any unrelated objects outside this removal.
	policy := metav1.DeletePropagationOrphan
	if err := probeJobs.Delete(ctx, probe, metav1.DeleteOptions{
		Preconditions:     &metav1.Preconditions{UID: &uid, ResourceVersion: &version},
		PropagationPolicy: &policy,
	}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete verified old probe: %w", err)
	}
	err = wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
		current, err := probeJobs.Get(ctx, probe, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
			return true, nil
		case err != nil:
			return false, err
		case current.GetUID() != uid:
			return false, fmt.Errorf("old probe was replaced during removal")
		default:
			return false, nil
		}
	})
	if err != nil {
		return fmt.Errorf("verify old probe removal: %w", err)
	}
	return verifyDependents(ctx, kube)
}

func verifyInventory(ctx context.Context, kube dynamic.Interface) error {
	owner, err := kube.Resource(kustomizations).Namespace(fluxNamespace).Get(ctx, fluxOwner, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("read infrastructure inventory: %w", err)
	}
	generation, _, err := unstructured.NestedInt64(owner.Object, "status", "observedGeneration")
	if err != nil || generation != owner.GetGeneration() || !conditionTrue(owner, "Ready") {
		return fmt.Errorf("infrastructure inventory is not current and ready")
	}
	entries, _, err := unstructured.NestedSlice(owner.Object, "status", "inventory", "entries")
	if err != nil || len(entries) == 0 {
		return fmt.Errorf("infrastructure inventory is unavailable")
	}
	for _, entry := range entries {
		item, ok := entry.(map[string]any)
		if !ok {
			return fmt.Errorf("invalid infrastructure inventory entry")
		}
		id, ok := item["id"].(string)
		if !ok || id == "" || id == namespace+"_"+probe+"_batch_Job" {
			return fmt.Errorf("infrastructure inventory does not prove that the probe is detached")
		}
	}
	return nil
}

func verifyDependents(ctx context.Context, kube dynamic.Interface) error {
	list, err := kube.Resource(pods).Namespace(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list canary Pods: %w", err)
	}
	for _, pod := range list.Items {
		labels := pod.GetLabels()
		if labels["batch.kubernetes.io/job-name"] == probe || labels["job-name"] == probe {
			return fmt.Errorf("a Pod labeled for the old probe is still present")
		}
		for _, owner := range pod.GetOwnerReferences() {
			if owner.Kind == "Job" && owner.Name == probe {
				return fmt.Errorf("a Pod owned by the old probe is still present")
			}
		}
	}
	for _, name := range []string{"sign-in", "sign-in-v2"} {
		claim, err := kube.Resource(pvcs).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("read sign-in claim %s: %w", name, err)
		}
		phase, _, err := unstructured.NestedString(claim.Object, "status", "phase")
		if err != nil || phase != "Bound" || claim.GetDeletionTimestamp() != nil {
			return fmt.Errorf("sign-in claim %s is not stably bound", name)
		}
	}
	return nil
}

func verifyJob(job *unstructured.Unstructured) error {
	labels := job.GetLabels()
	if job.GetName() != probe || job.GetNamespace() != namespace ||
		job.GetUID() == "" || job.GetResourceVersion() == "" ||
		job.GetDeletionTimestamp() != nil || len(job.GetFinalizers()) != 0 || len(job.GetOwnerReferences()) != 0 ||
		labels[fluxPrefix+"name"] != fluxOwner || labels[fluxPrefix+"namespace"] != fluxNamespace ||
		job.GetAnnotations()[fluxPrefix+"prune"] != "disabled" {
		return fmt.Errorf("unexpected identity or ownership for the detached first-generation Job")
	}
	succeeded, _, err := unstructured.NestedInt64(job.Object, "status", "succeeded")
	if err != nil || succeeded != 1 || !conditionTrue(job, "Complete") {
		return fmt.Errorf("old probe is not successfully complete")
	}
	for _, field := range []string{"active", "terminating", "failed"} {
		count, _, err := unstructured.NestedInt64(job.Object, "status", field)
		if err != nil || count != 0 {
			return fmt.Errorf("old probe has unexpected %s Pods", field)
		}
	}
	return nil
}

func conditionTrue(object *unstructured.Unstructured, name string) bool {
	conditions, _, err := unstructured.NestedSlice(object.Object, "status", "conditions")
	if err != nil {
		return false
	}
	for _, entry := range conditions {
		condition, ok := entry.(map[string]any)
		if ok && condition["type"] == name {
			return condition["status"] == "True"
		}
	}
	return false
}
