package main

import (
	"context"
	"errors"
	"strings"
	"time"
)

const (
	corootPrometheusNamespace  = "observability"
	corootPrometheusDeployment = "coroot-prometheus"
	corootPrometheusClaim      = "data-coroot-prometheus"
	corootPrometheusImage      = "ghcr.io/coroot/prometheus@sha256:c2a4f92f728411b834b7abd07764cf587e28749c377b157443569dea4f81f833"
)

var errCorootPrometheusSource = errors.New("the exact serving Coroot Prometheus storage source is unverified")

type corootPrometheusSource struct {
	Owner, Deployment, Replica, Pod, Attachment benchmarkResource
	DeploymentGeneration                        uint64
	Node, Container, StartedAt                  string
	Volume                                      providerVolumeClaim
}

func prometheusServingName(name string) bool {
	return kubeName.MatchString(name) && strings.HasPrefix(name, corootPrometheusDeployment+"-")
}

type corootPrometheusStorageGraph struct {
	owner, deployment, replica, claim, pv object
	pods, attachments                     []object
}

func bindCorootPrometheusSource(g corootPrometheusStorageGraph) (corootPrometheusSource, error) {
	var none corootPrometheusSource
	generation, known := nativeObservationUint(value(g.deployment, "metadata", "generation"))
	observed, observedKnown := nativeObservationUint(value(g.deployment, "status", "observedGeneration"))
	if !recoveredNativeObject(g.owner, "coroot.com/v1", "Coroot", corootPrometheusNamespace) ||
		text(g.owner, "metadata", "name") != "coroot" ||
		!recoveredNativeObject(g.deployment, "apps/v1", "Deployment", corootPrometheusNamespace) ||
		text(g.deployment, "metadata", "name") != corootPrometheusDeployment || !prometheusControllerOwned(g.deployment, g.owner) ||
		!known || !observedKnown || generation == 0 || generation != observed ||
		value(g.deployment, "spec", "replicas") != float64(1) || text(g.deployment, "spec", "strategy", "type") != "Recreate" ||
		value(g.deployment, "status", "replicas") != float64(1) || value(g.deployment, "status", "updatedReplicas") != float64(1) ||
		value(g.deployment, "status", "readyReplicas") != float64(1) || value(g.deployment, "status", "availableReplicas") != float64(1) ||
		!recoveredNativeObject(g.replica, "apps/v1", "ReplicaSet", corootPrometheusNamespace) || !prometheusControllerOwned(g.replica, g.deployment) {
		return none, errCorootPrometheusSource
	}
	pod, err := singleCorootPrometheusConsumer(g.pods)
	if err != nil || !recoveredNativeObject(pod, "v1", "Pod", corootPrometheusNamespace) ||
		!prometheusControllerOwned(pod, g.replica) || text(pod, "status", "phase") != "Running" || !ready(valueObject(pod, "status")) ||
		!corootPrometheusMountsData(pod) {
		return none, errors.Join(err, errCorootPrometheusSource)
	}
	node := text(pod, "spec", "nodeName")
	container, started, err := corootPrometheusProcess(pod)
	if err != nil || !kubeName.MatchString(node) {
		return none, errors.Join(err, errCorootPrometheusSource)
	}
	claims, err := selectProviderVolumeClaims([]object{g.pv}, []object{g.claim})
	if err != nil || len(claims) != 1 || claims[0].Namespace != corootPrometheusNamespace || claims[0].Claim != corootPrometheusClaim ||
		claims[0].RequestedBytes != 20*recoveryGiB || text(g.pv, "spec", "storageClassName") != "hcloud" ||
		text(g.pv, "spec", "persistentVolumeReclaimPolicy") != "Retain" {
		return none, errors.Join(err, errCorootPrometheusSource)
	}
	attachment, err := bindProviderVolumeAttachment(g.attachments, claims[0].PV, node)
	if err != nil {
		return none, err
	}
	return corootPrometheusSource{Owner: benchmarkIdentity(g.owner), Deployment: benchmarkIdentity(g.deployment),
		Replica: benchmarkIdentity(g.replica), Pod: benchmarkIdentity(pod), Attachment: attachment,
		DeploymentGeneration: generation, Node: node, Container: container, StartedAt: started, Volume: claims[0]}, nil
}

func prometheusControllerOwned(child, parent object) bool {
	refs, _ := value(child, "metadata", "ownerReferences").([]any)
	if len(refs) != 1 {
		return false
	}
	ref, _ := refs[0].(object)
	return value(ref, "controller") == true && text(ref, "apiVersion") == text(parent, "apiVersion") &&
		text(ref, "kind") == text(parent, "kind") && text(ref, "name") == text(parent, "metadata", "name") &&
		text(ref, "uid") == text(parent, "metadata", "uid")
}

func singleCorootPrometheusConsumer(pods []object) (object, error) {
	var found object
	for _, pod := range pods {
		if !podReferencesClaim(pod, corootPrometheusClaim) {
			continue
		}
		if found != nil {
			return nil, errCorootPrometheusSource
		}
		found = pod
	}
	if found == nil {
		return nil, errCorootPrometheusSource
	}
	return found, nil
}

func corootPrometheusMountsData(pod object) bool {
	volumes, _ := value(pod, "spec", "volumes").([]any)
	data := 0
	for _, raw := range volumes {
		volume, _ := raw.(object)
		if text(volume, "persistentVolumeClaim", "claimName") == corootPrometheusClaim {
			if text(volume, "name") != "data" || value(volume, "persistentVolumeClaim", "readOnly") == true {
				return false
			}
			data++
		}
	}
	containers, _ := value(pod, "spec", "containers").([]any)
	if data != 1 || len(containers) != 1 {
		return false
	}
	container, _ := containers[0].(object)
	if text(container, "name") != "prometheus" {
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

func corootPrometheusProcess(pod object) (container, started string, err error) {
	statuses, _ := value(pod, "status", "containerStatuses").([]any)
	if len(statuses) != 1 {
		return "", "", errCorootPrometheusSource
	}
	status, _ := statuses[0].(object)
	container, started = text(status, "containerID"), text(status, "state", "running", "startedAt")
	start, err := time.Parse(time.RFC3339Nano, started)
	if err != nil || start.IsZero() || !postgresContainerID.MatchString(container) ||
		text(status, "name") != "prometheus" || text(status, "imageID") != corootPrometheusImage || value(status, "ready") != true {
		return "", "", errCorootPrometheusSource
	}
	return container, started, nil
}

func readCorootPrometheusSource(ctx context.Context, c client) (corootPrometheusSource, error) {
	var g corootPrometheusStorageGraph
	var err error
	g.owner, err = c.get(ctx, "coroots.coroot.com", corootPrometheusNamespace, "coroot", false)
	if err != nil {
		return corootPrometheusSource{}, err
	}
	g.deployment, err = c.get(ctx, "deployment", corootPrometheusNamespace, corootPrometheusDeployment, false)
	if err != nil {
		return corootPrometheusSource{}, err
	}
	g.pods, err = c.list(ctx, "pods", corootPrometheusNamespace)
	if err != nil {
		return corootPrometheusSource{}, err
	}
	pod, err := singleCorootPrometheusConsumer(g.pods)
	if err != nil {
		return corootPrometheusSource{}, err
	}
	refs, _ := value(pod, "metadata", "ownerReferences").([]any)
	if len(refs) != 1 {
		return corootPrometheusSource{}, errCorootPrometheusSource
	}
	ref, _ := refs[0].(object)
	g.replica, err = c.get(ctx, "replicaset", corootPrometheusNamespace, text(ref, "name"), false)
	if err != nil {
		return corootPrometheusSource{}, err
	}
	g.claim, err = c.get(ctx, "persistentvolumeclaim", corootPrometheusNamespace, corootPrometheusClaim, false)
	if err != nil {
		return corootPrometheusSource{}, err
	}
	g.pv, err = c.get(ctx, "persistentvolume", "", text(g.claim, "spec", "volumeName"), false)
	if err != nil {
		return corootPrometheusSource{}, err
	}
	g.attachments, err = c.list(ctx, "volumeattachments.storage.k8s.io", "")
	if err != nil {
		return corootPrometheusSource{}, err
	}
	return bindCorootPrometheusSource(g)
}
