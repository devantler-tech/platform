package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

func object(apiVersion, kind, namespace, name, uid string, fields map[string]any) *unstructured.Unstructured {
	metadata := map[string]any{"name": name, "uid": uid, "resourceVersion": "7"}
	if namespace != "" {
		metadata["namespace"] = namespace
	}
	content := map[string]any{"apiVersion": apiVersion, "kind": kind, "metadata": metadata}
	for key, value := range fields {
		content[key] = value
	}
	return &unstructured.Unstructured{Object: content}
}

// fixture returns the live shape: PV and Longhorn volume for each target, in order.
func fixture() []*unstructured.Unstructured {
	var out []*unstructured.Unstructured
	for _, t := range targets {
		out = append(out,
			object("v1", "PersistentVolume", "", t.name, t.uid, map[string]any{
				"spec": map[string]any{
					reclaimPolicy: "Retain", "storageClassName": "longhorn-v2",
					"csi":      map[string]any{"driver": "driver.longhorn.io", "volumeHandle": t.name},
					"claimRef": map[string]any{"namespace": project, "name": t.claim, "uid": t.claimUID},
				},
				"status": map[string]any{"phase": "Released"},
			}),
			object("longhorn.io/v1beta2", "Volume", longhornSystem, t.name, t.longhornUID, map[string]any{
				"status": map[string]any{"state": "detached"},
			}))
	}
	return out
}

// cluster is a minimal API server holding objects by request path. Like the CSI
// provisioner, it removes a volume and its storage once the policy is Delete.
type cluster struct {
	*httptest.Server
	mu        sync.Mutex
	objects   map[string]*unstructured.Unstructured
	provision bool
	changes   int
}

const attachmentsPath = "/apis/storage.k8s.io/v1/volumeattachments"

func path(o *unstructured.Unstructured) string {
	switch o.GetKind() {
	case "PersistentVolume":
		return "/api/v1/persistentvolumes/" + o.GetName()
	case "Namespace":
		return "/api/v1/namespaces/" + o.GetName()
	case "VolumeAttachment":
		return attachmentsPath + "/" + o.GetName()
	}
	return "/apis/longhorn.io/v1beta2/namespaces/" + longhornSystem + "/volumes/" + o.GetName()
}

func client(t *testing.T, provision bool, objects ...*unstructured.Unstructured) *cluster {
	t.Helper()
	c := &cluster{objects: map[string]*unstructured.Unstructured{}, provision: provision}
	for _, o := range objects {
		c.objects[path(o)] = o
	}
	c.Server = httptest.NewServer(c)
	t.Cleanup(c.Close)
	return c
}

func (c *cluster) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if r.Method == http.MethodGet && r.URL.Path == attachmentsPath {
		items := []any{}
		for key, o := range c.objects {
			if strings.HasPrefix(key, attachmentsPath) {
				items = append(items, o.Object)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"apiVersion": "storage.k8s.io/v1", "kind": "VolumeAttachmentList", "items": items,
		})
		return
	}
	o, ok := c.objects[r.URL.Path]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`))
		return
	}
	if r.Method != http.MethodGet {
		c.changes++
		if !c.patch(r, o) {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Invalid","code":422}`))
			return
		}
	}
	_ = json.NewEncoder(w).Encode(o.Object)
}

// patch applies the test and replace operations of a JSON patch to a PersistentVolume.
func (c *cluster) patch(r *http.Request, o *unstructured.Unstructured) bool {
	var operations []struct{ Op, Path, Value string }
	if r.Method != http.MethodPatch || r.Header.Get("Content-Type") != "application/json-patch+json" ||
		o.GetKind() != "PersistentVolume" || json.NewDecoder(r.Body).Decode(&operations) != nil {
		return false
	}
	for _, operation := range operations {
		fields := strings.Split(strings.TrimPrefix(operation.Path, "/"), "/")
		switch operation.Op {
		case "test":
			if text(o, fields...) != operation.Value {
				return false
			}
		case "replace":
			if unstructured.SetNestedField(o.Object, operation.Value, fields...) != nil {
				return false
			}
		default:
			return false
		}
	}
	if c.provision && text(o, "spec", reclaimPolicy) == "Delete" {
		delete(c.objects, path(o))
		delete(c.objects, "/apis/longhorn.io/v1beta2/namespaces/"+longhornSystem+"/volumes/"+o.GetName())
	}
	return true
}

func (c *cluster) dynamic() dynamic.Interface {
	return dynamic.NewForConfigOrDie(&rest.Config{Host: c.URL, QPS: -1})
}

func try(c *cluster) error {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	return discard(ctx, c.dynamic(), time.Millisecond)
}

func TestReleaseRefusesAVolumeChangedSinceTheCheck(t *testing.T) {
	stale := fixture()[0].DeepCopy()
	kube := client(t, true, fixture()...)
	stale.SetResourceVersion("6")
	if err := release(context.Background(), kube.dynamic(), targets[0], stale); err == nil {
		t.Fatal("a volume that changed after the check was released")
	}
	if text(kube.objects[path(stale)], "spec", reclaimPolicy) != "Retain" {
		t.Fatal("the refused patch changed the volume")
	}
}

func TestDiscardsBothVolumesAndLeavesOthers(t *testing.T) {
	other := fixture()[0]
	other.SetName("pvc-other")
	kube := client(t, true, append(fixture(), other)...)
	if err := try(kube); err != nil {
		t.Fatal(err)
	}
	if kube.changes != 2 {
		t.Fatalf("want exactly two patches, got %d", kube.changes)
	}
	if text(kube.objects[path(other)], "spec", reclaimPolicy) != "Retain" {
		t.Fatal("another released volume was touched")
	}
	// A second run finds nothing to do.
	if err := try(kube); err != nil || kube.changes != 2 {
		t.Fatalf("a repeated run must be a no-op: %v", err)
	}
}

func TestFinishesAnInterruptedRun(t *testing.T) {
	kube := client(t, true, fixture()[2:]...)
	if err := try(kube); err != nil || kube.changes != 1 {
		t.Fatalf("want only the remaining volume discarded: %v", err)
	}
}

func TestReportsStorageThatStays(t *testing.T) {
	if err := try(client(t, false, fixture()...)); err == nil {
		t.Fatal("success reported while the volumes still exist")
	}
}

// Each change is made to the second target, so a refusal must come before the first is touched.
func TestRefusesUnexpectedStateBeforeAnyChange(t *testing.T) {
	set := func(index int, value string, path ...string) func([]*unstructured.Unstructured) []*unstructured.Unstructured {
		return func(o []*unstructured.Unstructured) []*unstructured.Unstructured {
			if err := unstructured.SetNestedField(o[index].Object, value, path...); err != nil {
				panic(err)
			}
			return o
		}
	}
	for name, change := range map[string]func([]*unstructured.Unstructured) []*unstructured.Unstructured{
		"replaced volume":   set(2, "x", "metadata", "uid"),
		"bound volume":      set(2, "Bound", "status", "phase"),
		"other class":       set(2, "hcloud", "spec", "storageClassName"),
		"other driver":      set(2, "x", "spec", "csi", "driver"),
		"other handle":      set(2, "x", "spec", "csi", "volumeHandle"),
		"other project":     set(2, "x", "spec", "claimRef", "namespace"),
		"other claim":       set(2, "x", "spec", "claimRef", "name"),
		"other claim uid":   set(2, "x", "spec", "claimRef", "uid"),
		"unknown policy":    set(2, "Recycle", "spec", reclaimPolicy),
		"replaced storage":  set(3, "x", "metadata", "uid"),
		"attached storage":  set(3, "attached", "status", "state"),
		"storage left over": func(o []*unstructured.Unstructured) []*unstructured.Unstructured { return append(o[:2:2], o[3]) },
		"namespace is back": func(o []*unstructured.Unstructured) []*unstructured.Unstructured {
			return append(o, object("v1", "Namespace", "", project, "n", nil))
		},
		"attachment": func(o []*unstructured.Unstructured) []*unstructured.Unstructured {
			return append(o, object("storage.k8s.io/v1", "VolumeAttachment", "", "a", "a", map[string]any{
				"spec": map[string]any{"source": map[string]any{"persistentVolumeName": targets[1].name}},
			}))
		},
	} {
		t.Run(name, func(t *testing.T) {
			kube := client(t, true, change(fixture())...)
			if err := try(kube); err == nil || kube.changes != 0 {
				t.Fatalf("want a refusal without any change, got %v after %d patches", err, kube.changes)
			}
		})
	}
}
