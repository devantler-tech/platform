package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

func TestRetire(t *testing.T) {
	tests := []struct {
		name        string
		change      func(*unstructured.Unstructured, *unstructured.Unstructured) *unstructured.Unstructured
		wantFailure bool
	}{
		{name: "delete the detached completed Job"},
		{
			name: "refuse an active Job",
			change: func(job, _ *unstructured.Unstructured) *unstructured.Unstructured {
				job.Object["status"].(map[string]any)["active"] = int64(1)
				return nil
			},
			wantFailure: true,
		},
		{
			name: "refuse a tracked Job",
			change: func(_, owner *unstructured.Unstructured) *unstructured.Unstructured {
				owner.Object["status"].(map[string]any)["inventory"] = map[string]any{
					"entries": []any{map[string]any{"id": namespace + "_" + probe + "_batch_Job"}},
				}
				return nil
			},
			wantFailure: true,
		},
		{
			name: "refuse a Job that still owns a Pod",
			change: func(_, _ *unstructured.Unstructured) *unstructured.Unstructured {
				pod := object("v1", "Pod", namespace, "old-pod")
				pod.SetOwnerReferences([]metav1.OwnerReference{{Kind: "Job", Name: probe}})
				return pod
			},
			wantFailure: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			job := object("batch/v1", "Job", namespace, probe)
			job.SetUID("expected-uid")
			job.SetResourceVersion("123")
			job.SetAnnotations(map[string]string{fluxPrefix + "prune": "disabled"})
			job.SetLabels(map[string]string{fluxPrefix + "name": fluxOwner, fluxPrefix + "namespace": fluxNamespace})
			job.Object["status"] = map[string]any{
				"conditions": []any{map[string]any{"type": "Complete", "status": "True"}},
				"succeeded":  int64(1),
			}
			owner := object("kustomize.toolkit.fluxcd.io/v1", "Kustomization", fluxNamespace, fluxOwner)
			owner.SetGeneration(2)
			owner.Object["status"] = map[string]any{
				"observedGeneration": int64(2),
				"conditions":         []any{map[string]any{"type": "Ready", "status": "True"}},
				"inventory": map[string]any{
					"entries": []any{map[string]any{"id": "_other__Namespace"}},
				},
			}
			objects := map[string]any{
				"/apis/kustomize.toolkit.fluxcd.io/v1/namespaces/" + fluxNamespace + "/kustomizations/" + fluxOwner: owner,
			}
			for _, name := range []string{"sign-in", "sign-in-v2"} {
				claim := object("v1", "PersistentVolumeClaim", namespace, name)
				claim.Object["status"] = map[string]any{"phase": "Bound"}
				objects["/api/v1/namespaces/"+namespace+"/persistentvolumeclaims/"+name] = claim
			}
			podList := &unstructured.UnstructuredList{Object: map[string]any{"apiVersion": "v1", "kind": "PodList"}}
			if tt.change != nil {
				if pod := tt.change(job, owner); pod != nil {
					podList.Items = append(podList.Items, *pod)
				}
			}
			objects["/api/v1/namespaces/"+namespace+"/pods"] = podList

			var deletions atomic.Int32
			jobPath := "/apis/batch/v1/namespaces/" + namespace + "/jobs/" + probe
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				writer.Header().Set("Content-Type", "application/json")
				var response any
				switch {
				case request.Method == http.MethodDelete && request.URL.Path == jobPath:
					verifyDeleteRequest(t, request, job)
					deletions.Add(1)
					response = metav1.Status{Status: metav1.StatusSuccess}
				case request.Method == http.MethodGet && request.URL.Path == jobPath:
					response = job
					if deletions.Load() != 0 {
						writer.WriteHeader(http.StatusNotFound)
						response = metav1.Status{Status: metav1.StatusFailure, Reason: metav1.StatusReasonNotFound, Code: http.StatusNotFound}
					}
				case request.Method == http.MethodGet && objects[request.URL.Path] != nil:
					response = objects[request.URL.Path]
				default:
					t.Errorf("unexpected Kubernetes request %s %s", request.Method, request.URL.Path)
					writer.WriteHeader(http.StatusBadRequest)
				}
				if err := json.NewEncoder(writer).Encode(response); err != nil {
					t.Errorf("encode Kubernetes response: %v", err)
				}
			}))
			defer server.Close()
			kube, err := dynamic.NewForConfig(&rest.Config{Host: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			err = retire(t.Context(), kube)
			if (err != nil) != tt.wantFailure {
				t.Fatalf("retire returned %v, want failure = %v", err, tt.wantFailure)
			}
			if count := deletions.Load(); (count == 0) != tt.wantFailure || count > 1 {
				t.Fatalf("unexpected delete request count %d", count)
			}
		})
	}
}

func verifyDeleteRequest(t *testing.T, request *http.Request, job *unstructured.Unstructured) {
	t.Helper()
	var options metav1.DeleteOptions
	if err := json.NewDecoder(request.Body).Decode(&options); err != nil {
		t.Errorf("decode delete request: %v", err)
		return
	}
	if options.Preconditions == nil || options.Preconditions.UID == nil ||
		*options.Preconditions.UID != job.GetUID() || options.Preconditions.ResourceVersion == nil ||
		*options.Preconditions.ResourceVersion != job.GetResourceVersion() ||
		options.PropagationPolicy == nil || *options.PropagationPolicy != metav1.DeletePropagationOrphan {
		t.Errorf("delete request lacks exact identity or orphan propagation: %v", options)
	}
}

func object(apiVersion, kind, namespace, name string) *unstructured.Unstructured {
	item := &unstructured.Unstructured{Object: map[string]any{}}
	item.SetAPIVersion(apiVersion)
	item.SetKind(kind)
	item.SetNamespace(namespace)
	item.SetName(name)
	return item
}
