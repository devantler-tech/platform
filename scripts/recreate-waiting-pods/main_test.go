package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
)

// cluster answers kubectl from memory. A deleted pod gets a successor.
type cluster struct {
	t       *testing.T
	pods    []corev1.Pod
	nodes   []corev1.Node
	deleted []string
	clock   time.Time
	// stuck names the targets' namespaces whose new pods never become ready.
	stuck string
	// beforeRead runs before each read of one namespace's pods.
	beforeRead func(c *cluster)
	// scaledDown makes every ReplicaSet want no pods, and makes no successors.
	scaledDown bool
	// beforeRemove runs before each delete.
	beforeRemove func(c *cluster)
	// lateReads is how many reads of the pods a successor takes to appear.
	lateReads int
	late      *corev1.Pod
}

func (c *cluster) call(_ context.Context, body []byte, args ...string) ([]byte, error) {
	flag := func(name string) string {
		if i := slices.Index(args, name); i >= 0 {
			return args[i+1]
		}
		return ""
	}
	switch {
	case args[0] == "delete":
		return nil, c.remove(strings.TrimPrefix(args[1], "--raw="), body)
	case args[1] == "nodes":
		if flag("-l") != autoscaledNodes {
			c.t.Fatalf("unexpected node selector in %v", args)
		}
		return json.Marshal(corev1.NodeList{Items: c.nodes})
	case args[1] == "replicaset":
		return c.replicaSet(args[2])
	}
	list := corev1.PodList{TypeMeta: metav1.TypeMeta{Kind: "List"}}
	if slices.Contains(args, "--all-namespaces") {
		list.Items = c.pods
		return json.Marshal(list)
	}
	if c.beforeRead != nil {
		c.beforeRead(c)
	}
	if c.late != nil {
		if c.lateReads--; c.lateReads < 0 {
			c.pods = append(c.pods, *c.late)
			c.late = nil
		}
	}
	selector, err := labels.Parse(flag("-l"))
	if err != nil {
		c.t.Fatal(err)
	}
	for _, p := range c.pods {
		if p.Namespace == flag("-n") && selector.Matches(labels.Set(p.Labels)) {
			list.Items = append(list.Items, p)
		}
	}
	return json.Marshal(list)
}

func (c *cluster) replicaSet(name string) ([]byte, error) {
	set := appsv1.ReplicaSet{TypeMeta: metav1.TypeMeta{Kind: "ReplicaSet"}, Spec: appsv1.ReplicaSetSpec{Replicas: new(int32)}}
	for _, p := range c.pods {
		if p.OwnerReferences[0].Name == name {
			set.UID = p.OwnerReferences[0].UID
			*set.Spec.Replicas++
		}
	}
	if c.scaledDown {
		*set.Spec.Replicas = 0
	}
	if set.UID == "" {
		return nil, nil
	}
	return json.Marshal(set)
}

func (c *cluster) remove(path string, body []byte) error {
	if c.beforeRemove != nil {
		c.beforeRemove(c)
	}
	var options metav1.DeleteOptions
	if err := json.Unmarshal(body, &options); err != nil {
		return err
	}
	i := slices.IndexFunc(c.pods, func(p corev1.Pod) bool {
		return path == "/api/v1/namespaces/"+p.Namespace+"/pods/"+p.Name
	})
	if i < 0 {
		return errors.New("not found")
	}
	old := c.pods[i]
	if *options.Preconditions.UID != old.UID || *options.Preconditions.ResourceVersion != old.ResourceVersion {
		return errors.New("conflict")
	}
	c.deleted = append(c.deleted, old.Name)
	if c.scaledDown {
		c.pods = slices.Delete(c.pods, i, i+1)
		return nil
	}
	successor := *old.DeepCopy()
	successor.Name, successor.UID = old.Name+"-new", old.UID+"-new"
	if old.Namespace != c.stuck {
		makeReady(&successor)
	}
	if c.lateReads > 0 {
		c.late = &successor
		c.pods = slices.Delete(c.pods, i, i+1)
		return nil
	}
	c.pods[i] = successor
	return nil
}

func makeReady(p *corev1.Pod) {
	p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	p.Status.ContainerStatuses[0].State = corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
}

func waitingPod(t target, suffix string) corev1.Pod {
	set, err := labels.ConvertSelectorToLabelsMap(t.selector)
	if err != nil {
		panic(err)
	}
	owner := t.deployment + "-6f69fb6b46"
	if t.revisioned {
		owner = t.deployment + "-0f2ec6a2eb42-6f69fb6b46"
	}
	controller := true
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: t.name + suffix, Namespace: t.namespace, Labels: set, UID: types.UID("uid-" + t.name + suffix), ResourceVersion: "1",
			OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Name: owner, UID: types.UID("rs-" + t.name), Controller: &controller}},
		},
		Spec: corev1.PodSpec{
			NodeName: "old",
			Volumes:  []corev1.Volume{{Name: "scratch", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}},
			Containers: []corev1.Container{{Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("25m"), corev1.ResourceMemory: resource.MustParse("64Mi"),
			}}}},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodPending,
			ContainerStatuses: []corev1.ContainerStatus{{
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}},
			}},
		},
	}
}

func autoscaledNode() corev1.Node {
	return corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "new"},
		Status: corev1.NodeStatus{
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("1Gi"), corev1.ResourcePods: resource.MustParse("10"),
			},
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
		},
	}
}

// everyPodWaits is a cluster in which each target has as many waiting pods as it may.
func everyPodWaits(t *testing.T) *cluster {
	t.Helper()
	c := &cluster{t: t, nodes: []corev1.Node{autoscaledNode()}, clock: time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)}
	for _, target := range targets {
		for i := range target.limit {
			c.pods = append(c.pods, waitingPod(target, fmt.Sprintf("-%d", i)))
		}
	}
	return c
}

func (c *cluster) operation(out *bytes.Buffer) operation {
	return operation{
		call: c.call, out: out, now: func() time.Time { return c.clock },
		sleep: func(d time.Duration) { c.clock = c.clock.Add(d) },
	}
}

func (c *cluster) find(name string) *corev1.Pod {
	i := slices.IndexFunc(c.pods, func(p corev1.Pod) bool { return p.Name == name })
	if i < 0 {
		c.t.Fatalf("no pod %s", name)
	}
	return &c.pods[i]
}

func TestObserveOnlyReads(t *testing.T) {
	c := everyPodWaits(t)
	var out bytes.Buffer
	if err := c.operation(&out).observe(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(c.deleted) != 0 {
		t.Fatalf("observe deleted %v", c.deleted)
	}
	if got := strings.Count(out.String(), "reason ImagePullBackOff, room on an autoscaled node: true"); got != 8 {
		t.Fatalf("want 8 pods with their reason and room, got %d:\n%s", got, out.String())
	}
	if strings.Contains(out.String(), "old") {
		t.Fatalf("a node name was printed:\n%s", out.String())
	}
}

func TestRecreateHandlesTheListInOrder(t *testing.T) {
	c := everyPodWaits(t)
	other := waitingPod(targets[4], "-other")
	other.Namespace = "somewhere-else"
	unlisted := waitingPod(targets[0], "-unlisted")
	unlisted.Labels = map[string]string{"pkg.crossplane.io/provider": "another-provider"}
	c.pods = append(c.pods, other, unlisted)

	var out bytes.Buffer
	if err := c.operation(&out).recreate(t.Context()); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"loafoe-provider-zitadel-0", "devantler-tech-provider-umami-0", "devantler-tech-provider-healthchecks-0",
		"provider-upjet-unifi-0", "flagger-0", "publisher-review-0", "publisher-review-1", "kyverno-reports-controller-0",
	}
	if !slices.Equal(c.deleted, want) {
		t.Fatalf("deleted %v, want %v", c.deleted, want)
	}
}

func TestReadyPodsAreLeftAlone(t *testing.T) {
	c := everyPodWaits(t)
	for i := range c.pods {
		makeReady(&c.pods[i])
	}
	var out bytes.Buffer
	if err := c.operation(&out).recreate(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(c.deleted) != 0 {
		t.Fatalf("deleted %v", c.deleted)
	}
}

func TestPodsThatMustBeLeftAlone(t *testing.T) {
	const name = "loafoe-provider-zitadel-0"
	for want, change := range map[string]func(*corev1.Pod){
		"it is ready": func(p *corev1.Pod) {
			p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		},
		"one of its containers has started": func(p *corev1.Pod) { p.Status.ContainerStatuses[0].RestartCount = 1 },
		"it has storage": func(p *corev1.Pod) {
			p.Spec.Volumes[0].VolumeSource = corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "data"}}
		},
		"it does not belong to the expected Deployment": func(p *corev1.Pod) { p.OwnerReferences[0].Name = "loafoe-provider-zitadel-other-6f69fb6b46" },
		"its identity is incomplete":                    func(p *corev1.Pod) { p.ResourceVersion = "" },
	} {
		t.Run(want, func(t *testing.T) {
			c := everyPodWaits(t)
			change(c.find(name))
			var out bytes.Buffer
			if err := c.operation(&out).recreate(t.Context()); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("want %q, got %v", want, err)
			}
			if len(c.deleted) != 0 {
				t.Fatalf("deleted %v", c.deleted)
			}
			if err := c.operation(&out).observe(t.Context()); err == nil || !strings.Contains(out.String(), "REFUSED loafoe-provider-zitadel") {
				t.Fatalf("observe must refuse too, got %v:\n%s", err, out.String())
			}
		})
	}
}

func TestAStartedExtraContainerIsRefused(t *testing.T) {
	started := []corev1.ContainerStatus{{State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}
	for _, status := range []corev1.PodStatus{{InitContainerStatuses: started}, {EphemeralContainerStatuses: started}} {
		pod := waitingPod(targets[0], "")
		status.ContainerStatuses = pod.Status.ContainerStatuses
		pod.Status = status
		if err := check(targets[0], pod); err == nil || !strings.Contains(err.Error(), "has started") {
			t.Fatalf("got %v", err)
		}
	}
}

// A rollout of KHoist can remove one of its waiting pods while the run is busy.
func TestAPodThatIsGoneDoesNotStopTheRun(t *testing.T) {
	const name = "publisher-review-1"
	terminating := metav1.Now()
	for how, change := range map[string]func(*cluster){
		"removed": func(c *cluster) {
			c.pods = slices.DeleteFunc(c.pods, func(p corev1.Pod) bool { return p.Name == name })
		},
		"being removed": func(c *cluster) { c.find(name).DeletionTimestamp = &terminating },
	} {
		t.Run(how, func(t *testing.T) {
			c := everyPodWaits(t)
			done := false
			c.beforeRead = func(c *cluster) {
				if !done && slices.Contains(c.deleted, "publisher-review-0") {
					done = true
					change(c)
				}
			}
			var out bytes.Buffer
			if err := c.operation(&out).recreate(t.Context()); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.String(), "ALREADY GONE publisher-review: pod "+name) {
				t.Fatalf("not reported:\n%s", out.String())
			}
			if slices.Contains(c.deleted, name) || c.deleted[len(c.deleted)-1] != "kyverno-reports-controller-0" {
				t.Fatalf("deleted %v", c.deleted)
			}
		})
	}
}

// Kubernetes removes the pod after the last read, just before the delete.
func TestAPodThatIsGoneAtTheDeleteDoesNotStopTheRun(t *testing.T) {
	const name = "flagger-0"
	c := everyPodWaits(t)
	c.beforeRemove = func(c *cluster) {
		if len(c.deleted) == 4 {
			c.pods = slices.DeleteFunc(c.pods, func(p corev1.Pod) bool { return p.Name == name })
		}
	}
	var out bytes.Buffer
	if err := c.operation(&out).recreate(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "ALREADY GONE flagger: pod "+name) || slices.Contains(c.deleted, name) {
		t.Fatalf("deleted %v:\n%s", c.deleted, out.String())
	}
}

// The pod changes after the last read, just before the delete.
func TestAPodThatChangedAtTheDeleteStopsTheRun(t *testing.T) {
	c := everyPodWaits(t)
	c.beforeRemove = func(c *cluster) { c.find("loafoe-provider-zitadel-0").ResourceVersion = "2" }
	var out bytes.Buffer
	if err := c.operation(&out).recreate(t.Context()); err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("got %v", err)
	}
	if len(c.deleted) != 0 {
		t.Fatalf("deleted %v", c.deleted)
	}
}

// An evicted pod stays in the list, but its ReplicaSet does not count it.
func TestAFinishedPodDoesNotCountAsTheNewOne(t *testing.T) {
	for _, phase := range []corev1.PodPhase{corev1.PodFailed, corev1.PodSucceeded} {
		t.Run(string(phase), func(t *testing.T) {
			evicted := waitingPod(targets[4], "-evicted")
			evicted.Status = corev1.PodStatus{Phase: phase}
			c := everyPodWaits(t)
			c.pods = []corev1.Pod{*c.find("flagger-0"), evicted}
			c.lateReads = 3
			var out bytes.Buffer
			if err := c.operation(&out).recreate(t.Context()); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.String(), "RECREATED flagger") {
				t.Fatalf("did not wait for the new pod:\n%s", out.String())
			}
		})
	}
}

func TestAPodThatIsBeingRemovedIsNotCounted(t *testing.T) {
	c := everyPodWaits(t)
	extra, now := waitingPod(targets[0], "-extra"), metav1.Now()
	extra.DeletionTimestamp = &now
	c.pods = append(c.pods, extra)
	var out bytes.Buffer
	if err := c.operation(&out).recreate(t.Context()); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(c.deleted, extra.Name) {
		t.Fatalf("deleted %v", c.deleted)
	}
}

// The ReplicaSet is scaled down after the delete, so no new pod comes.
func TestAPodThatIsNoLongerWantedDoesNotStopTheRun(t *testing.T) {
	c := everyPodWaits(t)
	c.scaledDown = true
	start := c.clock
	var out bytes.Buffer
	if err := c.operation(&out).recreate(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(c.deleted) != 8 || strings.Count(out.String(), "NO LONGER WANTED") != 8 {
		t.Fatalf("deleted %v:\n%s", c.deleted, out.String())
	}
	if c.clock.Sub(start) >= readyTimeout {
		t.Fatalf("waited %s for pods that do not come", c.clock.Sub(start))
	}
}

func TestMorePodsThanExpectedAreRefused(t *testing.T) {
	c := everyPodWaits(t)
	c.pods = append(c.pods, waitingPod(targets[0], "-extra"))
	var out bytes.Buffer
	if err := c.operation(&out).recreate(t.Context()); err == nil || !strings.Contains(err.Error(), "expected at most 1") {
		t.Fatalf("got %v", err)
	}
	if len(c.deleted) != 0 {
		t.Fatalf("deleted %v", c.deleted)
	}
}

// The pod starts between the first look and the delete.
func TestStateIsReadAgainBeforeTheDelete(t *testing.T) {
	c := everyPodWaits(t)
	reads := 0
	c.beforeRead = func(c *cluster) {
		if reads++; reads == 2 {
			makeReady(c.find("loafoe-provider-zitadel-0"))
		}
	}
	var out bytes.Buffer
	if err := c.operation(&out).recreate(t.Context()); err == nil || !strings.Contains(err.Error(), "it is ready") {
		t.Fatalf("got %v", err)
	}
	if len(c.deleted) != 0 {
		t.Fatalf("deleted %v", c.deleted)
	}
}

// The delete names the state that was checked, so the API server refuses a newer one.
func TestDeleteCarriesTheCheckedState(t *testing.T) {
	c := everyPodWaits(t)
	pod := *c.find("flagger-0")
	c.find("flagger-0").ResourceVersion = "2"
	var out bytes.Buffer
	if err := c.operation(&out).remove(t.Context(), pod); err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("got %v", err)
	}
}

func TestStopsAtTheFirstPodThatIsNotReady(t *testing.T) {
	c := everyPodWaits(t)
	c.stuck = "flagger-system"
	var out bytes.Buffer
	if err := c.operation(&out).recreate(t.Context()); err == nil || !strings.Contains(err.Error(), "no new pod was ready") {
		t.Fatalf("got %v", err)
	}
	if len(c.deleted) != 5 || c.deleted[4] != "flagger-0" {
		t.Fatalf("deleted %v, want nothing after flagger-0", c.deleted)
	}
	if !strings.HasSuffix(out.String(), "DELETED flagger: pod flagger-0, waiting for the new one\n") {
		t.Fatalf("the output must show how far the run got:\n%s", out.String())
	}
}

func TestStopsWithoutRoom(t *testing.T) {
	for name, change := range map[string]func(*corev1.Node, *cluster){
		"no autoscaled node": func(_ *corev1.Node, c *cluster) { c.nodes = nil },
		"cordoned":           func(n *corev1.Node, _ *cluster) { n.Spec.Unschedulable = true },
		"tainted": func(n *corev1.Node, _ *cluster) {
			n.Spec.Taints = []corev1.Taint{{Key: "x", Effect: corev1.TaintEffectNoSchedule}}
		},
		"not ready": func(n *corev1.Node, _ *cluster) { n.Status.Conditions = nil },
		"no pod slot": func(n *corev1.Node, _ *cluster) {
			n.Status.Allocatable[corev1.ResourcePods] = resource.MustParse("0")
		},
		"memory used by a running pod": func(n *corev1.Node, c *cluster) {
			used := waitingPod(targets[4], "-used")
			used.Namespace, used.Spec.NodeName = "somewhere-else", n.Name
			used.Spec.Containers[0].Resources.Requests[corev1.ResourceMemory] = resource.MustParse("1000Mi")
			c.pods = append(c.pods, used)
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := everyPodWaits(t)
			change(&c.nodes[0], c)
			var out bytes.Buffer
			if err := c.operation(&out).recreate(t.Context()); err == nil || !strings.Contains(err.Error(), "no autoscaled node has room") {
				t.Fatalf("got %v", err)
			}
			if len(c.deleted) != 0 {
				t.Fatalf("deleted %v", c.deleted)
			}
		})
	}
}

func TestStopsInTheNightlyWindow(t *testing.T) {
	c := everyPodWaits(t)
	c.clock = time.Date(2026, 12, 26, 1, 30, 0, 0, time.UTC)
	var out bytes.Buffer
	if err := c.operation(&out).recreate(t.Context()); err == nil || !strings.Contains(err.Error(), "nightly window") {
		t.Fatalf("got %v", err)
	}
	if len(c.deleted) != 0 {
		t.Fatalf("deleted %v", c.deleted)
	}
}

func TestInitContainersCountWhenTheyNeedMore(t *testing.T) {
	pod := waitingPod(targets[0], "")
	pod.Spec.InitContainers = []corev1.Container{{Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
		corev1.ResourceMemory: resource.MustParse("200Mi"),
	}}}}
	cpu, memory := requests(pod)
	if cpu.String() != "25m" || memory.String() != "200Mi" {
		t.Fatalf("got %s and %s", cpu.String(), memory.String())
	}
}
