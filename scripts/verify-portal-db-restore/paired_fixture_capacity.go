package main

import (
	"encoding/json"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation"
	podresource "k8s.io/component-helpers/resource"
)

type pairedFixtureCapacity struct {
	EligibleWorkers        int `json:"eligibleWorkers"`
	RequiredDatabasePods   int `json:"requiredDatabasePods"`
	AvailableDatabaseSlots int `json:"availableDatabaseSlots"`
}

func (k client) verifyPairedFixtureCapacity(run, image string) (pairedFixtureCapacity, error) {
	summary := pairedFixtureCapacity{}
	evidence := refusal{"capacity-evidence"}
	if !imagePattern.MatchString(image) {
		return summary, evidence
	}
	databases := pairedFixtureDatabases(run, pairedRestoreNamespace+run, image)
	summary.RequiredDatabasePods = len(databases)
	// Both fixture databases use the same single-instance restore specification.
	requests := []v1.ResourceName{v1.ResourceCPU, v1.ResourceMemory}
	slot := v1.ResourceList{v1.ResourcePods: *resource.NewQuantity(1, resource.DecimalSI)}
	for _, name := range requests {
		quantity, err := resource.ParseQuantity(str(databases[0], "spec", "resources", "requests", string(name)))
		if err != nil || quantity.Sign() <= 0 {
			return summary, evidence
		}
		slot[name] = quantity
	}

	raw, err := k.call("", nil, "get", "nodes", "-l", baselineLabel+"=true", "-o", "json")
	var nodes v1.NodeList
	if err != nil || json.Unmarshal(raw, &nodes) != nil || nodes.Items == nil || nodes.Continue != "" {
		return summary, evidence
	}
	seen := make(map[string]bool, len(nodes.Items))
	for _, node := range nodes.Items {
		if len(validation.IsDNS1123Subdomain(node.Name)) != 0 || seen[node.Name] || node.Labels[baselineLabel] != "true" {
			return summary, evidence
		}
		seen[node.Name] = true
		if !pairedFixtureWorkerEligible(node) {
			continue
		}
		summary.EligibleWorkers++
		headroom, err := k.pairedFixtureWorkerHeadroom(node)
		if err != nil {
			return summary, evidence
		}
		// Subtract each slot in turn so free CPU and memory on separate workers
		// cannot add up to a database that fits nowhere.
		for summary.AvailableDatabaseSlots < summary.RequiredDatabasePods &&
			headroom.Cpu().Cmp(*slot.Cpu()) >= 0 &&
			headroom.Memory().Cmp(*slot.Memory()) >= 0 &&
			headroom.Pods().Cmp(*slot.Pods()) >= 0 {
			subtractFixtureRequests(headroom, slot)
			summary.AvailableDatabaseSlots++
		}
	}
	if summary.AvailableDatabaseSlots < summary.RequiredDatabasePods {
		return summary, refusal{"capacity-insufficient"}
	}
	return summary, nil
}

func pairedFixtureWorkerEligible(node v1.Node) bool {
	if node.Spec.Unschedulable || node.DeletionTimestamp != nil {
		return false
	}
	for _, taint := range node.Spec.Taints {
		if taint.Effect == v1.TaintEffectNoSchedule || taint.Effect == v1.TaintEffectNoExecute {
			return false
		}
	}
	for _, condition := range node.Status.Conditions {
		if condition.Type == v1.NodeReady {
			return condition.Status == v1.ConditionTrue
		}
	}
	return false
}

func (k client) pairedFixtureWorkerHeadroom(node v1.Node) (v1.ResourceList, error) {
	headroom := node.Status.Allocatable.DeepCopy()
	if headroom.Cpu().Sign() <= 0 || headroom.Memory().Sign() <= 0 || headroom.Pods().Sign() <= 0 {
		return nil, errRefused
	}
	raw, err := k.call("", nil, "get", "pods", "--all-namespaces", "--field-selector", "spec.nodeName="+node.Name, "-o", "json")
	var pods v1.PodList
	if err != nil || json.Unmarshal(raw, &pods) != nil || pods.Items == nil || pods.Continue != "" {
		return nil, errRefused
	}
	for _, pod := range pods.Items {
		if pod.Spec.NodeName != node.Name || len(pod.Spec.Containers) == 0 {
			return nil, errRefused
		}
		if pod.Status.Phase == v1.PodSucceeded || pod.Status.Phase == v1.PodFailed {
			continue
		}
		requests := podresource.PodRequests(&pod, podresource.PodResourcesOptions{
			UseStatusResources: true,
			// Count like the cluster's 1.36 scheduler. After a pod is shrunk in
			// place, its pod-level status keeps reporting the old request. This
			// newer library would use it for every pod; the scheduler uses it
			// only when the pod itself sets a request.
			InPlacePodLevelResourcesVerticalScalingEnabled: pod.Spec.Resources != nil,
			UseDRANodeAllocatableResourceClaimStatus:       true,
		})
		requests[v1.ResourcePods] = *resource.NewQuantity(1, resource.DecimalSI)
		subtractFixtureRequests(headroom, requests)
	}
	return headroom, nil
}

func subtractFixtureRequests(headroom, requests v1.ResourceList) {
	for _, name := range [...]v1.ResourceName{v1.ResourceCPU, v1.ResourceMemory, v1.ResourcePods} {
		remaining := headroom[name]
		remaining.Sub(requests[name])
		headroom[name] = remaining
	}
}
