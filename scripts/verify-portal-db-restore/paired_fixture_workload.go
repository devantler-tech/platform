package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"reflect"
	"strings"
	"time"
)

type pairedFixtureWorkload struct {
	deployment, component, container, phase string
}

func (w pairedFixtureWorkload) diagnostic(suffix string) error {
	return refusal{"fixture-" + w.phase + "-" + suffix}
}

func restrictedFixturePod(user int) object {
	return object{
		"automountServiceAccountToken": false, "enableServiceLinks": false,
		"dnsConfig": object{"options": []any{object{"name": "ndots", "value": "1"}}},
		"securityContext": object{
			"runAsNonRoot": true, "runAsUser": user, "runAsGroup": user, "fsGroup": user,
			"fsGroupChangePolicy": "OnRootMismatch",
			"seccompProfile":      object{"type": "RuntimeDefault"},
		},
	}
}

func restrictedFixtureContainer() object {
	return object{
		"allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true,
		"runAsNonRoot":   true,
		"capabilities":   object{"drop": []any{"ALL"}},
		"seccompProfile": object{"type": "RuntimeDefault"},
		"seLinuxOptions": object{},
	}
}

func pairedFixtureDeployment(run, namespace, name string, selector, pod object) object {
	return object{
		"apiVersion": "apps/v1", "kind": "Deployment", "metadata": metadata(name, namespace, run),
		"spec": object{
			"replicas": 1, "strategy": object{"type": "Recreate"}, "selector": object{"matchLabels": selector},
			"template": object{"metadata": object{"labels": selector}, "spec": pod},
		},
	}
}

func pairedFixtureWebResources() object {
	return object{
		"requests": object{"cpu": "50m", "memory": "64Mi"},
		"limits":   object{"memory": "256Mi"},
	}
}

func pairedFixtureHealthProbe(scheme, port, host string) object {
	http := object{"scheme": scheme, "path": "/healthz", "port": port}
	if host != "" {
		http["httpHeaders"] = []any{object{"name": "Host", "value": host}}
	}
	return object{"httpGet": http, "periodSeconds": 5, "timeoutSeconds": 3}
}

func (k client) verifyHeldFixturePod(binding pairedRestoreBinding, workload pairedFixtureWorkload, revision pairedRestoreRevision, expected object) (string, error) {
	run := binding.Run
	namespace := pairedRestoreNamespace + run
	pods, err := k.fixtureWorkloadPods(run, namespace, workload.component)
	if err != nil || len(pods) != 1 {
		return "", workload.diagnostic("pod")
	}
	pod := pods[0]
	name, uid := str(pod, "metadata", "name"), str(pod, "metadata", "uid")
	spec, _ := pod["spec"].(object)
	replicaRef := fixtureController(pod, "ReplicaSet")
	replicaName, replicaUID := str(replicaRef, "name"), str(replicaRef, "uid")
	if !matchesPairedResource(pod, "v1", "Pod", run, namespace, name) || str(pod, "status", "phase") != "Running" || !ready(pod, "Ready") ||
		!distinctPairedResourceUIDs(binding.NamespaceUID, binding.IdentityService.UID, revision.UID, replicaUID, uid) ||
		!strings.HasPrefix(replicaName, workload.deployment+"-") || !strings.HasPrefix(name, replicaName+"-") ||
		!matchesHeldFixturePod(spec, expected) || !fixtureContainersReady(pod, expected, workload.container) {
		return "", workload.diagnostic("pod")
	}
	if !k.fixtureReplicaSetMatches(binding, workload, revision, replicaRef) {
		return "", workload.diagnostic("replicaset")
	}
	return uid, nil
}

func (k client) fixtureReplicaSetMatches(binding pairedRestoreBinding, workload pairedFixtureWorkload, revision pairedRestoreRevision, replicaRef object) bool {
	namespace := pairedRestoreNamespace + binding.Run
	replicaName, replicaUID := str(replicaRef, "name"), str(replicaRef, "uid")
	replica, err := k.get(namespace, "replicasets.apps", replicaName)
	controller := fixtureController(replica, "Deployment")
	return err == nil && matchesPairedResource(replica, "apps/v1", "ReplicaSet", binding.Run, namespace, replicaName) &&
		str(replica, "metadata", "uid") == replicaUID && str(controller, "name") == workload.deployment &&
		str(controller, "uid") == revision.UID
}

func fixtureController(o object, kind string) object {
	refs, _ := value(o, "metadata", "ownerReferences").([]any)
	for _, entry := range refs {
		ref, _ := entry.(object)
		if ref["controller"] == true && str(ref, "apiVersion") == "apps/v1" && str(ref, "kind") == kind {
			return ref
		}
	}
	return nil
}

func fixtureContainersReady(pod, expected object, principal string) bool {
	statuses, _ := value(pod, "status", "containerStatuses").([]any)
	containers, _ := expected["containers"].([]any)
	if len(statuses) == 0 || len(statuses) != len(containers) {
		return false
	}
	readyNames := make(map[string]bool, len(statuses))
	for _, status := range statuses {
		container, _ := status.(object)
		name := str(container, "name")
		if name == "" || readyNames[name] || container["ready"] != true || str(container, "imageID") == "" {
			return false
		}
		readyNames[name] = true
	}
	for _, plan := range containers {
		container, _ := plan.(object)
		if !readyNames[str(container, "name")] {
			return false
		}
	}
	return readyNames[principal]
}

func pairedFixtureSecret(binding pairedRestoreBinding, namespace, name, kind string, inputs map[string]string) object {
	meta := metadata(name, namespace, binding.Run)
	meta["ownerReferences"] = []any{object{
		"apiVersion": "v1", "kind": "Namespace", "name": namespace, "uid": binding.NamespaceUID,
	}}
	data := object{}
	for key, input := range inputs {
		data[key] = base64.StdEncoding.EncodeToString([]byte(input))
	}
	return object{"apiVersion": "v1", "kind": "Secret", "metadata": meta, "type": kind, "immutable": true, "data": data}
}

func (k client) installHeldFixtureSecret(binding pairedRestoreBinding, workload pairedFixtureWorkload, expected object) (string, error) {
	namespace := pairedRestoreNamespace + binding.Run
	created, err := k.create(expected)
	uid := str(created, "metadata", "uid")
	if err != nil || !matchesFixtureSecret(expected, created, binding, namespace, uid) {
		return "", workload.diagnostic("secret-create")
	}
	if !k.matchHeldFixtureSecret(binding, expected, uid) {
		return "", workload.diagnostic("secret-readback")
	}
	return uid, nil
}

func (k client) matchHeldFixtureSecret(binding pairedRestoreBinding, expected object, uid string) bool {
	namespace := pairedRestoreNamespace + binding.Run
	live, err := k.get(namespace, "secrets", str(expected, "metadata", "name"))
	return err == nil && matchesFixtureSecret(expected, live, binding, namespace, uid)
}

func matchesFixtureSecret(expected, live object, binding pairedRestoreBinding, namespace, uid string) bool {
	return distinctPairedResourceUIDs(binding.NamespaceUID, uid) &&
		matchesPairedResource(live, "v1", "Secret", binding.Run, namespace, str(expected, "metadata", "name")) &&
		str(live, "metadata", "uid") == uid && live["type"] == expected["type"] && live["immutable"] == true &&
		reflect.DeepEqual(live["data"], expected["data"]) &&
		reflect.DeepEqual(value(live, "metadata", "ownerReferences"), value(expected, "metadata", "ownerReferences"))
}

func (k client) installHeldFixturePolicy(binding pairedRestoreBinding, workload pairedFixtureWorkload, expected object) (string, error) {
	created, err := k.create(expected)
	uid := str(created, "metadata", "uid")
	if err != nil || !matchesFixturePolicy(created, expected, binding, pairedRestoreNamespace+binding.Run, uid) {
		return "", workload.diagnostic("policy-create")
	}
	return uid, nil
}

func (k client) matchHeldFixturePolicy(binding pairedRestoreBinding, expected object, uid string) bool {
	namespace := pairedRestoreNamespace + binding.Run
	live, err := k.get(namespace, "ciliumnetworkpolicies.cilium.io", str(expected, "metadata", "name"))
	return err == nil && matchesFixturePolicy(live, expected, binding, namespace, uid)
}

func matchesFixturePolicy(live, expected object, binding pairedRestoreBinding, namespace, uid string) bool {
	return distinctPairedResourceUIDs(binding.NamespaceUID, binding.Policy.UID, uid) &&
		matchesPairedResource(live, "cilium.io/v2", "CiliumNetworkPolicy", binding.Run, namespace, str(expected, "metadata", "name")) &&
		str(live, "metadata", "uid") == uid && number(live, "metadata", "generation") == 1 && reflect.DeepEqual(live["spec"], expected["spec"])
}

func pairedFixturePortMatches(container, expected object) bool {
	ports, present := container["ports"].([]any)
	planned, _ := expected["ports"].([]any)
	if len(planned) == 0 {
		return container["ports"] == nil || present && len(ports) == 0
	}
	if len(ports) != 1 || len(planned) != 1 {
		return false
	}
	port, _ := ports[0].(object)
	want, _ := planned[0].(object)
	protocol := str(port, "protocol")
	return value(port, "containerPort") == value(want, "containerPort") && str(port, "name") == str(want, "name") &&
		(protocol == "TCP" || protocol == "") && number(port, "hostPort") == 0 && str(port, "hostIP") == ""
}

func pairedFixtureDeploymentMatches(live, expected object, binding pairedRestoreBinding, revision pairedRestoreRevision) bool {
	namespace := pairedRestoreNamespace + binding.Run
	name := str(expected, "metadata", "name")
	if !matchesPairedResource(live, "apps/v1", "Deployment", binding.Run, namespace, name) ||
		!distinctPairedResourceUIDs(binding.NamespaceUID, binding.IdentityService.UID, revision.UID) || !revision.matches(live) {
		return false
	}
	// Kubernetes defaults the Deployment and container fields on admission.
	// Normalize number types and compare the fields that bind its identity,
	// executable, credentials and security context.
	input, err := json.Marshal(expected["spec"])
	if err != nil {
		return false
	}
	var plan object
	if json.Unmarshal(input, &plan) != nil {
		return false
	}
	actual, _ := live["spec"].(object)
	actualLabels, _ := value(actual, "template", "metadata", "labels").(object)
	plannedLabels, _ := value(plan, "template", "metadata", "labels").(object)
	// The add-recommended-labels policy stamps the workload's name onto the
	// Pod template when the original request does not declare this label.
	const nameLabel = "app.kubernetes.io/name"
	if _, declared := plannedLabels[nameLabel]; plannedLabels != nil && !declared && actualLabels[nameLabel] == name {
		plannedLabels[nameLabel] = name
	}
	if actual["replicas"] != plan["replicas"] || !reflect.DeepEqual(actual["selector"], plan["selector"]) ||
		str(actual, "strategy", "type") != str(plan, "strategy", "type") ||
		!reflect.DeepEqual(actualLabels, plannedLabels) {
		return false
	}
	pod, _ := value(actual, "template", "spec").(object)
	wanted, _ := value(plan, "template", "spec").(object)
	return matchesHeldFixturePod(pod, wanted)
}

func matchesHeldFixturePod(pod, expected object) bool {
	if pod["hostNetwork"] == true || pod["hostIPC"] == true || pod["hostPID"] == true || pod["shareProcessNamespace"] == true ||
		pod["automountServiceAccountToken"] != false || pod["enableServiceLinks"] != false ||
		!reflect.DeepEqual(pod["securityContext"], expected["securityContext"]) || !reflect.DeepEqual(pod["dnsConfig"], expected["dnsConfig"]) ||
		!reflect.DeepEqual(pod["volumes"], expected["volumes"]) {
		return false
	}
	for _, name := range []string{"hostAliases", "initContainers", "ephemeralContainers"} {
		if other, _ := pod[name].([]any); len(other) != 0 {
			return false
		}
	}
	actual, _ := pod["containers"].([]any)
	desired, _ := expected["containers"].([]any)
	if len(actual) == 0 || len(actual) != len(desired) {
		return false
	}
	for index, candidate := range actual {
		container, _ := candidate.(object)
		planned, _ := desired[index].(object)
		if !matchesHeldFixtureContainer(container, planned) {
			return false
		}
	}
	return true
}

func matchesHeldFixtureContainer(container, planned object) bool {
	if container["envFrom"] != nil || container["lifecycle"] != nil || container["startupProbe"] != nil ||
		container["livenessProbe"] != nil || !pairedFixturePortMatches(container, planned) {
		return false
	}
	for _, field := range []string{"name", "image", "command", "args", "env", "volumeMounts", "securityContext"} {
		if !reflect.DeepEqual(container[field], planned[field]) {
			return false
		}
	}
	for _, field := range []string{"exec", "httpGet", "tcpSocket", "grpc"} {
		if !reflect.DeepEqual(value(container, "readinessProbe", field), value(planned, "readinessProbe", field)) {
			return false
		}
	}
	return true
}

func (k client) waitForHeldFixtureDeployment(binding pairedRestoreBinding, workload pairedFixtureWorkload, revision pairedRestoreRevision, spec any) error {
	ctx, cancel := context.WithTimeout(k.ctx, 5*time.Minute)
	defer cancel()
	waiter := k
	waiter.ctx = ctx
	err := waiter.waitForHeldFixtureDeploymentReady(binding, workload, revision, spec)
	if err != nil && ctx.Err() == context.DeadlineExceeded && k.heldFixtureLacksSchedulingCapacity(binding, workload, revision, spec) {
		return workload.diagnostic("scheduling-capacity")
	}
	return err
}

func (k client) waitForHeldFixtureDeploymentReady(binding pairedRestoreBinding, workload pairedFixtureWorkload, revision pairedRestoreRevision, spec any) error {
	namespace := pairedRestoreNamespace + binding.Run
	for k.ctx.Err() == nil {
		if !k.matchesPairedRestoreBinding(binding) {
			return workload.diagnostic("ready-hold")
		}
		live, err := k.get(namespace, "deployments.apps", workload.deployment)
		if err != nil || !matchesPairedResource(live, "apps/v1", "Deployment", binding.Run, namespace, workload.deployment) ||
			!revision.matches(live) || !reflect.DeepEqual(live["spec"], spec) || ready(live, "ReplicaFailure") {
			return workload.diagnostic("ready-state")
		}
		if fixtureDeploymentAvailable(live, revision) {
			return nil
		}
		if err := k.pause(); err != nil {
			break
		}
	}
	return workload.diagnostic("readiness")
}

// Report only capacity exhausted on a Pod still owned by this held fixture.
// The scheduler message stays in Kubernetes and out of the workflow receipt.
func (k client) heldFixtureLacksSchedulingCapacity(binding pairedRestoreBinding, workload pairedFixtureWorkload, revision pairedRestoreRevision, spec any) bool {
	ctx, cancel := context.WithTimeout(k.ctx, 5*time.Second)
	defer cancel()
	k.ctx = ctx
	if ctx.Err() != nil || !k.matchesPairedRestoreBinding(binding) {
		return false
	}
	namespace := pairedRestoreNamespace + binding.Run
	live, err := k.get(namespace, "deployments.apps", workload.deployment)
	if err != nil || !matchesPairedResource(live, "apps/v1", "Deployment", binding.Run, namespace, workload.deployment) ||
		!revision.matches(live) || !reflect.DeepEqual(live["spec"], spec) || fixtureDeploymentAvailable(live, revision) {
		return false
	}
	pods, err := k.fixtureWorkloadPods(binding.Run, namespace, workload.component)
	if err != nil || len(pods) != 1 {
		return false
	}
	pod := pods[0]
	name, uid := str(pod, "metadata", "name"), str(pod, "metadata", "uid")
	replicaRef := fixtureController(pod, "ReplicaSet")
	replicaName, replicaUID := str(replicaRef, "name"), str(replicaRef, "uid")
	return matchesPairedResource(pod, "v1", "Pod", binding.Run, namespace, name) &&
		distinctPairedResourceUIDs(binding.NamespaceUID, binding.IdentityService.UID, revision.UID, replicaUID, uid) &&
		strings.HasPrefix(replicaName, workload.deployment+"-") && strings.HasPrefix(name, replicaName+"-") &&
		fixturePodLacksSchedulingCapacity(pod) && k.fixtureReplicaSetMatches(binding, workload, revision, replicaRef)
}

func fixturePodLacksSchedulingCapacity(pod object) bool {
	if str(pod, "status", "phase") != "Pending" || str(pod, "spec", "nodeName") != "" {
		return false
	}
	conditions, _ := value(pod, "status", "conditions").([]any)
	for _, entry := range conditions {
		condition, _ := entry.(object)
		if str(condition, "type") == "PodScheduled" && str(condition, "status") == "False" && str(condition, "reason") == "Unschedulable" {
			message := str(condition, "message")
			return strings.Contains(message, "Insufficient cpu") || strings.Contains(message, "Insufficient memory")
		}
	}
	return false
}

func fixtureDeploymentAvailable(live object, revision pairedRestoreRevision) bool {
	return value(live, "status", "observedGeneration") == float64(revision.Generation) &&
		number(live, "status", "readyReplicas") == 1 && ready(live, "Available")
}
