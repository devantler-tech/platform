package main

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"
)

func object(api, kind, space, name string, fields map[string]any) *unstructured.Unstructured {
	made := &unstructured.Unstructured{Object: map[string]any{"apiVersion": api, "kind": kind}}
	for key, value := range fields {
		made.Object[key] = value
	}
	made.SetName(name)
	made.SetNamespace(space)
	made.SetUID("uid")
	return made
}

func class(name, engine string) *unstructured.Unstructured {
	return object("storage.k8s.io/v1", "StorageClass", "", name, map[string]any{
		"provisioner": "driver.longhorn.io", "parameters": map[string]any{"dataEngine": engine},
	})
}

func claimOf(name, class string) *unstructured.Unstructured {
	return object("v1", "PersistentVolumeClaim", "default", name, map[string]any{"spec": map[string]any{"storageClassName": class}})
}

func volumeOf(class string) *unstructured.Unstructured {
	return object("v1", "PersistentVolume", "", "volume", map[string]any{"spec": map[string]any{"storageClassName": class}})
}

func inventory(name string, ids ...string) *unstructured.Unstructured {
	entries := []any{}
	for _, id := range ids {
		entries = append(entries, map[string]any{"id": id, "v": "v1"})
	}
	return object("kustomize.toolkit.fluxcd.io/v1", "Kustomization", "flux-system", name, map[string]any{
		"status": map[string]any{
			"inventory":  map[string]any{"entries": entries},
			"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
		},
	})
}

func TestRetire(t *testing.T) {
	const kept = "_longhorn-v2_storage.k8s.io_StorageClass"
	defaultClass := class("longhorn", "v1")
	defaultClass.SetAnnotations(map[string]string{"storageclass.kubernetes.io/is-default-class": "true"})
	controllers := inventory("infrastructure-controllers", kept)
	waiting := inventory("infrastructure-services", kept)
	if err := unstructured.SetNestedField(waiting.Object, int64(1), "status", "observedGeneration"); err != nil {
		t.Fatal(err)
	}
	usual := []runtime.Object{claimOf("data", "longhorn-v2"), volumeOf("longhorn-v2"), inventory("infrastructure-services", kept), controllers}
	both := []runtime.Object{class("longhorn", "v1"), class("email-encrypted", "v1"), class("longhorn-v2", "v2")}

	tests := []struct {
		name    string
		objects []runtime.Object
		deleted int
		wantErr string
	}{
		{name: "both are deleted", objects: append(both[:3:3], usual...), deleted: 2},
		{name: "one is already gone", objects: append(both[1:3:3], usual...), deleted: 1},
		{name: "both are already gone", objects: append(both[2:3:3], usual...)},
		{name: "the name now belongs to a V2 class", wantErr: "is not one for the V1 engine",
			objects: append([]runtime.Object{class("longhorn", "v2"), both[1], both[2]}, usual...)},
		{name: "the default class", wantErr: "is the default class", objects: append([]runtime.Object{defaultClass, both[1], both[2]}, usual...)},
		{name: "a claim names one", wantErr: "persistentvolumeclaims still names class longhorn",
			objects: append(both[:3:3], append(usual[:3:3], claimOf("old", "longhorn"))...)},
		{name: "a volume names one", wantErr: "persistentvolumes still names class email-encrypted",
			objects: append(both[:3:3], usual[0], volumeOf("email-encrypted"), usual[2])},
		{name: "a claim names one only in the old annotation", wantErr: "persistentvolumeclaims still names class longhorn",
			objects: append(both[:3:3], append(usual[:3:3], annotated(claimOf("old", ""), "longhorn"))...)},
		{name: "a volume names one only in the old annotation", wantErr: "persistentvolumes still names class email-encrypted",
			objects: append(both[:3:3], usual[0], annotated(volumeOf("longhorn-v2"), "email-encrypted"), usual[2])},
		{name: "the claims cannot be seen", wantErr: "list of persistentvolumeclaims is empty", objects: append(both[:3:3], usual[1:]...)},
		{name: "Longhorn would bring it back", wantErr: "still declared by Longhorn itself",
			objects: append(both[:3:3], append(usual[:3:3], object("v1", "ConfigMap", "longhorn-system", "longhorn-storageclass", nil))...)},
		{name: "Flux would bring it back", wantErr: "class email-encrypted is still declared in Git",
			objects: append(both[:3:3], usual[0], usual[1], inventory("infrastructure-services", kept, "_email-encrypted_storage.k8s.io_StorageClass"), controllers)},
		{name: "an inventory is empty", wantErr: "inventory of infrastructure-services is not complete",
			objects: append(both[:3:3], usual[0], usual[1], inventory("infrastructure-services"), controllers)},
		{name: "an inventory is missing", wantErr: "inventory of infrastructure-controllers is not complete", objects: append(both[:3:3], usual[:3]...)},
		{name: "Flux still applies a newer version", wantErr: "inventory of infrastructure-services is not complete",
			objects: append(both[:3:3], usual[0], usual[1], waiting, controllers)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kube := fake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
				classes: "StorageClassList", claims: "PersistentVolumeClaimList", volumes: "PersistentVolumeList",
				configMaps: "ConfigMapList", kustomizations: "KustomizationList",
			}, tt.objects...)
			before, err := kube.Resource(classes).List(t.Context(), metav1.ListOptions{})
			if err != nil {
				t.Fatal(err)
			}

			deleted, err := retire(t.Context(), kube)
			if (tt.wantErr == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("got %v, want %q", err, tt.wantErr)
			}
			if deleted != tt.deleted {
				t.Errorf("deleted %d, want %d", deleted, tt.deleted)
			}
			after, err := kube.Resource(classes).List(t.Context(), metav1.ListOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if len(before.Items)-len(after.Items) != tt.deleted {
				t.Errorf("%d classes are gone, want %d", len(before.Items)-len(after.Items), tt.deleted)
			}
			if _, err := kube.Resource(classes).Get(t.Context(), "longhorn-v2", metav1.GetOptions{}); err != nil {
				t.Errorf("the V2 class is gone: %v", err)
			}
		})
	}
}

// annotated names a class the way claims and volumes did before the spec had a field for it.
func annotated(item *unstructured.Unstructured, class string) *unstructured.Unstructured {
	item.SetAnnotations(map[string]string{"volume.beta.kubernetes.io/storage-class": class})
	return item
}
