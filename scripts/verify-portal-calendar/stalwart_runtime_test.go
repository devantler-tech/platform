package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

func TestStalwartCheckRequiresAnApprovedDigest(t *testing.T) {
	for _, invalid := range []string{"", "latest", fixtureImage()} {
		if _, err := selectProviderCheck("stalwart", invalid); err == nil {
			t.Fatalf("Stalwart approved an invalid digest: %q", invalid)
		}
	}
	if check, err := selectProviderCheck("stalwart", fixtureDigest()); err != nil || check.image != fixtureImage() {
		t.Fatal("Stalwart refused the approved immutable digest")
	}
}

func TestStalwartCheckBindsEveryServingEndpointToTheApprovedImage(t *testing.T) {
	for _, test := range []struct {
		name        string
		change      func(*appsv1.Deployment, *discoveryv1.EndpointSlice, *corev1.Pod)
		shouldMatch bool
	}{
		{name: "serving approved release", shouldMatch: true},
		{name: "new deployment image", change: func(deployment *appsv1.Deployment, _ *discoveryv1.EndpointSlice, _ *corev1.Pod) {
			deployment.Spec.Template.Spec.Containers[0].Image = iCloudRuntimeImage
		}},
		{name: "rollout incomplete", change: func(deployment *appsv1.Deployment, _ *discoveryv1.EndpointSlice, _ *corev1.Pod) {
			deployment.Status.UpdatedReplicas = 0
		}},
		{name: "endpoint still points to an old pod", change: func(_ *appsv1.Deployment, endpoint *discoveryv1.EndpointSlice, _ *corev1.Pod) {
			endpoint.Endpoints[0].TargetRef.UID = "previous-pod"
		}},
		{name: "old image still serving", change: func(_ *appsv1.Deployment, _ *discoveryv1.EndpointSlice, pod *corev1.Pod) {
			pod.Status.ContainerStatuses[0].ImageID = iCloudRuntimeImage
		}},
		{name: "endpoint unready", change: func(_ *appsv1.Deployment, endpoint *discoveryv1.EndpointSlice, _ *corev1.Pod) {
			endpoint.Endpoints[0].Conditions.Ready = new(false)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			deployment, endpoint, pod := servingRuntimeFixtures()
			if test.change != nil {
				test.change(&deployment, &endpoint, &pod)
			}
			kube := runtimeFixtureClient(t, deployment, endpoint, pod)
			err := verifyStalwartServingImage(t.Context(), kube, fixtureImage())
			if (err == nil) != test.shouldMatch {
				t.Fatalf("unexpected serving release verdict: %v", err)
			}
		})
	}
}

func servingRuntimeFixtures() (appsv1.Deployment, discoveryv1.EndpointSlice, corev1.Pod) {
	const podName, uid = "business-site-example", "approved-pod"
	deployment := appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: businessSiteWorkload, Namespace: namespace, Generation: 7},
		Spec: appsv1.DeploymentSpec{Replicas: new(int32(1)), Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: businessSiteWorkload, Image: fixtureImage()}}},
		}},
		Status: appsv1.DeploymentStatus{ObservedGeneration: 7, Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1},
	}
	endpoint := discoveryv1.EndpointSlice{Endpoints: []discoveryv1.Endpoint{{
		TargetRef:  &corev1.ObjectReference{Kind: "Pod", Namespace: namespace, Name: podName, UID: uid},
		Conditions: discoveryv1.EndpointConditions{Ready: new(true)},
	}}}
	pod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: podName, Namespace: namespace, UID: uid},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{
			Name: businessSiteWorkload, Ready: true, ImageID: fixtureImage(),
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
		}}},
	}
	return deployment, endpoint, pod
}

func runtimeFixtureClient(t *testing.T, deployment appsv1.Deployment, endpoint discoveryv1.EndpointSlice, pod corev1.Pod) dynamic.Interface {
	t.Helper()
	deployment.TypeMeta = metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"}
	pod.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Error("the serving release check attempted a write")
			http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
			return
		}
		var response any
		switch r.URL.Path {
		case "/apis/apps/v1/namespaces/business-site/deployments/business-site":
			response = deployment
		case "/apis/discovery.k8s.io/v1/namespaces/business-site/endpointslices":
			if r.URL.Query().Get("labelSelector") != discoveryv1.LabelServiceName+"="+businessSiteWorkload {
				t.Error("the serving release check searched outside the Business Site service")
			}
			response = discoveryv1.EndpointSliceList{
				TypeMeta: metav1.TypeMeta{APIVersion: "discovery.k8s.io/v1", Kind: "EndpointSliceList"},
				Items:    []discoveryv1.EndpointSlice{endpoint},
			}
		case "/api/v1/namespaces/business-site/pods/" + pod.Name:
			response = pod
		default:
			t.Errorf("unexpected serving release API request: %s", r.URL.Path)
			http.Error(w, "unexpected API request", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(response); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(srv.Close)
	kube, err := dynamic.NewForConfig(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	return kube
}
