package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"
)

const (
	rustFSObserveOperation = "observe-rustfs-v2"
	rustFSNamespace        = "ate-system"
	rustFSRelease          = "substrate"
	rustFSWorkload         = "rustfs"
	rustFSClaim            = "rustfs-data"
	rustFSTarget           = "rustfs-data-v2"
	rustFSSize             = "10Gi"
	rustFSBytes            = "10737418240"
	rustFSImageRepository  = "rustfs/rustfs"
	rustFSImageDigest      = "sha256:9ca9559533b537d10482fe923288b676ad08f92a7069d9a17327fbae3cab688b"
	rustFSImage            = rustFSImageRepository + ":1.0.3@" + rustFSImageDigest
	rustFSImageID          = "docker.io/" + rustFSImageRepository + "@" + rustFSImageDigest
)

var errRustFSSource = errors.New("the running RustFS source and retained volume are unverified")

type rustFSObjects struct {
	release, deployment, replicaSet, claim, pv, volume object
	pods, attachments, endpointSlices                  []object
}

type rustFSSource struct {
	Release, Deployment, ReplicaSet, Pod, Claim, PV, Volume, Attachment, Endpoint benchmarkResource
	Node, Container, StartedAt, EndpointAddress                                   string
	Generation, Restarts                                                          uint64
}

func authorizeRustFSObservation(getenv func(string) string) error {
	if getenv("LONGHORN_V2_OPERATION") != rustFSObserveOperation ||
		getenv("LONGHORN_V2_NODE") != "" || getenv("LONGHORN_V2_DATABASE") != "" {
		return errRustFSSource
	}
	return authorizeWorkflow(getenv, rustFSObserveOperation)
}

func observeRustFS(ctx context.Context, c client, source string) (rustFSSource, string, error) {
	var zero rustFSSource
	if c.context != "admin@prod" {
		return zero, "", errRustFSSource
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return zero, "", err
	}
	before, err := readRustFSSource(ctx, c)
	if err != nil {
		return zero, "", err
	}
	after, err := readRustFSSource(ctx, c)
	if err != nil || after != before || sourceCurrent(ctx, c.run, source) != nil || ctx.Err() != nil {
		return zero, "", errRustFSSource
	}
	data, err := json.Marshal(before)
	if err != nil {
		return zero, "", err
	}
	return before, fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

func readRustFSSource(ctx context.Context, c client) (rustFSSource, error) {
	return readRustFSSourceWithRelease(ctx, c, rustFSReleaseReady)
}

func readRustFSSourceWithRelease(ctx context.Context, c client, releaseOK func(object) bool) (rustFSSource, error) {
	return readRustFSSourceWithRoute(ctx, c, releaseOK, true)
}

func readRustFSSourceWithRoute(ctx context.Context, c client, releaseOK func(object) bool, exposed bool) (rustFSSource, error) {
	return readRustFSSourceWithDeployment(ctx, c, releaseOK, rustFSDeploymentReady, exposed, benchmarkResource{})
}

func readRustFSSourceWithDeployment(ctx context.Context, c client, releaseOK, deploymentOK func(object) bool, exposed bool,
	ownedReadOnlyMarker benchmarkResource) (rustFSSource, error) {
	var o rustFSObjects
	var zero rustFSSource
	for _, read := range []struct {
		kind, name string
		dst        *object
	}{
		{kind: "helmrelease", name: rustFSRelease, dst: &o.release},
		{kind: "deployment", name: rustFSWorkload, dst: &o.deployment},
		{kind: "persistentvolumeclaim", name: rustFSClaim, dst: &o.claim},
	} {
		resource, err := c.get(ctx, read.kind, rustFSNamespace, read.name, false)
		if err != nil {
			return zero, err
		}
		*read.dst = resource
	}
	pv := text(o.claim, "spec", "volumeName")
	if !strings.HasPrefix(pv, "pvc-") || !isolationUID.MatchString(strings.TrimPrefix(pv, "pvc-")) {
		return zero, errRustFSSource
	}
	var err error
	if o.pv, err = c.get(ctx, "persistentvolume", "", pv, false); err != nil {
		return zero, err
	}
	if o.volume, err = c.get(ctx, "volumes.longhorn.io", "longhorn-system", pv, false); err != nil {
		return zero, err
	}
	if o.pods, err = c.list(ctx, "pods", rustFSNamespace); err != nil {
		return zero, err
	}
	if ownedReadOnlyMarker != (benchmarkResource{}) {
		o.pods = slices.DeleteFunc(o.pods, func(pod object) bool {
			return benchmarkIdentity(pod) == ownedReadOnlyMarker
		})
	}
	pod, err := rustFSServingPod(o.pods)
	if err != nil {
		return zero, err
	}
	owners, _ := value(pod, "metadata", "ownerReferences").([]any)
	if len(owners) != 1 || replicaSetOwner(pod) == "" {
		return zero, errRustFSSource
	}
	owner, _ := owners[0].(object)
	replicaSet := text(owner, "name")
	if !kubeName.MatchString(replicaSet) {
		return zero, errRustFSSource
	}
	if o.replicaSet, err = c.get(ctx, "replicaset", rustFSNamespace, replicaSet, false); err != nil {
		return zero, err
	}
	if o.attachments, err = c.list(ctx, "volumeattachments.storage.k8s.io", ""); err != nil {
		return zero, err
	}
	if exposed {
		if o.endpointSlices, err = c.list(ctx, "endpointslices.discovery.k8s.io", rustFSNamespace); err != nil {
			return zero, err
		}
	}
	return rustFSSourceIdentityWithDeployment(o, releaseOK, deploymentOK, exposed)
}

func rustFSSourceIdentity(o rustFSObjects) (rustFSSource, error) {
	return rustFSSourceIdentityWithRelease(o, rustFSReleaseReady)
}

func rustFSSourceIdentityWithRelease(o rustFSObjects, releaseOK func(object) bool) (rustFSSource, error) {
	return rustFSSourceIdentityWithRoute(o, releaseOK, true)
}

func rustFSSourceIdentityWithRoute(o rustFSObjects, releaseOK func(object) bool, exposed bool) (rustFSSource, error) {
	return rustFSSourceIdentityWithDeployment(o, releaseOK, rustFSDeploymentReady, exposed)
}

func rustFSSourceIdentityWithDeployment(o rustFSObjects, releaseOK, deploymentOK func(object) bool, exposed bool) (rustFSSource, error) {
	var zero rustFSSource
	if !releaseOK(o.release) || !deploymentOK(o.deployment) ||
		!recoveredNativeObject(o.replicaSet, "apps/v1", "ReplicaSet", rustFSNamespace) ||
		!cnpgOperatorOwner(o.replicaSet, "Deployment", o.deployment) {
		return zero, errRustFSSource
	}
	pod, err := rustFSServingPod(o.pods)
	if err != nil || !cnpgOperatorOwner(pod, "ReplicaSet", o.replicaSet) {
		return zero, errRustFSSource
	}
	node := text(pod, "spec", "nodeName")
	attachment, err := rustFSBoundStorage(o, node)
	if err != nil {
		return zero, err
	}
	process, err := rustFSRunningProcess(pod)
	generation, known := nativeObservationUint(value(o.deployment, "metadata", "generation"))
	if err != nil || !known || generation == 0 {
		return zero, errRustFSSource
	}
	source := rustFSSource{
		Release: benchmarkIdentity(o.release), Deployment: benchmarkIdentity(o.deployment),
		ReplicaSet: benchmarkIdentity(o.replicaSet), Pod: benchmarkIdentity(pod),
		Claim: benchmarkIdentity(o.claim), PV: benchmarkIdentity(o.pv), Volume: benchmarkIdentity(o.volume),
		Attachment: benchmarkIdentity(attachment),
		Node:       node, Container: process.Container, StartedAt: process.StartedAt,
		Generation: generation, Restarts: process.Restarts,
	}
	if exposed {
		endpoint, endpointAddress, err := rustFSAPIEndpoint(o.endpointSlices, pod)
		if err != nil {
			return zero, err
		}
		source.Endpoint, source.EndpointAddress = benchmarkIdentity(endpoint), endpointAddress.String()
	}
	return source, nil
}

type rustFSProcess struct {
	Container string
	StartedAt string
	Started   time.Time
	Restarts  uint64
}

func rustFSUsesPinnedImage(imageID string) bool {
	return imageID == rustFSImageID || imageID == "docker.io/"+rustFSImage
}

func rustFSRunningProcess(pod object) (rustFSProcess, error) {
	statuses, _ := value(pod, "status", "containerStatuses").([]any)
	if len(statuses) != 1 {
		return rustFSProcess{}, errRustFSSource
	}
	status, _ := statuses[0].(object)
	container := text(status, "containerID")
	startedAt := text(status, "state", "running", "startedAt")
	started, err := time.Parse(time.RFC3339Nano, startedAt)
	restarts, observed := nativeObservationUint(value(status, "restartCount"))
	if text(status, "name") != rustFSWorkload || value(status, "ready") != true ||
		!rustFSUsesPinnedImage(text(status, "imageID")) || !postgresContainerID.MatchString(container) || err != nil || !observed {
		return rustFSProcess{}, errRustFSSource
	}
	return rustFSProcess{Container: container, StartedAt: startedAt, Started: started, Restarts: restarts}, nil
}

func rustFSReleaseReady(o object) bool {
	return recoveredNativeObject(o, "helm.toolkit.fluxcd.io/v2", "HelmRelease", rustFSNamespace) &&
		text(o, "metadata", "name") == rustFSRelease &&
		text(o, "spec", "chartRef", "kind") == "OCIRepository" &&
		text(o, "spec", "chartRef", "name") == rustFSRelease &&
		value(o, "spec", "suspend") != true &&
		text(o, "metadata", "annotations", "kustomize.toolkit.fluxcd.io/reconcile") == "" &&
		value(o, "metadata", "generation") == value(o, "status", "observedGeneration") &&
		conditionsTrue(valueObject(o, "status"), "Ready")
}

func rustFSDeploymentReady(o object) bool {
	return rustFSDeploymentReadyFor(o, rustFSClaim)
}

func rustFSDeploymentReadyFor(o object, claim string) bool {
	return recoveredNativeObject(o, "apps/v1", "Deployment", rustFSNamespace) &&
		text(o, "metadata", "name") == rustFSWorkload &&
		text(o, "metadata", "annotations", "meta.helm.sh/release-name") == rustFSRelease &&
		text(o, "metadata", "annotations", "meta.helm.sh/release-namespace") == rustFSNamespace &&
		value(o, "metadata", "generation") == value(o, "status", "observedGeneration") &&
		value(o, "spec", "replicas") == float64(1) && value(o, "status", "replicas") == float64(1) &&
		value(o, "status", "readyReplicas") == float64(1) && value(o, "status", "updatedReplicas") == float64(1) &&
		value(o, "status", "availableReplicas") == float64(1) && rustFSDataMountFor(valueObject(o, "spec", "template", "spec"), claim)
}

func rustFSServingPod(pods []object) (object, error) {
	return rustFSServingPodFor(pods, rustFSClaim)
}

func rustFSServingPodFor(pods []object, claim string) (object, error) {
	var found object
	for _, pod := range pods {
		spec := valueObject(pod, "spec")
		if !podReferencesClaim(pod, claim) {
			continue
		}
		node := text(pod, "spec", "nodeName")
		if found != nil || !recoveredNativeObject(pod, "v1", "Pod", rustFSNamespace) ||
			text(pod, "status", "phase") != "Running" || !kubeNamespace.MatchString(node) ||
			!conditionsTrue(valueObject(pod, "status"), "Ready") || !rustFSDataMountFor(spec, claim) {
			return nil, errRustFSSource
		}
		found = pod
	}
	if found == nil {
		return nil, errRustFSSource
	}
	return found, nil
}

func rustFSDataMount(spec object) bool {
	return rustFSDataMountFor(spec, rustFSClaim)
}

func rustFSDataMountFor(spec object, expectedClaim string) bool {
	if value(spec, "securityContext", "runAsUser") != float64(10001) ||
		value(spec, "securityContext", "runAsGroup") != float64(10001) ||
		value(spec, "securityContext", "fsGroup") != float64(10001) {
		return false
	}
	containers, _ := value(spec, "containers").([]any)
	volumes, _ := value(spec, "volumes").([]any)
	if len(containers) != 1 || len(volumes) < 1 {
		return false
	}
	container, _ := containers[0].(object)
	if text(container, "name") != rustFSWorkload || text(container, "image") != rustFSImage ||
		value(container, "securityContext", "runAsUser") != nil ||
		value(container, "securityContext", "runAsGroup") != nil {
		return false
	}
	count := 0
	for _, raw := range volumes {
		volume, _ := raw.(object)
		claim := text(volume, "persistentVolumeClaim", "claimName")
		if claim == "" {
			continue
		}
		if claim != expectedClaim || text(volume, "name") != "data" || value(volume, "persistentVolumeClaim", "readOnly") == true {
			return false
		}
		count++
	}
	mounts, _ := value(container, "volumeMounts").([]any)
	if count != 1 || len(mounts) < 1 {
		return false
	}
	count = 0
	for _, raw := range mounts {
		mount, _ := raw.(object)
		name, path := text(mount, "name"), text(mount, "mountPath")
		if name != "data" && path != "/data" && !strings.HasPrefix(path, "/data/") {
			continue
		}
		if name != "data" || path != "/data" || value(mount, "readOnly") == true ||
			text(mount, "subPath") != "" || text(mount, "subPathExpr") != "" {
			return false
		}
		count++
	}
	return count == 1
}

func rustFSRetainedOriginalClaim(claim object, pv string) bool {
	return recoveredNativeObject(claim, "v1", "PersistentVolumeClaim", rustFSNamespace) &&
		text(claim, "metadata", "name") == rustFSClaim &&
		text(claim, "metadata", "annotations", "helm.sh/resource-policy") == "keep" &&
		text(claim, "spec", "volumeName") == pv && text(claim, "status", "phase") == "Bound" &&
		text(claim, "spec", "storageClassName") == "longhorn-wffc" && providerRWOFilesystem(claim) &&
		text(claim, "spec", "resources", "requests", "storage") == rustFSSize &&
		text(claim, "status", "capacity", "storage") == rustFSSize
}

func rustFSOriginalBackend(volume object) bool {
	return recoveredNativeObject(volume, "longhorn.io/v1beta2", "Volume", "longhorn-system") &&
		text(volume, "spec", "dataEngine") == "v1" && text(volume, "spec", "size") == rustFSBytes &&
		text(volume, "spec", "frontend") == "blockdev" && value(volume, "spec", "encrypted") == false &&
		value(volume, "spec", "numberOfReplicas") == float64(3)
}

func rustFSBoundStorage(o rustFSObjects, node string) (object, error) {
	name := text(o.pv, "metadata", "name")
	if !rustFSRetainedOriginalClaim(o.claim, name) {
		return nil, errRustFSSource
	}
	if !recoveredNativeObject(o.pv, "v1", "PersistentVolume", "") ||
		text(o.pv, "status", "phase") != "Bound" || text(o.pv, "spec", "persistentVolumeReclaimPolicy") != "Retain" ||
		text(o.pv, "spec", "claimRef", "namespace") != rustFSNamespace ||
		text(o.pv, "spec", "claimRef", "name") != rustFSClaim ||
		text(o.pv, "spec", "claimRef", "uid") != text(o.claim, "metadata", "uid") ||
		text(o.pv, "spec", "storageClassName") != "longhorn-wffc" ||
		text(o.pv, "spec", "capacity", "storage") != rustFSSize || !providerRWOFilesystem(o.pv) ||
		text(o.pv, "spec", "csi", "driver") != "driver.longhorn.io" ||
		text(o.pv, "spec", "csi", "volumeHandle") != name {
		return nil, errRustFSSource
	}
	if !rustFSOriginalBackend(o.volume) || text(o.volume, "metadata", "name") != name ||
		text(o.volume, "status", "state") != "attached" || text(o.volume, "status", "robustness") != "healthy" ||
		text(o.volume, "status", "currentNodeID") != node {
		return nil, errRustFSSource
	}
	return rustFSExactAttachment(o.attachments, name, node)
}

func rustFSExactAttachment(attachments []object, name, node string) (object, error) {
	var found object
	for _, attachment := range attachments {
		direct := text(attachment, "spec", "source", "persistentVolumeName") == name
		inline := text(attachment, "spec", "source", "inlineVolumeSpec", "csi", "volumeHandle") == name
		if !direct && !inline {
			continue
		}
		if found != nil || !direct || inline ||
			!recoveredNativeObject(attachment, "storage.k8s.io/v1", "VolumeAttachment", "") ||
			text(attachment, "spec", "nodeName") != node || text(attachment, "spec", "attacher") != "driver.longhorn.io" ||
			value(attachment, "status", "attached") != true {
			return nil, errRustFSSource
		}
		found = attachment
	}
	if found == nil {
		return nil, errRustFSSource
	}
	return found, nil
}

func rustFSAPIEndpoint(slices []object, pod object) (object, netip.Addr, error) {
	var found object
	var address netip.Addr
	for _, slice := range slices {
		if text(slice, "metadata", "labels", "kubernetes.io/service-name") != rustFSWorkload {
			continue
		}
		if !recoveredNativeObject(slice, "discovery.k8s.io/v1", "EndpointSlice", rustFSNamespace) {
			return nil, netip.Addr{}, errRustFSSource
		}
		ports, _ := value(slice, "ports").([]any)
		port := 0
		for _, raw := range ports {
			entry, _ := raw.(object)
			if text(entry, "name") == "api" && text(entry, "protocol") == "TCP" && value(entry, "port") == float64(9000) {
				port++
			}
		}
		endpoints, _ := value(slice, "endpoints").([]any)
		for _, raw := range endpoints {
			entry, _ := raw.(object)
			ip := rustFSEndpointAddress(slice, entry, pod)
			if found != nil || port != 1 || !ip.IsValid() ||
				text(entry, "targetRef", "kind") != "Pod" || text(entry, "targetRef", "namespace") != rustFSNamespace ||
				text(entry, "targetRef", "name") != text(pod, "metadata", "name") ||
				text(entry, "targetRef", "uid") != text(pod, "metadata", "uid") ||
				value(entry, "conditions", "ready") != true || value(entry, "conditions", "serving") != true ||
				value(entry, "conditions", "terminating") != false {
				return nil, netip.Addr{}, errRustFSSource
			}
			found, address = slice, ip
		}
	}
	if found == nil {
		return nil, netip.Addr{}, errRustFSSource
	}
	return found, address, nil
}

func rustFSEndpointAddress(slice, endpoint, pod object) netip.Addr {
	var zero netip.Addr
	addresses, _ := value(endpoint, "addresses").([]any)
	if len(addresses) != 1 {
		return zero
	}
	raw, _ := addresses[0].(string)
	ip, err := netip.ParseAddr(raw)
	if err != nil || ip.Zone() != "" || ip.Is4In6() {
		return zero
	}
	family := text(slice, "addressType")
	if ip.Is4() && family != "IPv4" || ip.Is6() && family != "IPv6" {
		return zero
	}
	if primary, _ := netip.ParseAddr(text(pod, "status", "podIP")); primary == ip {
		return ip
	}
	ips, _ := value(pod, "status", "podIPs").([]any)
	for _, entry := range ips {
		if object, ok := entry.(object); ok {
			if podIP, _ := netip.ParseAddr(text(object, "ip")); podIP == ip {
				return ip
			}
		}
	}
	return zero
}
