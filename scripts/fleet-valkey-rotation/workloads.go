package main

import (
	"context"
	"errors"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

const (
	fleetNamespace      = "fleetdm"
	fleetDeployment     = "fleet"
	cacheService        = "fleetdm-valkey"
	cachePortName       = "tcp"
	credentialInit      = "fleet-cache-credential-init"
	generationReceipt   = "fleet-valkey-generation="
	authenticationError = "AUTH failed: WRONGPASS "
)

type kubernetesWorkloads struct {
	client dynamic.Interface
}

var (
	deployments = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	replicaSets = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}
	pods        = schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	services    = schema.GroupVersionResource{Version: "v1", Resource: "services"}
	endpoints   = schema.GroupVersionResource{Group: "discovery.k8s.io", Version: "v1", Resource: "endpointslices"}
)

func (w kubernetesWorkloads) get(ctx context.Context, resource schema.GroupVersionResource, name string, into any) error {
	object, err := w.client.Resource(resource).Namespace(fleetNamespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	return runtime.DefaultUnstructuredConverter.FromUnstructured(object.Object, into)
}

func (w kubernetesWorkloads) list(ctx context.Context, resource schema.GroupVersionResource, selector string, into any) error {
	list, err := w.client.Resource(resource).Namespace(fleetNamespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return err
	}
	return runtime.DefaultUnstructuredConverter.FromUnstructured(list.UnstructuredContent(), into)
}

func (w kubernetesWorkloads) fleetReady(ctx context.Context, generation string) (bool, error) {
	return w.fleetReadyWithReceipt(ctx, generation, credentialInit, generationReceipt)
}

func (w kubernetesWorkloads) fleetReadyWithReceipt(ctx context.Context, generation, initContainer, receiptPrefix string) (bool, error) {
	var deployment appsv1.Deployment
	if err := w.get(ctx, deployments, fleetDeployment, &deployment); err != nil {
		return false, errors.New("could not read serving Fleet Deployment")
	}
	count := deployment.Spec.Replicas
	status := deployment.Status
	if deployment.DeletionTimestamp != nil || count == nil || *count <= 0 || status.ObservedGeneration != deployment.Generation || status.Replicas != *count || status.UpdatedReplicas != *count || status.AvailableReplicas != *count || status.ReadyReplicas != *count {
		return false, nil
	}
	selector, err := metav1.LabelSelectorAsSelector(deployment.Spec.Selector)
	if err != nil || selector.Empty() || selector.String() == "" {
		return false, errors.New("serving Fleet Deployment does not have a usable pod selector")
	}
	var sets appsv1.ReplicaSetList
	if err := w.list(ctx, replicaSets, selector.String(), &sets); err != nil {
		return false, errors.New("could not read serving Fleet ReplicaSets")
	}
	owned := make(map[types.UID]bool, len(sets.Items))
	for i := range sets.Items {
		set := &sets.Items[i]
		owner := metav1.GetControllerOf(set)
		if owner != nil && owner.Kind == "Deployment" && owner.UID == deployment.UID {
			owned[set.UID] = true
		}
	}
	var fleetPods corev1.PodList
	if err := w.list(ctx, pods, selector.String(), &fleetPods); err != nil {
		return false, errors.New("could not read serving Fleet pods")
	}
	if len(fleetPods.Items) != int(*count) {
		return false, nil
	}
	for i := range fleetPods.Items {
		pod := &fleetPods.Items[i]
		owner := metav1.GetControllerOf(pod)
		if owner == nil || owner.Kind != "ReplicaSet" || !owned[owner.UID] || !runnableFleetPod(pod, generation, initContainer, receiptPrefix) {
			return false, nil
		}
	}
	return true, nil
}

func runnableFleetPod(pod *corev1.Pod, generation, initContainer, receiptPrefix string) bool {
	if pod.DeletionTimestamp != nil || pod.Status.Phase != corev1.PodRunning {
		return false
	}
	ready := false
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady {
			ready = condition.Status == corev1.ConditionTrue
			break
		}
	}
	if !ready {
		return false
	}
	for _, container := range pod.Status.InitContainerStatuses {
		if container.Name == initContainer {
			finished := container.State.Terminated
			return finished != nil && finished.ExitCode == 0 && strings.TrimSuffix(finished.Message, "\n") == receiptPrefix+generation
		}
	}
	return false
}

func (w kubernetesWorkloads) cacheAuth(ctx context.Context, active, overlap string) (bool, bool, error) {
	var service corev1.Service
	if err := w.get(ctx, services, cacheService, &service); err != nil || service.DeletionTimestamp != nil || len(service.Spec.Selector) == 0 {
		return false, false, errors.New("could not verify the serving Valkey Service")
	}
	selector := labels.Set{discoveryv1.LabelServiceName: cacheService}.AsSelector().String()
	var result discoveryv1.EndpointSliceList
	if err := w.list(ctx, endpoints, selector, &result); err != nil {
		return false, false, errors.New("could not read serving Valkey endpoints")
	}
	targets, err := currentCacheEndpoints(result.Items, service.UID)
	if err != nil {
		return false, false, err
	}
	activeAccepted, err := cacheAccepts(ctx, targets, active)
	if err != nil || !activeAccepted || overlap == "" {
		return activeAccepted, false, err
	}
	overlapAccepted, err := cacheAccepts(ctx, targets, overlap)
	return activeAccepted, overlapAccepted, err
}

func cacheAccepts(ctx context.Context, targets []string, password string) (bool, error) {
	var accepted, rejected bool
	for _, target := range targets {
		ok, err := probeCacheEndpoint(ctx, target, password)
		if err != nil {
			return false, err
		}
		if ok {
			accepted = true
		} else {
			rejected = true
		}
	}
	if accepted && rejected {
		return false, errors.New("serving Valkey endpoints disagree on the cache credential")
	}
	return accepted, nil
}

func currentCacheEndpoints(slices []discoveryv1.EndpointSlice, serviceUID types.UID) ([]string, error) {
	endpoints, err := readyDatastoreEndpoints(slices, serviceUID, cachePortName)
	if err != nil {
		return nil, err
	}
	targets := make([]string, 0, len(endpoints))
	for _, endpoint := range endpoints {
		targets = append(targets, net.JoinHostPort(endpoint.address, strconv.Itoa(int(endpoint.port))))
	}
	return targets, nil
}

type datastoreEndpoint struct {
	address string
	port    int32
	pod     corev1.ObjectReference
}

func readyDatastoreEndpoints(slices []discoveryv1.EndpointSlice, serviceUID types.UID, portName string) ([]datastoreEndpoint, error) {
	var targets []datastoreEndpoint
	for _, slice := range slices {
		owner := metav1.GetControllerOf(&slice)
		if owner == nil || owner.Kind != "Service" || owner.UID != serviceUID || slice.Labels[discoveryv1.LabelManagedBy] != "endpointslice-controller.k8s.io" {
			return nil, errors.New("unconfirmed Fleet datastore endpoint slice ownership")
		}
		if len(slice.Endpoints) == 0 {
			continue
		}
		port := int32(0)
		for _, candidate := range slice.Ports {
			if candidate.Name != nil && *candidate.Name == portName && candidate.Protocol != nil && *candidate.Protocol == corev1.ProtocolTCP && candidate.Port != nil {
				port = *candidate.Port
				break
			}
		}
		if port <= 0 || port > 65535 {
			return nil, errors.New("serving Fleet datastore does not have a usable port")
		}
		for _, endpoint := range slice.Endpoints {
			conditions := endpoint.Conditions
			if conditions.Ready == nil || !*conditions.Ready || (conditions.Terminating != nil && *conditions.Terminating) || len(endpoint.Addresses) == 0 {
				return nil, errors.New("serving Fleet datastore endpoints have not converged")
			}
			if endpoint.TargetRef == nil || endpoint.TargetRef.Kind != "Pod" || endpoint.TargetRef.Namespace != fleetNamespace {
				return nil, errors.New("cannot confirm the Fleet datastore pod for an endpoint")
			}
			for _, address := range endpoint.Addresses {
				if net.ParseIP(address) == nil {
					return nil, errors.New("missing pod IP for a Fleet datastore endpoint")
				}
				targets = append(targets, datastoreEndpoint{address: address, port: port, pod: *endpoint.TargetRef})
			}
		}
	}
	if len(targets) == 0 {
		return nil, errors.New("no ready Fleet datastore endpoints")
	}
	return targets, nil
}

func probeCacheEndpoint(ctx context.Context, target, password string) (bool, error) {
	host, port, err := net.SplitHostPort(target)
	if err != nil {
		return false, errors.New("invalid Valkey endpoint address")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, "valkey-cli", "--raw", "-e", "-h", host, "-p", port, "PING")
	command.Env = []string{"VALKEYCLI_AUTH=" + password}
	output, err := command.CombinedOutput()
	if err == nil && strings.TrimSpace(string(output)) == "PONG" {
		return true, nil
	}
	if ctx.Err() == nil && strings.HasPrefix(string(output), authenticationError) {
		return false, nil
	}
	return false, errors.New("could not establish a definitive Valkey authentication result")
}
