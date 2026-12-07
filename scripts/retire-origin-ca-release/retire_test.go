package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

func TestRetireOnlyDeletesTheProvenHelmRelease(t *testing.T) {
	stale := errors.New("source changed")
	for _, trial := range []struct {
		name        string
		change      func(fixtures)
		main        error
		wantDeletes int
	}{
		{name: "verified", wantDeletes: 1},
		{name: "source moved", main: stale},
		{name: "owner Ready from a previous reconciliation", change: func(f fixtures) {
			obj := f[resourcePath(fluxRoots, "flux-system", "infrastructure-controllers")]
			conditions, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
			conditions = append(conditions, map[string]any{"type": "Reconciling", "status": "True", "observedGeneration": int64(1)})
			_ = unstructured.SetNestedSlice(obj.Object, conditions, "status", "conditions")
		}},
		{name: "owner attempts another revision", change: func(f fixtures) {
			obj := f[resourcePath(fluxRoots, "flux-system", "infrastructure-controllers")]
			_ = unstructured.SetNestedField(obj.Object, "latest@sha256:"+strings.Repeat("b", 64), "status", "lastAttemptedRevision")
		}},
		{name: "source reference names a different namespace", change: func(f fixtures) {
			obj := f[resourcePath(fluxRoots, "flux-system", "infrastructure-controllers")]
			_ = unstructured.SetNestedField(obj.Object, releaseNS, "spec", "sourceRef", "namespace")
		}},
		{name: "Flux still owns the release", change: func(f fixtures) {
			obj := f[resourcePath(fluxRoots, "flux-system", "infrastructure-controllers")]
			_ = unstructured.SetNestedSlice(obj.Object, []any{map[string]any{
				"id": "cert-manager_origin-ca-issuer_helm.toolkit.fluxcd.io_HelmRelease",
			}}, "status", "inventory", "entries")
		}},
		{name: "a serving certificate references Origin CA", change: func(f fixtures) {
			list := f[resourcePath(certificates, "", "")]
			items, _, _ := unstructured.NestedSlice(list.Object, "items")
			cert := items[0].(map[string]any)
			_ = unstructured.SetNestedField(cert, originGroup, "spec", "issuerRef", "group")
			_ = unstructured.SetNestedSlice(list.Object, items, "items")
		}},
		{name: "controller has a pod", change: func(f fixtures) {
			pod := fixture(pods, "Pod", releaseNS, "controller-pod", nil)
			pod.SetLabels(map[string]string{"app.kubernetes.io/instance": releaseName})
			_ = unstructured.SetNestedSlice(f[resourcePath(pods, releaseNS, "")].Object, []any{pod.Object}, "items")
		}},
		{name: "installed release has a hook", change: func(f fixtures) {
			obj := f[resourcePath(secrets, releaseNS, releaseStored)]
			_ = unstructured.SetNestedField(obj.Object, helmRecord(t, []map[string]string{{"name": "delete-hook"}}), "data", "release")
		}},
	} {
		t.Run(trial.name, func(t *testing.T) {
			resources := retiredFixture(t)
			if trial.change != nil {
				trial.change(resources)
			}
			server, deletes := startFixture(t, resources)
			client, err := dynamic.NewForConfig(&rest.Config{Host: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			err = retire(t.Context(), client, func(context.Context) error { return trial.main })
			if int(deletes.Load()) != trial.wantDeletes || (err == nil) != (trial.wantDeletes == 1) {
				t.Fatalf("unexpected retirement result: deletes=%d err=%v", deletes.Load(), err)
			}
		})
	}
}

type fixtures map[string]*unstructured.Unstructured

func retiredFixture(t *testing.T) fixtures {
	t.Helper()
	rev := "latest@sha256:" + strings.Repeat("a", 64)
	ready := func(name string) map[string]any {
		return map[string]any{"type": name, "status": "True", "observedGeneration": int64(1)}
	}
	root := fixture(fluxRoots, "Kustomization", "flux-system", "infrastructure-controllers", map[string]any{
		"spec": map[string]any{"sourceRef": map[string]any{"kind": "OCIRepository", "name": "flux-system"}},
		"status": map[string]any{"lastAppliedRevision": rev, "lastAttemptedRevision": rev, "observedGeneration": int64(1),
			"conditions": []any{ready("Ready")},
			"inventory":  map[string]any{"entries": []any{map[string]any{"id": "cert-manager_cert-manager_helm.toolkit.fluxcd.io_HelmRelease"}}}},
	})
	source := fixture(sources, "OCIRepository", "flux-system", "flux-system", map[string]any{
		"spec": map[string]any{"verify": map[string]any{"provider": "cosign"}},
		"status": map[string]any{"artifact": map[string]any{"revision": rev}, "observedGeneration": int64(1),
			"conditions": []any{ready("Ready"), ready("SourceVerified")}},
	})
	cert := fixture(certificates, "Certificate", releaseNS, "serving", map[string]any{
		"spec":   map[string]any{"issuerRef": map[string]any{"name": "current", "kind": "ClusterIssuer"}},
		"status": map[string]any{"conditions": []any{ready("Ready")}},
	})
	release := fixture(helmReleases, "HelmRelease", releaseNS, releaseName, map[string]any{
		"spec": map[string]any{
			"chartRef": map[string]any{"kind": "OCIRepository", "name": releaseName},
			"values":   map[string]any{"controller": map[string]any{"replicaCount": int64(0)}},
		},
		"status": map[string]any{"storageNamespace": releaseNS, "history": []any{map[string]any{
			"name": releaseName, "namespace": releaseNS, "chartName": releaseName, "version": int64(6), "ociDigest": chartDigest, "status": "deployed",
		}}},
	})
	release.SetLabels(map[string]string{"kustomize.toolkit.fluxcd.io/name": "infrastructure-controllers", "kustomize.toolkit.fluxcd.io/namespace": "flux-system"})
	release.SetAnnotations(map[string]string{"kustomize.toolkit.fluxcd.io/prune": "disabled"})
	deploy := fixture(deployments, "Deployment", releaseNS, releaseName, map[string]any{
		"spec": map[string]any{"replicas": int64(0)}, "status": map[string]any{"observedGeneration": int64(1)},
	})
	deploy.SetLabels(map[string]string{"helm.toolkit.fluxcd.io/name": releaseName, "helm.toolkit.fluxcd.io/namespace": releaseNS})
	secret := fixture(secrets, "Secret", releaseNS, releaseStored, map[string]any{
		"type": "helm.sh/release.v1", "data": map[string]any{"release": helmRecord(t, nil)},
	})
	secret.SetLabels(map[string]string{"owner": "helm", "name": releaseName, "status": "deployed", "version": "6"})
	return fixtures{
		resourcePath(fluxRoots, root.GetNamespace(), root.GetName()):   root,
		resourcePath(sources, source.GetNamespace(), source.GetName()): source,
		resourcePath(helmReleases, releaseNS, releaseName):             release,
		resourcePath(deployments, releaseNS, releaseName):              deploy,
		resourcePath(secrets, releaseNS, releaseStored):                secret,
		resourcePath(certificates, "", ""):                             nativeList(certificates, "Certificate", []any{cert.Object}),
		resourcePath(pods, releaseNS, ""):                              nativeList(pods, "Pod", []any{}),
	}
}

func fixture(gvr schema.GroupVersionResource, kind, namespace, name string, body map[string]any) *unstructured.Unstructured {
	if body == nil {
		body = map[string]any{}
	}
	resource := &unstructured.Unstructured{Object: body}
	resource.SetAPIVersion(gvr.GroupVersion().String())
	resource.SetKind(kind)
	resource.SetName(name)
	resource.SetNamespace(namespace)
	resource.SetUID(types.UID("fixture-" + name))
	resource.SetResourceVersion("12")
	resource.SetGeneration(1)
	return resource
}

func nativeList(gvr schema.GroupVersionResource, kind string, items []any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{"apiVersion": gvr.GroupVersion().String(), "kind": kind + "List", "items": items}}
}

func resourcePath(gvr schema.GroupVersionResource, namespace, name string) string {
	path := "/api/" + gvr.Version
	if gvr.Group != "" {
		path = "/apis/" + gvr.GroupVersion().String()
	}
	if namespace != "" {
		path += "/namespaces/" + namespace
	}
	path += "/" + gvr.Resource
	if name != "" {
		path += "/" + name
	}
	return path
}

func startFixture(t *testing.T, resources fixtures) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var deletes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		encoder := json.NewEncoder(w)
		switch r.Method {
		case http.MethodGet:
			if resource := resources[r.URL.Path]; resource != nil {
				_ = encoder.Encode(resource)
				return
			}
			w.WriteHeader(http.StatusNotFound)
			_ = encoder.Encode(metav1.Status{TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"},
				Status: "Failure", Reason: metav1.StatusReasonNotFound, Code: http.StatusNotFound})
		case http.MethodDelete:
			deletes.Add(1)
			var opts metav1.DeleteOptions
			if err := json.NewDecoder(r.Body).Decode(&opts); err != nil ||
				r.URL.Path != resourcePath(helmReleases, releaseNS, releaseName) ||
				opts.Preconditions == nil || opts.Preconditions.UID == nil ||
				*opts.Preconditions.UID != "fixture-"+releaseName || opts.Preconditions.ResourceVersion == nil ||
				*opts.Preconditions.ResourceVersion != "12" || opts.PropagationPolicy == nil ||
				*opts.PropagationPolicy != metav1.DeletePropagationForeground {
				t.Error("the write lost its exact release and UID/version safeguards")
				w.WriteHeader(http.StatusUnprocessableEntity)
				return
			}
			delete(resources, r.URL.Path)
			delete(resources, resourcePath(deployments, releaseNS, releaseName))
			_ = encoder.Encode(metav1.Status{TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"}, Status: "Success"})
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(server.Close)
	return server, &deletes
}

func helmRecord(t *testing.T, hooks []map[string]string) string {
	t.Helper()
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	if err := json.NewEncoder(writer).Encode(map[string]any{
		"name": releaseName, "namespace": releaseNS, "version": 6, "manifest": disabledDeployment,
		"info": map[string]string{"status": "deployed"}, "hooks": hooks,
	}); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString([]byte(base64.StdEncoding.EncodeToString(compressed.Bytes())))
}
