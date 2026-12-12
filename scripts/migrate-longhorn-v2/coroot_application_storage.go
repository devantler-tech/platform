package main

import (
	"context"
	"errors"
	"reflect"
	"strconv"
)

const (
	corootApplication           = "coroot-coroot"
	corootApplicationNamespace  = "observability"
	corootApplicationVolumeSize = "10Gi"
)

var errCorootApplicationStorage = errors.New("the two serving Coroot application storage sources cannot be verified")

type corootApplicationMember struct {
	Pod, Node, Attachment benchmarkResource
	BootID, ProviderID    string
	Source                providerVolumeClaim
}

type corootApplicationSources struct {
	Controller, Budget, Service benchmarkResource
	Generation                  float64
	Revision                    string
	Members                     [2]corootApplicationMember
}

func validateCorootApplicationProviderClaim(name string, claim, pv object) (providerVolumeClaim, error) {
	if !recoveredNativeObject(claim, "v1", "PersistentVolumeClaim", corootApplicationNamespace) ||
		!recoveredNativeObject(pv, "v1", "PersistentVolume", "") ||
		text(claim, "metadata", "name") != name ||
		text(claim, "spec", "resources", "requests", "storage") != "2Gi" ||
		text(claim, "spec", "storageClassName") != "hcloud" ||
		text(pv, "spec", "persistentVolumeReclaimPolicy") != "Retain" ||
		text(pv, "spec", "csi", "fsType") != "ext4" ||
		text(pv, "spec", "capacity", "storage") != corootApplicationVolumeSize {
		return providerVolumeClaim{}, errCorootApplicationStorage
	}
	selected, err := selectProviderVolumeClaims([]object{pv}, []object{claim})
	if err != nil || len(selected) != 1 {
		return providerVolumeClaim{}, errCorootApplicationStorage
	}
	return selected[0], nil
}

func readCorootApplicationSources(ctx context.Context, c client) (corootApplicationSources, error) {
	var sources corootApplicationSources
	if c.readProviderVolume == nil {
		return sources, errCorootApplicationStorage
	}
	controller, err := c.get(ctx, "statefulset", corootApplicationNamespace, corootApplication, false)
	if err != nil || !corootApplicationControllerHasReadyMembers(controller, 2) {
		return sources, errCorootApplicationStorage
	}
	sources.Controller = benchmarkIdentity(controller)
	sources.Generation = value(controller, "metadata", "generation").(float64)
	sources.Revision = text(controller, "status", "currentRevision")
	budget, err := c.get(ctx, "poddisruptionbudget", corootApplicationNamespace, corootApplication, false)
	if err != nil || !corootApplicationBudgetMatches(budget, controller, 2) ||
		!conditionsTrue(valueObject(budget, "status"), "DisruptionAllowed") {
		return sources, errCorootApplicationStorage
	}
	sources.Budget = benchmarkIdentity(budget)
	service, err := c.get(ctx, "service", corootApplicationNamespace, corootApplication, false)
	if err != nil || !recoveredNativeObject(service, "v1", "Service", corootApplicationNamespace) ||
		text(service, "metadata", "name") != corootApplication ||
		!reflect.DeepEqual(value(service, "spec", "selector"), value(controller, "spec", "selector", "matchLabels")) {
		return sources, errCorootApplicationStorage
	}
	sources.Service = benchmarkIdentity(service)
	for ordinal := range sources.Members {
		member, err := readCorootApplicationMember(ctx, c, sources, ordinal)
		if err != nil {
			return sources, err
		}
		sources.Members[ordinal] = member
	}
	first, second := sources.Members[0], sources.Members[1]
	if first.Node.UID == second.Node.UID || first.Source.Handle == second.Source.Handle ||
		first.Source.PVUID == second.Source.PVUID || !verifyCorootApplicationEndpoints(ctx, c, sources.Service, first.Pod, second.Pod) {
		return sources, errCorootApplicationStorage
	}
	return sources, nil
}

func readCorootApplicationMember(ctx context.Context, c client, sources corootApplicationSources, ordinal int) (corootApplicationMember, error) {
	var zero corootApplicationMember
	name := corootApplication + "-" + strconv.Itoa(ordinal)
	claimName := "data-" + name
	pod, podErr := c.get(ctx, "pod", corootApplicationNamespace, name, false)
	claim, claimErr := c.get(ctx, "persistentvolumeclaim", corootApplicationNamespace, claimName, false)
	if podErr != nil || claimErr != nil || !corootApplicationMountedPod(pod, sources, name, claimName) {
		return zero, errCorootApplicationStorage
	}
	pv, err := c.get(ctx, "persistentvolume", "", text(claim, "spec", "volumeName"), false)
	if err != nil {
		return zero, errCorootApplicationStorage
	}
	source, err := validateCorootApplicationProviderClaim(claimName, claim, pv)
	if err != nil {
		return zero, err
	}
	return readCorootApplicationProviderMember(ctx, c, pod, source)
}

func corootApplicationControllerHasReadyMembers(controller object, count float64) bool {
	generation, known := value(controller, "metadata", "generation").(float64)
	refs, _ := value(controller, "metadata", "ownerReferences").([]any)
	if !recoveredNativeObject(controller, "apps/v1", "StatefulSet", corootApplicationNamespace) ||
		text(controller, "metadata", "name") != corootApplication || !known || generation < 1 ||
		value(controller, "status", "observedGeneration") != generation ||
		value(controller, "spec", "replicas") != float64(2) || value(controller, "status", "readyReplicas") != count ||
		text(controller, "status", "currentRevision") == "" ||
		text(controller, "status", "currentRevision") != text(controller, "status", "updateRevision") ||
		text(controller, "spec", "podManagementPolicy") != "OrderedReady" ||
		text(controller, "spec", "persistentVolumeClaimRetentionPolicy", "whenDeleted") != "Retain" ||
		text(controller, "spec", "persistentVolumeClaimRetentionPolicy", "whenScaled") != "Retain" || len(refs) != 1 {
		return false
	}
	ref, _ := refs[0].(object)
	return text(ref, "kind") == "Coroot" && text(ref, "name") == "coroot" &&
		isolationUID.MatchString(text(ref, "uid")) && value(ref, "controller") == true
}

func corootApplicationBudgetMatches(budget, controller object, readyCount float64) bool {
	generation, known := value(budget, "metadata", "generation").(float64)
	return recoveredNativeObject(budget, "policy/v1", "PodDisruptionBudget", corootApplicationNamespace) &&
		text(budget, "metadata", "name") == corootApplication && known && generation > 0 &&
		reflect.DeepEqual(value(budget, "spec", "selector"), value(controller, "spec", "selector")) &&
		value(budget, "status", "observedGeneration") == generation && value(budget, "status", "expectedPods") == float64(2) &&
		value(budget, "status", "currentHealthy") == readyCount && value(budget, "status", "desiredHealthy") == float64(1) &&
		value(budget, "status", "disruptionsAllowed") == readyCount-1 &&
		absentOrEmptyMap(value(budget, "status", "disruptedPods"))
}

func corootApplicationMountedPod(pod object, sources corootApplicationSources, name, claim string) bool {
	return providerStatsWorker.MatchString(text(pod, "spec", "nodeName")) &&
		corootApplicationClaimMountedPod(pod, sources, name, claim)
}

func corootApplicationClaimMountedPod(pod object, sources corootApplicationSources, name, claim string) bool {
	refs, _ := value(pod, "metadata", "ownerReferences").([]any)
	if !recoveredNativeObject(pod, "v1", "Pod", corootApplicationNamespace) || text(pod, "metadata", "name") != name ||
		text(pod, "status", "phase") != "Running" || !ready(valueObject(pod, "status")) ||
		text(pod, "metadata", "labels", "controller-revision-hash") != sources.Revision || len(refs) != 1 ||
		!kubeNamespace.MatchString(text(pod, "spec", "nodeName")) {
		return false
	}
	ref, _ := refs[0].(object)
	if text(ref, "kind") != "StatefulSet" || text(ref, "name") != sources.Controller.Name ||
		text(ref, "uid") != sources.Controller.UID || value(ref, "controller") != true {
		return false
	}
	volumes, _ := value(pod, "spec", "volumes").([]any)
	claims := 0
	for _, raw := range volumes {
		volume, _ := raw.(object)
		if value(volume, "persistentVolumeClaim") == nil {
			continue
		}
		if text(volume, "name") != "data" || text(volume, "persistentVolumeClaim", "claimName") != claim ||
			value(volume, "persistentVolumeClaim", "readOnly") == true {
			return false
		}
		claims++
	}
	containers, _ := value(pod, "spec", "containers").([]any)
	if claims != 1 || len(containers) != 1 {
		return false
	}
	container, _ := containers[0].(object)
	if text(container, "name") != "coroot" {
		return false
	}
	mounts, _ := value(container, "volumeMounts").([]any)
	for _, raw := range mounts {
		mount, _ := raw.(object)
		if text(mount, "name") == "data" {
			return text(mount, "mountPath") == "/data" && value(mount, "readOnly") != true &&
				text(mount, "subPath") == "" && text(mount, "subPathExpr") == ""
		}
	}
	return false
}

func readCorootApplicationProviderMember(ctx context.Context, c client, pod object, source providerVolumeClaim) (corootApplicationMember, error) {
	nodeName := text(pod, "spec", "nodeName")
	epoch, err := readProviderStatsEpoch(ctx, c, nodeName)
	if err != nil {
		return corootApplicationMember{}, errors.New("the Coroot application worker hardware identity is unverified")
	}
	attachments, err := c.list(ctx, "volumeattachments.storage.k8s.io", "")
	if err != nil {
		return corootApplicationMember{}, errors.New("the CSI attachment inventory for Coroot is incomplete")
	}
	var attached benchmarkResource
	for _, attachment := range attachments {
		if text(attachment, "spec", "source", "persistentVolumeName") != source.PV {
			continue
		}
		if attached.UID != "" || !recoveredNativeObject(attachment, "storage.k8s.io/v1", "VolumeAttachment", "") ||
			text(attachment, "spec", "attacher") != hetznerCSIDriver ||
			text(attachment, "spec", "nodeName") != nodeName || value(attachment, "status", "attached") != true {
			return corootApplicationMember{}, errors.New("the Coroot source CSI attachment does not belong to its serving member")
		}
		attached = benchmarkIdentity(attachment)
	}
	if attached.UID == "" {
		return corootApplicationMember{}, errors.New("the Coroot source has no CSI attachment")
	}
	volume, err := c.readProviderVolume(ctx, source.Handle)
	if err != nil || !corootApplicationProviderAttached(volume, source, epoch.ProviderID) {
		return corootApplicationMember{}, errors.New("the Coroot source is not bound to the serving worker in the native provider inventory")
	}
	return corootApplicationMember{
		Pod: benchmarkIdentity(pod), Node: benchmarkResource{Name: nodeName, UID: epoch.UID},
		Attachment: attached, BootID: epoch.BootID, ProviderID: epoch.ProviderID, Source: source,
	}, nil
}

func corootApplicationProviderAttached(volume object, source providerVolumeClaim, providerID string) bool {
	assignee, known := value(volume, "assignee", "id").(float64)
	return known && assignee >= 1 && assignee < 1<<53 && assignee == float64(int64(assignee)) &&
		text(volume, "assignee", "type") == "server" && providerID == "hcloud://"+strconv.FormatInt(int64(assignee), 10) &&
		(volume["server"] == nil || volume["server"] == assignee) &&
		providerCNPGBackendMatches(corootApplicationProviderDisk(source), volume)
}

func corootApplicationProviderDisk(source providerVolumeClaim) providerCNPGOriginal {
	return providerCNPGOriginal{
		Claim: benchmarkResource{Name: source.Claim, Namespace: source.Namespace, UID: source.ClaimUID},
		PV:    benchmarkResource{Name: source.PV, UID: source.PVUID}, Handle: source.Handle,
	}
}

func verifyCorootApplicationEndpoints(ctx context.Context, c client, service benchmarkResource, pods ...benchmarkResource) bool {
	return readCorootApplicationEndpoints(ctx, c, service, benchmarkResource{}, pods...)
}

func verifyCorootApplicationPeerEndpoint(ctx context.Context, c client, service, peer, draining benchmarkResource) bool {
	if !stageResourceMatches(draining, draining.Name, corootApplicationNamespace) || draining.Name == peer.Name || draining.UID == peer.UID {
		return false
	}
	return readCorootApplicationEndpoints(ctx, c, service, draining, peer)
}

func readCorootApplicationEndpoints(ctx context.Context, c client, service, draining benchmarkResource, pods ...benchmarkResource) bool {
	if !stageResourceMatches(service, corootApplication, corootApplicationNamespace) || len(pods) < 1 || len(pods) > 2 {
		return false
	}
	slices, err := c.list(ctx, "endpointslices.discovery.k8s.io", corootApplicationNamespace)
	if err != nil {
		return false
	}
	expected := make(map[string]string, len(pods))
	observed := make(map[string]bool, len(pods))
	for _, pod := range pods {
		if !stageResourceMatches(pod, pod.Name, corootApplicationNamespace) || expected[pod.Name] != "" {
			return false
		}
		expected[pod.Name] = pod.UID
	}
	for _, endpointSlice := range slices {
		if text(endpointSlice, "metadata", "labels", "kubernetes.io/service-name") != corootApplication {
			continue
		}
		refs, _ := value(endpointSlice, "metadata", "ownerReferences").([]any)
		if !recoveredNativeObject(endpointSlice, "discovery.k8s.io/v1", "EndpointSlice", corootApplicationNamespace) || len(refs) != 1 {
			return false
		}
		ref, _ := refs[0].(object)
		if text(ref, "apiVersion") != "v1" || text(ref, "kind") != "Service" || text(ref, "name") != corootApplication ||
			text(ref, "uid") != service.UID || value(ref, "controller") != true {
			return false
		}
		endpoints, _ := value(endpointSlice, "endpoints").([]any)
		for _, raw := range endpoints {
			endpoint, _ := raw.(object)
			name := text(endpoint, "targetRef", "name")
			uid := text(endpoint, "targetRef", "uid")
			if text(endpoint, "targetRef", "kind") != "Pod" || text(endpoint, "targetRef", "namespace") != corootApplicationNamespace {
				return false
			}
			if draining.Name != "" && name == draining.Name && uid == draining.UID &&
				value(endpoint, "conditions", "ready") == false && value(endpoint, "conditions", "terminating") == true {
				continue
			}
			if expected[name] == "" || uid != expected[name] || value(endpoint, "conditions", "ready") != true ||
				value(endpoint, "conditions", "serving") != true ||
				value(endpoint, "conditions", "terminating") != false {
				return false
			}
			observed[name] = true
		}
	}
	return len(observed) == len(expected)
}
