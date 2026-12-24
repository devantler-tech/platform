package main

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestPairedFixtureCapacity(t *testing.T) {
	first := fixtureCapacityNode("first", "100m", "512Mi", "2")
	second := fixtureCapacityNode("second", "50m", "256Mi", "1")
	memoryOnly := fixtureCapacityNode("memory-only", "49m", "1Gi", "8")
	cpuOnly := fixtureCapacityNode("cpu-only", "1", "255Mi", "8")
	podLimit := fixtureCapacityNode("pod-limit", "1", "1Gi", "1")
	cordoned := fixtureCapacityNode("cordoned", "1", "1Gi", "8")
	cordoned.Spec.Unschedulable = true

	pod := v1.Pod{
		Spec: v1.PodSpec{
			NodeName: first.Name,
			Containers: []v1.Container{{
				Resources: v1.ResourceRequirements{Requests: v1.ResourceList{v1.ResourceMemory: resource.MustParse("16Mi")}},
			}},
			InitContainers: []v1.Container{{
				Resources: v1.ResourceRequirements{Requests: v1.ResourceList{v1.ResourceMemory: resource.MustParse("128Mi")}},
			}},
			Overhead: v1.ResourceList{v1.ResourceMemory: resource.MustParse("32Mi")},
		},
	}
	// A pod shrunk in place: its container runs at the new request, while the
	// pod-level status still reports the old one.
	shrunk := v1.Pod{
		Spec: v1.PodSpec{
			NodeName: first.Name,
			Containers: []v1.Container{{
				Name:      "app",
				Resources: v1.ResourceRequirements{Requests: v1.ResourceList{v1.ResourceMemory: resource.MustParse("64Mi")}},
			}},
		},
		Status: v1.PodStatus{
			Phase:              v1.PodRunning,
			AllocatedResources: v1.ResourceList{v1.ResourceMemory: resource.MustParse("64Mi")},
			Resources:          &v1.ResourceRequirements{Requests: v1.ResourceList{v1.ResourceMemory: resource.MustParse("128Mi")}},
			ContainerStatuses: []v1.ContainerStatus{{
				Name:               "app",
				AllocatedResources: v1.ResourceList{v1.ResourceMemory: resource.MustParse("64Mi")},
				Resources:          &v1.ResourceRequirements{Requests: v1.ResourceList{v1.ResourceMemory: resource.MustParse("64Mi")}},
			}},
		},
	}
	// The shrink is still under way: the container has not given its memory back.
	shrinking := *shrunk.DeepCopy()
	shrinking.Status.ContainerStatuses[0].Resources.Requests[v1.ResourceMemory] = resource.MustParse("128Mi")
	// A request set on the pod itself counts with the pod-level status.
	podLevel := *shrunk.DeepCopy()
	podLevel.Spec.Resources = &v1.ResourceRequirements{Requests: v1.ResourceList{v1.ResourceMemory: resource.MustParse("64Mi")}}
	roomy := fixtureCapacityNode(first.Name, "100m", "576Mi", "3")
	terminated := pod
	terminated.Status.Phase = v1.PodSucceeded
	running := pod
	running.Status.Phase = v1.PodRunning

	for _, tt := range []struct {
		name        string
		nodes       []v1.Node
		pods        map[string]v1.PodList
		wantPhase   string
		wantWorkers int
		wantSlots   int
	}{
		{name: "both pods fit on one worker", nodes: []v1.Node{first}, wantWorkers: 1, wantSlots: 2},
		{name: "both pods fit on separate workers", nodes: []v1.Node{second, fixtureCapacityNode("other", "50m", "256Mi", "1")}, wantWorkers: 2, wantSlots: 2},
		{name: "completed workloads free their slots", nodes: []v1.Node{first}, pods: map[string]v1.PodList{first.Name: {Items: []v1.Pod{terminated}}}, wantWorkers: 1, wantSlots: 2},
		{name: "one fitting pod cannot admit the fixture", nodes: []v1.Node{second}, wantPhase: "capacity-insufficient"},
		{name: "init requests and overhead count", nodes: []v1.Node{first}, pods: map[string]v1.PodList{first.Name: {Items: []v1.Pod{running}}}, wantPhase: "capacity-insufficient"},
		{name: "a pod shrunk in place counts at its new size", nodes: []v1.Node{roomy}, pods: map[string]v1.PodList{first.Name: {Items: []v1.Pod{shrunk}}}, wantWorkers: 1, wantSlots: 2},
		{name: "a pod still shrinking counts at its old size", nodes: []v1.Node{roomy}, pods: map[string]v1.PodList{first.Name: {Items: []v1.Pod{shrinking}}}, wantPhase: "capacity-insufficient"},
		{name: "a pod-level request counts at its reported size", nodes: []v1.Node{roomy}, pods: map[string]v1.PodList{first.Name: {Items: []v1.Pod{podLevel}}}, wantPhase: "capacity-insufficient"},
		{name: "fragmented resources cannot be pooled", nodes: []v1.Node{memoryOnly, cpuOnly}, wantPhase: "capacity-insufficient"},
		{name: "pod limit can block otherwise sufficient resources", nodes: []v1.Node{podLimit}, wantPhase: "capacity-insufficient"},
		{name: "cordoned workers contribute no slots", nodes: []v1.Node{cordoned}, wantPhase: "capacity-insufficient"},
		{name: "partial inventory cannot authorize placement", nodes: []v1.Node{first}, pods: map[string]v1.PodList{
			first.Name: {ListMeta: metav1.ListMeta{Continue: "remaining"}, Items: []v1.Pod{}},
		}, wantPhase: "capacity-evidence"},
		{name: "missing node inventory is unknown", wantPhase: "capacity-evidence"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			k := client{ctx: t.Context(), command: func(_ context.Context, args []string, input []byte) ([]byte, error) {
				if len(input) != 0 || !reflect.DeepEqual(args[:3], []string{"--context", "admin@prod", "--request-timeout=30s"}) {
					t.Fatalf("unexpected capacity operation: %v", args)
				}
				args = args[3:]
				if reflect.DeepEqual(args, []string{"get", "nodes", "-l", baselineLabel + "=true", "-o", "json"}) {
					return json.Marshal(v1.NodeList{Items: tt.nodes})
				}
				if len(args) != 7 || !strings.HasPrefix(args[4], "spec.nodeName=") ||
					!reflect.DeepEqual(args, []string{"get", "pods", "--all-namespaces", "--field-selector", args[4], "-o", "json"}) {
					t.Fatalf("unexpected capacity operation: %v", args)
				}
				if pods, ok := tt.pods[strings.TrimPrefix(args[4], "spec.nodeName=")]; ok {
					return json.Marshal(pods)
				}
				return json.Marshal(v1.PodList{Items: []v1.Pod{}})
			}}
			got, err := k.verifyPairedFixtureCapacity("123", "ghcr.io/cloudnative-pg/postgresql:18.7-system-trixie")
			if tt.wantPhase != "" {
				var phase refusal
				if !errors.As(err, &phase) || phase.phase != tt.wantPhase {
					t.Fatalf("got %v, want refusal %s", err, tt.wantPhase)
				}
				return
			}
			want := pairedFixtureCapacity{tt.wantWorkers, 2, tt.wantSlots}
			if err != nil || got != want {
				t.Fatalf("got %+v (%v), want %+v", got, err, want)
			}
		})
	}
}

func fixtureCapacityNode(name, cpu, memory, pods string) v1.Node {
	return v1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{baselineLabel: "true"}},
		Status: v1.NodeStatus{
			Conditions: []v1.NodeCondition{{Type: v1.NodeReady, Status: v1.ConditionTrue}},
			Allocatable: v1.ResourceList{
				v1.ResourceCPU:    resource.MustParse(cpu),
				v1.ResourceMemory: resource.MustParse(memory),
				v1.ResourcePods:   resource.MustParse(pods),
			},
		},
	}
}
