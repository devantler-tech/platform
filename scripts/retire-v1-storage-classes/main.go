// Command retire-v1-storage-classes deletes the storage classes for Longhorn's V1
// engine that Git no longer declares but nothing removes (#5582). Longhorn made
// "longhorn" itself, and "email-encrypted" is protected from pruning.
//
// A class holds no data. Still, every check runs before the first deletion: a class
// that a claim or volume names, or that Longhorn or Flux would bring back, stops the run.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/clientcmd"
)

var (
	classes        = schema.GroupVersionResource{Group: "storage.k8s.io", Version: "v1", Resource: "storageclasses"}
	claims         = schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumeclaims"}
	volumes        = schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumes"}
	configMaps     = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	kustomizations = schema.GroupVersionResource{Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Resource: "kustomizations"}

	retired = []string{"email-encrypted", "longhorn"}
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	if len(os.Args) != 2 || os.Args[1] != "apply" || os.Getenv("KUBECONFIG") == "" {
		return errors.New("run through the protected retire-v1-storage-classes workflow")
	}
	config, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		&clientcmd.ClientConfigLoadingRules{ExplicitPath: os.Getenv("KUBECONFIG")},
		&clientcmd.ConfigOverrides{CurrentContext: "admin@prod"},
	).ClientConfig()
	if err != nil || config.Insecure || !strings.HasPrefix(config.Host, "https://") {
		return errors.New("production Kubernetes configuration unavailable")
	}
	kube, err := dynamic.NewForConfig(config)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	deleted, err := retire(ctx, kube)
	fmt.Printf("V1_STORAGE_CLASSES deleted=%d\n", deleted)
	return err
}

// retire deletes the classes that are still there and returns how many it deleted.
func retire(ctx context.Context, kube dynamic.Interface) (int, error) {
	var present []*unstructured.Unstructured
	for _, name := range retired {
		class, err := kube.Resource(classes).Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return 0, fmt.Errorf("read class %s: %w", name, err)
		}
		provisioner, _, _ := unstructured.NestedString(class.Object, "provisioner")
		engine, _, _ := unstructured.NestedString(class.Object, "parameters", "dataEngine")
		if provisioner != "driver.longhorn.io" || engine != "v1" {
			return 0, fmt.Errorf("class %s is not one for the V1 engine", name)
		}
		if class.GetAnnotations()["storageclass.kubernetes.io/is-default-class"] == "true" {
			return 0, fmt.Errorf("class %s is the default class", name)
		}
		present = append(present, class)
	}
	if err := unused(ctx, kube); err != nil {
		return 0, err
	}
	if err := undeclared(ctx, kube); err != nil {
		return 0, err
	}
	for i, class := range present {
		uid, version := class.GetUID(), class.GetResourceVersion()
		err := kube.Resource(classes).Delete(ctx, class.GetName(), metav1.DeleteOptions{
			Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &version},
		})
		if err != nil && !apierrors.IsNotFound(err) {
			return i, fmt.Errorf("delete class %s: %w", class.GetName(), err)
		}
		if _, err := kube.Resource(classes).Get(ctx, class.GetName(), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			return i, fmt.Errorf("class %s is not confirmed gone", class.GetName())
		}
	}
	return len(present), nil
}

// unused refuses while a claim or volume names one of the classes.
func unused(ctx context.Context, kube dynamic.Interface) error {
	for _, resource := range []schema.GroupVersionResource{claims, volumes} {
		list, err := kube.Resource(resource).List(ctx, metav1.ListOptions{})
		if err != nil {
			return fmt.Errorf("list %s: %w", resource.Resource, err)
		}
		if len(list.Items) == 0 {
			return fmt.Errorf("the list of %s is empty", resource.Resource)
		}
		for _, item := range list.Items {
			class, _, _ := unstructured.NestedString(item.Object, "spec", "storageClassName")
			// Kubernetes reads this older place for the class before the one in the spec.
			legacy := item.GetAnnotations()["volume.beta.kubernetes.io/storage-class"]
			for _, name := range []string{class, legacy} {
				if slices.Contains(retired, name) {
					return fmt.Errorf("one of the %s still names class %s", resource.Resource, name)
				}
			}
		}
	}
	return nil
}

// undeclared refuses while something would bring a class back: Longhorn does so from
// its ConfigMap, and Flux for everything in its inventory.
func undeclared(ctx context.Context, kube dynamic.Interface) error {
	_, err := kube.Resource(configMaps).Namespace("longhorn-system").Get(ctx, "longhorn-storageclass", metav1.GetOptions{})
	if err == nil {
		return errors.New("a class is still declared by Longhorn itself")
	}
	if !apierrors.IsNotFound(err) {
		return fmt.Errorf("read Longhorn's own class: %w", err)
	}
	list, err := kube.Resource(kustomizations).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list the Flux inventories: %w", err)
	}
	if len(list.Items) == 0 {
		return errors.New("the list of Flux inventories is empty")
	}
	declaring := map[string]bool{}
	for _, item := range list.Items {
		entries, _, _ := unstructured.NestedSlice(item.Object, "status", "inventory", "entries")
		if item.GetNamespace() == "flux-system" && len(entries) > 0 && settled(item) {
			declaring[item.GetName()] = true
		}
		for _, entry := range entries {
			fields, _ := entry.(map[string]any)
			id, _ := fields["id"].(string)
			for _, name := range retired {
				if id == "_"+name+"_storage.k8s.io_StorageClass" {
					return fmt.Errorf("class %s is still declared in Git", name)
				}
			}
		}
	}
	// These two apply the storage and its classes. Without their full list, a class may still be in Git.
	for _, name := range []string{"infrastructure-controllers", "infrastructure-services"} {
		if !declaring[name] {
			return fmt.Errorf("the inventory of %s is not complete", name)
		}
	}
	return nil
}

// settled says whether Flux has applied the newest version of what it was told.
func settled(item unstructured.Unstructured) bool {
	seen, _, _ := unstructured.NestedInt64(item.Object, "status", "observedGeneration")
	conditions, _, _ := unstructured.NestedSlice(item.Object, "status", "conditions")
	return seen == item.GetGeneration() && slices.ContainsFunc(conditions, func(raw any) bool {
		condition, _ := raw.(map[string]any)
		return condition["type"] == "Ready" && condition["status"] == "True"
	})
}
