package main

import (
	"context"
	"os"
	"os/exec"
	"slices"

	talos "github.com/siderolabs/talos/pkg/machinery/client"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

const databaseLabel = "cnpg.io/cluster"

var (
	podResource         = schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	databaseResource    = schema.GroupVersionResource{Group: "postgresql.cnpg.io", Version: "v1", Resource: "clusters"}
	statefulSetResource = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "statefulsets"}
	deploymentResource  = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	volumeResource      = schema.GroupVersionResource{Group: "longhorn.io", Version: "v1beta2", Resource: "volumes"}
	budgetResource      = schema.GroupVersionResource{Group: "policy", Version: "v1", Resource: "poddisruptionbudgets"}
	attachmentResource  = schema.GroupVersionResource{Group: "storage.k8s.io", Version: "v1", Resource: "volumeattachments"}
	usageResource       = schema.GroupVersionResource{Group: "metrics.k8s.io", Version: "v1beta1", Resource: "pods"}
)

func (p *production) list(ctx context.Context, resource schema.GroupVersionResource, selector string) ([]unstructured.Unstructured, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	found, err := p.kubernetes.Resource(resource).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return nil, errKubernetes
	}
	return found.Items, nil
}

func (p *production) health(ctx context.Context) (health, error) {
	var lists [5][]unstructured.Unstructured
	for i, source := range []struct {
		resource schema.GroupVersionResource
		selector string
	}{{databaseResource, ""}, {podResource, databaseLabel}, {statefulSetResource, ""}, {volumeResource, ""}, {deploymentResource, ""}} {
		var err error
		if lists[i], err = p.list(ctx, source.resource, source.selector); err != nil {
			return health{}, err
		}
	}
	return health{
		databases:    databases(lists[0], lists[1]),
		statefulSets: statefulSets(lists[2]),
		deployments:  deployments(lists[4]),
		volumes:      attachedVolumes(lists[3]),
		pluginReady: slices.ContainsFunc(lists[4], func(d unstructured.Unstructured) bool {
			return fullName(d) == "cnpg-system/plugin-barman-cloud" && number(d, 0, "status", "availableReplicas") > 0
		}),
	}, nil
}

// databases counts only the pods that are ready and not on their way out,
// because the operator's own numbers can be older.
func databases(clusters, pods []unstructured.Unstructured) []database {
	var out []database
	for _, cluster := range clusters {
		phase, _, _ := unstructured.NestedString(cluster.Object, "status", "phase")
		primary, _, _ := unstructured.NestedString(cluster.Object, "status", "currentPrimary")
		d := database{name: fullName(cluster), instances: number(cluster, 1, "spec", "instances"), healthy: phase == "Cluster in healthy state"}
		used := map[string]bool{}
		for _, pod := range pods {
			if pod.GetNamespace() != cluster.GetNamespace() || pod.GetLabels()[databaseLabel] != cluster.GetName() || !podReady(pod) {
				continue
			}
			node, _, _ := unstructured.NestedString(pod.Object, "spec", "nodeName")
			d.ready++
			d.sharesServer = d.sharesServer || used[node]
			used[node] = true
			if pod.GetName() == primary {
				d.primaryReady, d.primaryNode = true, node
			}
		}
		out = append(out, d)
	}
	return out
}

func statefulSets(items []unstructured.Unstructured) []statefulSet {
	var out []statefulSet
	for _, item := range items {
		out = append(out, statefulSet{fullName(item), number(item, 1, "spec", "replicas"), number(item, 0, "status", "readyReplicas")})
	}
	return out
}

func deployments(items []unstructured.Unstructured) []deployment {
	var out []deployment
	for _, item := range items {
		out = append(out, deployment{fullName(item), number(item, 1, "spec", "replicas"), number(item, 0, "status", "availableReplicas")})
	}
	return out
}

func attachedVolumes(items []unstructured.Unstructured) []volume {
	var out []volume
	for _, item := range items {
		state, _, _ := unstructured.NestedString(item.Object, "status", "state")
		robustness, _, _ := unstructured.NestedString(item.Object, "status", "robustness")
		if state != "detached" {
			out = append(out, volume{item.GetName(), robustness, number(item, 0, "spec", "numberOfReplicas")})
		}
	}
	return out
}

func podReady(pod unstructured.Unstructured) bool {
	conditions, _, _ := unstructured.NestedSlice(pod.Object, "status", "conditions")
	return pod.GetDeletionTimestamp() == nil && slices.ContainsFunc(conditions, func(raw any) bool {
		condition, ok := raw.(map[string]any)
		return ok && condition["type"] == "Ready" && condition["status"] == "True"
	})
}

func fullName(item unstructured.Unstructured) string {
	return item.GetNamespace() + "/" + item.GetName()
}

func number(item unstructured.Unstructured, missing int, path ...string) int {
	value, found, err := unstructured.NestedInt64(item.Object, path...)
	if err != nil || !found {
		return missing
	}
	return int(value)
}

func (p *production) immovable(ctx context.Context, name string) (string, error) {
	var lists [3][]unstructured.Unstructured
	for i, resource := range []schema.GroupVersionResource{podResource, budgetResource, databaseResource} {
		var err error
		if lists[i], err = p.list(ctx, resource, ""); err != nil {
			return "", err
		}
	}
	return immovablePod(name, lists[0], lists[1], lists[2])
}

// immovablePod judges the pods the drain would evict. Kubernetes evicts a
// pod that has not started or has ended whatever its budget says. The operator moves the main
// copy of a database that has another member, so its budget is no obstacle.
func immovablePod(server string, pods, budgets, clusters []unstructured.Unstructured) (string, error) {
	members := map[string]int{}
	for _, cluster := range clusters {
		members[fullName(cluster)] = number(cluster, 1, "spec", "instances")
	}
	for _, pod := range pods {
		node, _, _ := unstructured.NestedString(pod.Object, "spec", "nodeName")
		phase, _, _ := unstructured.NestedString(pod.Object, "status", "phase")
		set := pod.GetLabels()
		if node != server || slices.Contains([]string{"Succeeded", "Failed", "Pending"}, phase) || set["longhorn.io/component"] == "instance-manager" ||
			slices.ContainsFunc(pod.GetOwnerReferences(), func(o metav1.OwnerReference) bool { return o.Kind == "DaemonSet" }) ||
			set["cnpg.io/instanceRole"] == "primary" && members[pod.GetNamespace()+"/"+set[databaseLabel]] > 1 {
			continue
		}
		for _, item := range budgets {
			var budget policyv1.PodDisruptionBudget
			if runtime.DefaultUnstructuredConverter.FromUnstructured(item.Object, &budget) != nil {
				return "", errKubernetes
			}
			selector, err := metav1.LabelSelectorAsSelector(budget.Spec.Selector)
			if err != nil {
				return "", errKubernetes
			}
			if budget.Namespace != pod.GetNamespace() || !selector.Matches(labels.Set(set)) || budget.Status.DisruptionsAllowed > 0 {
				continue
			}
			// A pod that is not ready may leave while enough others are healthy.
			if podReady(pod) || budget.Status.CurrentHealthy < budget.Status.DesiredHealthy {
				return fullName(pod), nil
			}
		}
	}
	return "", nil
}

// attached counts the disks Kubernetes still attaches to the server.
func (p *production) attached(ctx context.Context, name string) (int, error) {
	items, err := p.list(ctx, attachmentResource, "")
	if err != nil {
		return 0, err
	}
	count := 0
	for _, item := range items {
		if node, _, _ := unstructured.NestedString(item.Object, "spec", "nodeName"); node == name {
			count++
		}
	}
	return count, nil
}

// drain uses evictions, so every disruption budget counts. It has no --force: a
// pod that nothing would start again stops it. Longhorn does not recreate its
// instance managers on a closed server, so they stay and keep every copy of the
// volumes until the restart.
func (p *production) drain(ctx context.Context, name string) error {
	return kubectl(ctx, "drain", name, "--ignore-daemonsets", "--delete-emptydir-data",
		"--pod-selector=longhorn.io/component!=instance-manager", "--timeout=15m")
}

func (p *production) open(ctx context.Context, name string) error {
	return kubectl(ctx, "uncordon", name)
}

// kubectl prints what it does: names of pods and budgets, never the settings.
func kubectl(ctx context.Context, args ...string) error {
	command := exec.CommandContext(ctx, "kubectl", append([]string{"--context=admin@prod"}, args...)...)
	command.Stdout, command.Stderr = os.Stdout, os.Stdout
	return command.Run()
}

func (p *production) restart(ctx context.Context, s server) error {
	ctx, cancel := context.WithTimeout(talos.WithNode(ctx, s.address), requestTimeout)
	defer cancel()
	if p.talos.Reboot(ctx) != nil {
		return errServer
	}
	return nil
}

// workerLabel is on every pod that can hold an agent run.
const workerLabel = "ate.dev/worker-pool"

// busyMemory separates a worker with a run from an idle one. In a day of runs in December
// 2026 a run used at least 390 MiB, and an idle worker 3 to 13 MiB, or up to 208 MiB while
// files of its last run were still cached. A wrong answer in between only makes the restart wait.
var busyMemory = resource.MustParse("128Mi")

func (p *production) busyWorkers(ctx context.Context) (int, error) {
	pods, err := p.list(ctx, podResource, workerLabel)
	if err != nil {
		return 0, err
	}
	usage, err := p.list(ctx, usageResource, workerLabel)
	if err != nil {
		return 0, err
	}
	return countBusy(pods, usage)
}

// countBusy fails without any worker and counts one without a measurement as busy, so
// missing numbers never look like a gap.
func countBusy(pods, usage []unstructured.Unstructured) (int, error) {
	used := map[string]resource.Quantity{}
	for _, item := range usage {
		containers, _, _ := unstructured.NestedSlice(item.Object, "containers")
		var sum resource.Quantity
		for _, raw := range containers {
			container, _ := raw.(map[string]any)
			text, _, _ := unstructured.NestedString(container, "usage", "memory")
			memory, err := resource.ParseQuantity(text)
			if err != nil {
				return 0, errKubernetes
			}
			sum.Add(memory)
		}
		if len(containers) > 0 {
			used[fullName(item)] = sum
		}
	}
	workers, busy := 0, 0
	for _, pod := range pods {
		if phase, _, _ := unstructured.NestedString(pod.Object, "status", "phase"); phase == "Succeeded" || phase == "Failed" {
			continue
		}
		workers++
		if memory, measured := used[fullName(pod)]; !measured || memory.Cmp(busyMemory) >= 0 {
			busy++
		}
	}
	if workers == 0 {
		return 0, errKubernetes
	}
	return busy, nil
}
