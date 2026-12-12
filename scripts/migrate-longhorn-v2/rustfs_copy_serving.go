package main

import (
	"context"
	"errors"
	"time"
)

type rustFSV2Serving struct {
	Pod, ReplicaSet, Attachment, Endpoint benchmarkResource
	Node, Address                         string
	Process                               rustFSProcess
}

func (c client) proveRustFSV2Serving(ctx context.Context, r rustFSCopyRecord, disks []cnpgRecoveryDiskBinding) (rustFSV2Serving, error) {
	var zero rustFSV2Serving
	if c.context != "admin@prod" || !r.valid() || (r.Phase != "v2-start-requested" && r.Phase != "v2-verified") {
		return zero, errRustFSCopy
	}
	if err := sourceCurrent(ctx, c.run, r.AttemptSource); err != nil {
		return zero, err
	}
	before, err := c.readRustFSV2Serving(ctx, r, disks, false)
	if err != nil {
		return zero, err
	}
	witness, err := c.rustFSObjectWitness(ctx, before.Pod)
	if err != nil || witness != r.ObjectWitness {
		return zero, errors.Join(err, errRustFSObjectStore)
	}
	after, err := c.readRustFSV2Serving(ctx, r, disks, false)
	if err != nil || after != before {
		return zero, errors.Join(err, errRustFSCopy)
	}
	if err := sourceCurrent(ctx, c.run, r.AttemptSource); err != nil {
		return zero, err
	}
	return after, nil
}

func (c client) readRustFSV2Serving(ctx context.Context, r rustFSCopyRecord, disks []cnpgRecoveryDiskBinding, exposed bool) (rustFSV2Serving, error) {
	var zero rustFSV2Serving
	deployment, err := c.get(ctx, "deployment", rustFSNamespace, rustFSWorkload, false)
	if err != nil || !rustFSActivationTemplate(deployment, r) || !rustFSDeploymentReadyFor(deployment, rustFSTarget) {
		return zero, errors.Join(err, errRustFSCopy)
	}
	release, err := c.get(ctx, "helmrelease", rustFSNamespace, rustFSRelease, false)
	if err != nil || !rustFSOwnsRecordedPause(release, r) {
		return zero, errors.Join(err, errRustFSCopy)
	}
	pods, err := c.list(ctx, "pods", rustFSNamespace)
	if err != nil {
		return zero, err
	}
	pod, err := rustFSServingPodFor(pods, rustFSTarget)
	if err != nil || benchmarkIdentity(pod) == r.Original.Pod || podReferencesClaim(pod, rustFSClaim) ||
		text(pod, "metadata", "annotations", rustFSCopyOwner) != r.Run+":"+r.Source {
		return zero, errors.Join(err, errRustFSCopy)
	}
	owners, _ := value(pod, "metadata", "ownerReferences").([]any)
	if len(owners) != 1 {
		return zero, errRustFSCopy
	}
	owner, _ := owners[0].(object)
	replicaSet, err := c.get(ctx, "replicaset", rustFSNamespace, text(owner, "name"), false)
	if err != nil || benchmarkIdentity(replicaSet) != r.ActivationReplicaSet ||
		!cnpgOperatorOwner(pod, "ReplicaSet", replicaSet) || !rustFSActivationReplicaSet(replicaSet, deployment, r) {
		return zero, errors.Join(err, errRustFSCopy)
	}
	process, err := rustFSRunningProcess(pod)
	if err != nil || process.Container == r.Original.Container || process.Started.Before(time.Unix(r.Exited, 0)) {
		return zero, errors.Join(err, errRustFSCopy)
	}
	node := text(pod, "spec", "nodeName")
	claim, err := c.get(ctx, "persistentvolumeclaim", rustFSNamespace, rustFSTarget, false)
	if err != nil || benchmarkIdentity(claim) != r.Stage.Claim || !matchesRustFSStageClaim(claim, r.Stage) ||
		text(claim, "spec", "volumeName") != r.Stage.PV.Name {
		return zero, errors.Join(err, errRustFSCopy)
	}
	pv, volume, err := readQualifiedV2Attachment(ctx, c, claim, node, rustFSNamespace, rustFSSize, rustFSBytes, disks, errRustFSCopy)
	if err != nil || pv != r.Stage.PV || volume != r.Stage.Volume {
		return zero, errors.Join(err, errRustFSCopy)
	}
	attachments, err := c.list(ctx, "volumeattachments.storage.k8s.io", "")
	if err != nil {
		return zero, err
	}
	attachment, err := rustFSExactAttachment(attachments, pv.Name, node)
	if err != nil {
		return zero, err
	}
	if err := c.verifyRustFSOriginalDetached(ctx, r.Stage); err != nil {
		return zero, err
	}
	result := rustFSV2Serving{Pod: benchmarkIdentity(pod), ReplicaSet: benchmarkIdentity(replicaSet),
		Attachment: benchmarkIdentity(attachment), Node: node, Process: process}
	if err := c.verifyRustFSClientRoutes(ctx, pod, exposed); err != nil {
		return zero, err
	}
	if !exposed {
		return result, c.verifyRustFSServicePaused(ctx, r)
	}
	_, paused, err := c.observeRustFSService(ctx, r)
	if err != nil || paused {
		return zero, errors.Join(err, errRustFSCopy)
	}
	slices, err := c.list(ctx, "endpointslices.discovery.k8s.io", rustFSNamespace)
	if err != nil {
		return zero, err
	}
	endpoint, address, err := rustFSAPIEndpoint(slices, pod)
	if err != nil {
		return zero, err
	}
	result.Endpoint, result.Address = benchmarkIdentity(endpoint), address.String()
	return result, nil
}
