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
		change      func(*servingRuntime)
		shouldMatch bool
	}{
		{name: "serving approved release", shouldMatch: true},
		{name: "new deployment image", change: func(fixture *servingRuntime) {
			fixture.deployment.Spec.Template.Spec.Containers[0].Image = iCloudRuntimeImage
		}},
		{name: "rollout incomplete", change: func(fixture *servingRuntime) {
			fixture.deployment.Status.UpdatedReplicas = 0
		}},
		{name: "endpoint still points to an old pod", change: func(fixture *servingRuntime) {
			fixture.endpoint.Endpoints[0].TargetRef.UID = "previous-pod"
		}},
		{name: "old image still serving", change: func(fixture *servingRuntime) {
			fixture.pod.Status.ContainerStatuses[0].ImageID = iCloudRuntimeImage
		}},
		{name: "endpoint unready", change: func(fixture *servingRuntime) {
			fixture.endpoint.Endpoints[0].Conditions.Ready = new(false)
		}},
		{name: "slice belongs to the previous service instance", change: func(fixture *servingRuntime) {
			fixture.service.UID = "replacement-service"
		}},
		{name: "slice has no service controller", change: func(fixture *servingRuntime) {
			fixture.endpoint.OwnerReferences = nil
		}},
		{name: "serving pod has no ReplicaSet controller", change: func(fixture *servingRuntime) {
			fixture.pod.OwnerReferences = nil
		}},
		{name: "serving ReplicaSet was replaced", change: func(fixture *servingRuntime) {
			fixture.replicaSet.UID = "replacement-replicaset"
		}},
		{name: "serving ReplicaSet belongs to another deployment", change: func(fixture *servingRuntime) {
			fixture.replicaSet.OwnerReferences[0].UID = "other-deployment"
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := servingRuntimeFixtures()
			if test.change != nil {
				test.change(&fixture)
			}
			kube := runtimeFixtureClient(t, fixture)
			err := verifyStalwartServingImage(t.Context(), kube, fixtureImage())
			if (err == nil) != test.shouldMatch {
				t.Fatalf("unexpected serving release verdict: %v", err)
			}
		})
	}
}

type servingRuntime struct {
	deployment appsv1.Deployment
	service    corev1.Service
	endpoint   discoveryv1.EndpointSlice
	pod        corev1.Pod
	replicaSet appsv1.ReplicaSet
}

func servingRuntimeFixtures() servingRuntime {
	const podName, uid = "business-site-example", "approved-pod"
	const serviceUID, deploymentUID, replicaSetName, replicaSetUID = "business-site-service", "business-site-deployment", "business-site-example-rs", "approved-replicaset"
	deployment := appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: metav1.ObjectMeta{Name: businessSiteWorkload, Namespace: namespace, Generation: 7, UID: deploymentUID},
		Spec: appsv1.DeploymentSpec{Replicas: new(int32(1)), Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: businessSiteWorkload, Image: fixtureImage()}}},
		}},
		Status: appsv1.DeploymentStatus{ObservedGeneration: 7, Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1},
	}
	service := corev1.Service{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
		ObjectMeta: metav1.ObjectMeta{Name: businessSiteWorkload, Namespace: namespace, UID: serviceUID},
	}
	endpoint := discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{OwnerReferences: []metav1.OwnerReference{{
			APIVersion: "v1", Kind: "Service", Name: businessSiteWorkload, UID: serviceUID, Controller: new(true),
		}}},
		Endpoints: []discoveryv1.Endpoint{{
			TargetRef:  &corev1.ObjectReference{Kind: "Pod", Namespace: namespace, Name: podName, UID: uid},
			Conditions: discoveryv1.EndpointConditions{Ready: new(true)},
		}},
	}
	pod := corev1.Pod{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{Name: podName, Namespace: namespace, UID: uid, OwnerReferences: []metav1.OwnerReference{{
			APIVersion: "apps/v1", Kind: "ReplicaSet", Name: replicaSetName, UID: replicaSetUID, Controller: new(true),
		}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{
			Name: businessSiteWorkload, Ready: true, ImageID: fixtureImage(),
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
		}}},
	}
	replicaSet := appsv1.ReplicaSet{
		TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "ReplicaSet"},
		ObjectMeta: metav1.ObjectMeta{Name: replicaSetName, Namespace: namespace, UID: replicaSetUID, OwnerReferences: []metav1.OwnerReference{{
			APIVersion: "apps/v1", Kind: "Deployment", Name: businessSiteWorkload, UID: deploymentUID, Controller: new(true),
		}}},
	}
	return servingRuntime{deployment: deployment, service: service, endpoint: endpoint, pod: pod, replicaSet: replicaSet}
}

func runtimeFixtureClient(t *testing.T, fixture servingRuntime) dynamic.Interface {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Error("the serving release check attempted a write")
			http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
			return
		}
		var response any
		switch r.URL.Path {
		case "/apis/apps/v1/namespaces/business-site/deployments/business-site":
			response = fixture.deployment
		case "/api/v1/namespaces/business-site/services/business-site":
			response = fixture.service
		case "/apis/discovery.k8s.io/v1/namespaces/business-site/endpointslices":
			if r.URL.Query().Get("labelSelector") != discoveryv1.LabelServiceName+"="+businessSiteWorkload {
				t.Error("the serving release check searched outside the Business Site service")
			}
			response = discoveryv1.EndpointSliceList{
				TypeMeta: metav1.TypeMeta{APIVersion: "discovery.k8s.io/v1", Kind: "EndpointSliceList"},
				Items:    []discoveryv1.EndpointSlice{fixture.endpoint},
			}
		case "/api/v1/namespaces/business-site/pods/" + fixture.pod.Name:
			response = fixture.pod
		case "/apis/apps/v1/namespaces/business-site/replicasets/" + fixture.replicaSet.Name:
			response = fixture.replicaSet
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
