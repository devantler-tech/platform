package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

func TestFleetReadyReadsCurrentRolloutThroughKubernetesAPI(t *testing.T) {
	const generation = "00000000000000000000000000000001"
	var stalePod atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/apis/apps/v1/namespaces/fleetdm/deployments/fleet":
			_, _ = fmt.Fprint(w, `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"uid":"fleet-uid","generation":4},"spec":{"replicas":1,"selector":{"matchLabels":{"app":"fleet"}}},"status":{"observedGeneration":4,"replicas":1,"updatedReplicas":1,"availableReplicas":1,"readyReplicas":1}}`)
		case "/apis/apps/v1/namespaces/fleetdm/replicasets":
			if r.URL.Query().Get("labelSelector") != "app=fleet" {
				t.Error("ReplicaSets were not scoped to the serving Deployment")
			}
			_, _ = fmt.Fprint(w, `{"apiVersion":"apps/v1","kind":"ReplicaSetList","items":[{"metadata":{"uid":"replicaset-uid","ownerReferences":[{"kind":"Deployment","uid":"fleet-uid","controller":true}]}}]}`)
		case "/api/v1/namespaces/fleetdm/pods":
			if r.URL.Query().Get("labelSelector") != "app=fleet" {
				t.Error("pods were not scoped to the serving Deployment")
			}
			receipt := generationReceipt + generation + "\n"
			if stalePod.Load() {
				receipt = generationReceipt + "legacy\n"
			}
			_, _ = fmt.Fprintf(w, `{"apiVersion":"v1","kind":"PodList","items":[{"metadata":{"ownerReferences":[{"kind":"ReplicaSet","uid":"replicaset-uid","controller":true}]},"status":{"phase":"Running","conditions":[{"type":"Ready","status":"True"}],"initContainerStatuses":[{"name":"fleet-cache-credential-init","state":{"terminated":{"exitCode":0,"message":%q}}}]}}]}`, receipt)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	client, err := dynamic.NewForConfig(&rest.Config{Host: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	workloads := kubernetesWorkloads{client: client}
	if ready, err := workloads.fleetReady(t.Context(), generation); err != nil || !ready {
		t.Fatalf("current serving Fleet rollout was not accepted: ready=%v, error=%v", ready, err)
	}
	stalePod.Store(true)
	if ready, err := workloads.fleetReady(t.Context(), generation); err != nil || ready {
		t.Fatalf("a healthy predecessor receipt must leave retirement waiting: ready=%v, error=%v", ready, err)
	}
}

func TestFleetPodReceiptRequiresSuccessfulInitAndReadiness(t *testing.T) {
	const generation = "00000000000000000000000000000001"
	ready := corev1.PodCondition{Type: corev1.PodReady, Status: corev1.ConditionTrue}
	snapshot := corev1.ContainerStatus{
		Name: credentialInit, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: generationReceipt + generation + "\n"}},
	}
	pod := &corev1.Pod{Status: corev1.PodStatus{
		Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{ready}, InitContainerStatuses: []corev1.ContainerStatus{snapshot},
	}}
	if !runnableFleetPod(pod, generation, credentialInit, generationReceipt) || runnableFleetPod(pod, "legacy", credentialInit, generationReceipt) {
		t.Fatal("healthy pod did not bind to its exact credential generation")
	}
	if runnableFleetPod(pod, generation, "fleet-mysql-credential-init", "fleet-mysql-generation=") {
		t.Fatal("a Valkey receipt cannot acknowledge a MySQL credential")
	}
	for name, invalidate := range map[string]func(*corev1.Pod){
		"terminating":  func(pod *corev1.Pod) { now := metav1.Now(); pod.DeletionTimestamp = &now },
		"not ready":    func(pod *corev1.Pod) { pod.Status.Conditions[0].Status = corev1.ConditionFalse },
		"failed init":  func(pod *corev1.Pod) { pod.Status.InitContainerStatuses[0].State.Terminated.ExitCode = 1 },
		"other init":   func(pod *corev1.Pod) { pod.Status.InitContainerStatuses[0].Name = "another-init" },
		"extra output": func(pod *corev1.Pod) { pod.Status.InitContainerStatuses[0].State.Terminated.Message += "unexpected" },
	} {
		t.Run(name, func(t *testing.T) {
			candidate := pod.DeepCopy()
			invalidate(candidate)
			if runnableFleetPod(candidate, generation, credentialInit, generationReceipt) {
				t.Fatal("a pod without a verified generation cannot advance retirement")
			}
		})
	}
}

func TestMySQLTargetMustBeTheServingPrimaryPod(t *testing.T) {
	yes := true
	selector := map[string]string{"app": "mysql"}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: mysqlService + "-0", UID: "mysql-pod-uid", Labels: selector,
			OwnerReferences: []metav1.OwnerReference{{Kind: "StatefulSet", Name: mysqlService, UID: "mysql-set-uid", Controller: &yes}},
		},
		Status: corev1.PodStatus{PodIP: "192.0.2.1"},
	}
	targets := []datastoreEndpoint{
		{address: "192.0.2.1", port: 3306, pod: corev1.ObjectReference{Name: pod.Name, UID: pod.UID}},
		{address: "2001:db8::1", port: 3306, pod: corev1.ObjectReference{Name: pod.Name, UID: pod.UID}},
	}
	target, err := primaryMySQLTarget(targets, pod, selector)
	if err != nil || target.address != "192.0.2.1:3306" || target.podUID != pod.UID {
		t.Fatalf("the owned primary must be selected by its current pod address: %v", err)
	}
	for name, invalidate := range map[string]func(*corev1.Pod, []datastoreEndpoint){
		"stale endpoint": func(_ *corev1.Pod, targets []datastoreEndpoint) { targets[0].pod.UID = "previous-pod" },
		"second pod":     func(_ *corev1.Pod, targets []datastoreEndpoint) { targets[1].pod.Name = mysqlService + "-1" },
		"wrong address":  func(pod *corev1.Pod, _ []datastoreEndpoint) { pod.Status.PodIP = "192.0.2.2" },
		"wrong owner":    func(pod *corev1.Pod, _ []datastoreEndpoint) { pod.OwnerReferences[0].Name = "other-database" },
		"terminating":    func(pod *corev1.Pod, _ []datastoreEndpoint) { now := metav1.Now(); pod.DeletionTimestamp = &now },
	} {
		t.Run(name, func(t *testing.T) {
			candidate, addresses := pod.DeepCopy(), slices.Clone(targets)
			invalidate(candidate, addresses)
			if _, err := primaryMySQLTarget(addresses, candidate, selector); err == nil {
				t.Fatal("unexpected MySQL endpoint would weaken acceptance evidence")
			}
		})
	}
}

func TestCacheEndpointsRequireReadyOwnedServiceTargets(t *testing.T) {
	const serviceUID types.UID = "valkey-service-fixture"
	ready, tcp, port, name := true, corev1.ProtocolTCP, int32(6379), cachePortName
	slice := discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Labels: map[string]string{discoveryv1.LabelManagedBy: "endpointslice-controller.k8s.io"},
			OwnerReferences: []metav1.OwnerReference{
				{Kind: "Service", UID: serviceUID, Controller: &ready},
			},
		},
		Ports: []discoveryv1.EndpointPort{{Name: &name, Port: &port, Protocol: &tcp}},
		Endpoints: []discoveryv1.Endpoint{
			{Addresses: []string{"192.0.2.1"}, TargetRef: &corev1.ObjectReference{Kind: "Pod", Namespace: fleetNamespace}, Conditions: discoveryv1.EndpointConditions{Ready: &ready}},
			{Addresses: []string{"192.0.2.2"}, TargetRef: &corev1.ObjectReference{Kind: "Pod", Namespace: fleetNamespace}, Conditions: discoveryv1.EndpointConditions{Ready: &ready}},
		},
	}
	endpoints, err := currentCacheEndpoints([]discoveryv1.EndpointSlice{slice}, serviceUID)
	if err != nil || !slices.Equal(endpoints, []string{"192.0.2.1:6379", "192.0.2.2:6379"}) {
		t.Fatalf("expected all serving cache endpoints: %v", err)
	}
	for name, invalidate := range map[string]func(*discoveryv1.EndpointSlice){
		"different Service":    func(slice *discoveryv1.EndpointSlice) { slice.OwnerReferences[0].UID = "other-service" },
		"unknown owner":        func(slice *discoveryv1.EndpointSlice) { delete(slice.Labels, discoveryv1.LabelManagedBy) },
		"unknown endpoint":     func(slice *discoveryv1.EndpointSlice) { slice.Endpoints[0].TargetRef = nil },
		"pending endpoint":     func(slice *discoveryv1.EndpointSlice) { slice.Endpoints[0].Conditions.Ready = nil },
		"terminating endpoint": func(slice *discoveryv1.EndpointSlice) { slice.Endpoints[0].Conditions.Terminating = &ready },
	} {
		t.Run(name, func(t *testing.T) {
			candidate := slice.DeepCopy()
			invalidate(candidate)
			if _, err := currentCacheEndpoints([]discoveryv1.EndpointSlice{*candidate}, serviceUID); err == nil {
				t.Fatal("unexpected cache endpoint would weaken acceptance evidence")
			}
		})
	}
}
