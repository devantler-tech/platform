package main

import (
	"context"
	"errors"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

const businessSiteWorkload = "business-site"

var (
	deploymentResource = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	endpointResource   = schema.GroupVersionResource{Group: "discovery.k8s.io", Version: "v1", Resource: "endpointslices"}
)

// Verify the approved digest before projecting any calendar credential. Pod
// admission still verifies the Business Site release signature on the probe.
func verifyStalwartServingImage(ctx context.Context, kube dynamic.Interface, image string) error {
	object, err := kube.Resource(deploymentResource).Namespace(namespace).Get(ctx, businessSiteWorkload, metav1.GetOptions{})
	var deployment appsv1.Deployment
	if err != nil || runtime.DefaultUnstructuredConverter.FromUnstructured(object.Object, &deployment) != nil {
		return errors.New("the Stalwart check could not verify the serving Business Site deployment")
	}
	replicas, err := approvedDeploymentReplicas(deployment, image)
	if err != nil {
		return err
	}
	endpoints, err := kube.Resource(endpointResource).Namespace(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: discoveryv1.LabelServiceName + "=" + businessSiteWorkload,
	})
	var endpointList discoveryv1.EndpointSliceList
	if err != nil || runtime.DefaultUnstructuredConverter.FromUnstructured(endpoints.UnstructuredContent(), &endpointList) != nil {
		return errors.New("the Stalwart check could not verify the Business Site endpoints")
	}
	pods, err := activeEndpointPods(endpointList, replicas)
	if err != nil {
		return err
	}
	for name, uid := range pods {
		object, err := kube.Resource(podResource).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
		var pod corev1.Pod
		if err != nil || runtime.DefaultUnstructuredConverter.FromUnstructured(object.Object, &pod) != nil ||
			!podUsesApprovedImage(pod, uid, image) {
			return errors.New("the Stalwart check found a serving pod outside the approved release")
		}
	}
	return nil
}

func approvedDeploymentReplicas(deployment appsv1.Deployment, image string) (int, error) {
	if deployment.DeletionTimestamp != nil || deployment.Spec.Replicas == nil || *deployment.Spec.Replicas < 1 ||
		deployment.Status.ObservedGeneration != deployment.Generation {
		return 0, errors.New("the Stalwart check requires a settled Business Site deployment")
	}
	want := *deployment.Spec.Replicas
	counts := []int32{deployment.Status.Replicas, deployment.Status.UpdatedReplicas, deployment.Status.AvailableReplicas}
	if slices.ContainsFunc(counts, func(count int32) bool { return count != want }) {
		return 0, errors.New("the Stalwart check requires all Business Site replicas to complete the rollout")
	}
	if !slices.ContainsFunc(deployment.Spec.Template.Spec.Containers, func(container corev1.Container) bool {
		return container.Name == businessSiteWorkload && container.Image == image
	}) {
		return 0, errors.New("the approved Stalwart check digest does not match the deployed Business Site release")
	}
	return int(want), nil
}

func activeEndpointPods(endpointList discoveryv1.EndpointSliceList, replicas int) (map[string]types.UID, error) {
	pods := make(map[string]types.UID, replicas)
	for _, slice := range endpointList.Items {
		for _, endpoint := range slice.Endpoints {
			ref := endpoint.TargetRef
			if !servingEndpoint(endpoint) || (pods[ref.Name] != "" && pods[ref.Name] != ref.UID) {
				return nil, errors.New("the Stalwart check could not bind every Business Site endpoint to a ready pod")
			}
			pods[ref.Name] = ref.UID
		}
	}
	if len(pods) != replicas {
		return nil, errors.New("the Business Site service does not have the expected serving replica count")
	}
	return pods, nil
}

func servingEndpoint(endpoint discoveryv1.Endpoint) bool {
	ref, conditions := endpoint.TargetRef, endpoint.Conditions
	return ref != nil && ref.Kind == "Pod" && ref.Namespace == namespace && ref.Name != "" && ref.UID != "" &&
		conditions.Ready != nil && *conditions.Ready && (conditions.Terminating == nil || !*conditions.Terminating)
}

func podUsesApprovedImage(pod corev1.Pod, uid types.UID, image string) bool {
	if pod.DeletionTimestamp != nil || pod.UID != uid || pod.Status.Phase != corev1.PodRunning {
		return false
	}
	return slices.ContainsFunc(pod.Status.ContainerStatuses, func(container corev1.ContainerStatus) bool {
		return container.Name == businessSiteWorkload && container.Ready && container.State.Running != nil &&
			strings.TrimPrefix(container.ImageID, "docker-pullable://") == image
	})
}
