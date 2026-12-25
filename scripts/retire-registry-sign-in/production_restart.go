package main

import (
	"context"
	"os"
	"os/exec"
	"slices"

	talos "github.com/siderolabs/talos/pkg/machinery/client"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

const databaseLabel = "cnpg.io/cluster"

var (
	podResource         = schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	databaseResource    = schema.GroupVersionResource{Group: "postgresql.cnpg.io", Version: "v1", Resource: "clusters"}
	statefulSetResource = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "statefulsets"}
	deploymentResource  = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	volumeResource      = schema.GroupVersionResource{Group: "longhorn.io", Version: "v1beta2", Resource: "volumes"}
	attachmentResource  = schema.GroupVersionResource{Group: "storage.k8s.io", Version: "v1", Resource: "volumeattachments"}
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
