// Command discard-offboarding-test-volumes deletes the two released volumes that the
// project-removal trial (#7926) left behind. They hold made-up data only.
//
// It follows "To discard the data" in docs/adr/storage-retention.md: set the reclaim
// policy of each volume to Delete, and the CSI provisioner removes the storage and the
// PersistentVolume. Both volumes are checked before either one is changed.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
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

const (
	project         = "offboarding-test"
	longhornSystem  = "longhorn-system"
	reclaimPolicy   = "persistentVolumeReclaimPolicy"
	operationWindow = 5 * time.Minute
)

var (
	namespaces  = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
	volumes     = schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumes"}
	attachments = schema.GroupVersionResource{Group: "storage.k8s.io", Version: "v1", Resource: "volumeattachments"}
	longhorn    = schema.GroupVersionResource{Group: "longhorn.io", Version: "v1beta2", Resource: "volumes"}
)

// target pins one volume. The claim's UID is part of the volume's name.
type target struct{ name, uid, claim, claimUID, longhornUID string }

var targets = []target{
	{
		name:        "pvc-17c67553-bbce-4503-8f5b-cb239b7fc48d",
		uid:         "2b5631f3-97ba-4cd4-8d64-6fa8e1351068",
		claim:       "offboarding-test-db-1",
		claimUID:    "17c67553-bbce-4503-8f5b-cb239b7fc48d",
		longhornUID: "b8c1102f-95e3-4740-be84-629d42a08a44",
	},
	{
		name:        "pvc-d4b54c98-9a77-4279-9631-1cb529dd320a",
		uid:         "a4994432-38f6-4625-b20c-8e32e124c3d5",
		claim:       "offboarding-test-1",
		claimUID:    "d4b54c98-9a77-4279-9631-1cb529dd320a",
		longhornUID: "2683fdfd-0f0a-4179-8524-c79a8049324b",
	},
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	if len(os.Args) != 2 || os.Args[1] != "apply" || os.Getenv("KUBECONFIG") == "" {
		return fmt.Errorf("run through the protected discard-offboarding-test-volumes workflow")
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
	ctx, cancel := context.WithTimeout(context.Background(), operationWindow)
	defer cancel()
	if err := discard(ctx, kube, 2*time.Second); err != nil {
		return err
	}
	fmt.Println("Verified both trial volumes and their storage are absent.")
	return nil
}

func discard(ctx context.Context, kube dynamic.Interface, poll time.Duration) error {
	if _, err := kube.Resource(namespaces).Get(ctx, project, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		if err != nil {
			return fmt.Errorf("read the trial namespace: %w", err)
		}
		return fmt.Errorf("the trial namespace exists again")
	}
	present := make([]*unstructured.Unstructured, len(targets))
	for i, t := range targets {
		pv, err := check(ctx, kube, t)
		if err != nil {
			return fmt.Errorf("%s: %w", t.name, err)
		}
		present[i] = pv
	}
	for i, t := range targets {
		if present[i] == nil {
			continue
		}
		if err := release(ctx, kube, t, present[i]); err != nil {
			return fmt.Errorf("%s: %w", t.name, err)
		}
	}
	for _, t := range targets {
		if err := waitGone(ctx, kube, t, poll); err != nil {
			return fmt.Errorf("%s: verify removal: %w", t.name, err)
		}
	}
	return nil
}

// check returns the volume when it is exactly the released one the trial left, or nil
// when an earlier run already removed it. A leftover Longhorn volume without its
// PersistentVolume is refused: it needs a person.
func check(ctx context.Context, kube dynamic.Interface, t target) (*unstructured.Unstructured, error) {
	storage, err := kube.Resource(longhorn).Namespace(longhornSystem).Get(ctx, t.name, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("read the Longhorn volume: %w", err)
	}
	storageGone := apierrors.IsNotFound(err)
	pv, err := kube.Resource(volumes).Get(ctx, t.name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if !storageGone {
			return nil, fmt.Errorf("the storage outlived its PersistentVolume")
		}
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the PersistentVolume: %w", err)
	}
	for _, want := range []struct {
		value string
		path  []string
	}{
		{t.uid, []string{"metadata", "uid"}},
		{"Released", []string{"status", "phase"}},
		{"longhorn-v2", []string{"spec", "storageClassName"}},
		{"driver.longhorn.io", []string{"spec", "csi", "driver"}},
		{t.name, []string{"spec", "csi", "volumeHandle"}},
		{project, []string{"spec", "claimRef", "namespace"}},
		{t.claim, []string{"spec", "claimRef", "name"}},
		{t.claimUID, []string{"spec", "claimRef", "uid"}},
	} {
		if text(pv, want.path...) != want.value {
			return nil, fmt.Errorf("unexpected %s", strings.Join(want.path, "."))
		}
	}
	if policy := text(pv, "spec", reclaimPolicy); policy != "Retain" && policy != "Delete" {
		return nil, fmt.Errorf("unexpected reclaim policy")
	}
	if !storageGone && (string(storage.GetUID()) != t.longhornUID || text(storage, "status", "state") != "detached") {
		return nil, fmt.Errorf("the Longhorn volume is not the detached trial volume")
	}
	attached, err := kube.Resource(attachments).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list volume attachments: %w", err)
	}
	for i := range attached.Items {
		if text(&attached.Items[i], "spec", "source", "persistentVolumeName") == t.name {
			return nil, fmt.Errorf("the volume is attached")
		}
	}
	return pv, nil
}

// release changes the policy only if the volume is still the exact object that was checked.
func release(ctx context.Context, kube dynamic.Interface, t target, pv *unstructured.Unstructured) error {
	if text(pv, "spec", reclaimPolicy) == "Delete" {
		return nil
	}
	patch, err := json.Marshal([]map[string]any{
		{"op": "test", "path": "/metadata/uid", "value": t.uid},
		{"op": "test", "path": "/metadata/resourceVersion", "value": pv.GetResourceVersion()},
		{"op": "test", "path": "/spec/" + reclaimPolicy, "value": "Retain"},
		{"op": "replace", "path": "/spec/" + reclaimPolicy, "value": "Delete"},
	})
	if err != nil {
		return err
	}
	if _, err := kube.Resource(volumes).Patch(ctx, t.name, types.JSONPatchType, patch, metav1.PatchOptions{}); err != nil {
		return fmt.Errorf("set the reclaim policy: %w", err)
	}
	return nil
}

func waitGone(ctx context.Context, kube dynamic.Interface, t target, poll time.Duration) error {
	return wait.PollUntilContextCancel(ctx, poll, true, func(ctx context.Context) (bool, error) {
		for _, get := range []func() error{
			func() error {
				_, err := kube.Resource(volumes).Get(ctx, t.name, metav1.GetOptions{})
				return err
			},
			func() error {
				_, err := kube.Resource(longhorn).Namespace(longhornSystem).Get(ctx, t.name, metav1.GetOptions{})
				return err
			},
		} {
			if err := get(); !apierrors.IsNotFound(err) {
				return false, err
			}
		}
		return true, nil
	})
}

func text(object *unstructured.Unstructured, path ...string) string {
	value, _, err := unstructured.NestedString(object.Object, path...)
	if err != nil {
		return ""
	}
	return value
}
