package main

import (
	"context"
	"errors"
)

var errFleetDMServingV2 = errors.New("the Fleet MySQL server has not proven that it is serving the copied database from the exact V2 volume")

const fleetDMReviewedMySQLPatch = "docker.io/library/mysql@sha256:0f51e63e537a1f176423fa03ef559aabe6fa4372a53160a44bc7e75da7d15364"

func proveFleetDMServingV2(ctx context.Context, c client, record fleetDMCutoverRecord, replacement benchmarkResource, disks []cnpgRecoveryDiskBinding) error {
	if c.context != "admin@prod" || !record.valid() ||
		!stageResourceMatches(replacement, fleetDMMySQLClaim, fleetDMNamespace) || replacement.UID == record.Witness.Original.Volume.ClaimUID {
		return errFleetDMServingV2
	}
	if err := sourceCurrent(ctx, c.run, record.AttemptSource); err != nil {
		return err
	}
	before, err := readFleetDMServingV2(ctx, c, record, replacement, disks, false)
	if err != nil {
		return err
	}
	server, err := readFleetDMMySQLIdentity(ctx, c)
	if err != nil || fleetDMMySQLIdentityDigest(server) != record.Witness.MySQLIdentity {
		return errors.Join(err, errFleetDMServingV2)
	}
	after, err := readFleetDMServingV2(ctx, c, record, replacement, disks, false)
	if err != nil || after != before {
		return errors.Join(err, errFleetDMServingV2)
	}
	original, _ := fleetDMRetainedClaims(record)
	if c.readProviderVolume == nil {
		return errFleetDMServingV2
	}
	disk, err := c.readProviderVolume(ctx, original.handle)
	if err != nil || !original.matchesDetachedProvider(disk) {
		return errors.Join(err, errFleetDMServingV2)
	}
	return sourceCurrent(ctx, c.run, record.AttemptSource)
}

type fleetDMServingV2 struct {
	Controller, Pod benchmarkResource
	Node, Revision  string
	Process         string
	StartedAt       string
	MySQLImage      string `json:",omitempty"`
}

func (s fleetDMServingV2) mysqlArtifact() (tag, digest, version string) {
	switch s.MySQLImage {
	case "":
		return "", fleetDMMySQLImage, "8.4.10"
	case fleetDMReviewedMySQLPatch:
		return "docker.io/library/mysql:8.4.11", fleetDMReviewedMySQLPatch, "8.4.11"
	default:
		return "", "", ""
	}
}

func fleetDMMySQLDeclarationMatches(workload object, tag string) bool {
	containers, _ := value(workload, "spec", "containers").([]any)
	if len(containers) != 1 {
		return false
	}
	mysql, _ := containers[0].(object)
	return text(mysql, "name") == "mysql" && text(mysql, "image") == tag
}

func fleetDMServingRevision(sts object, original fleetDMMySQLSource, adoptingTemplate bool) (revision, patchedImage string, ok bool) {
	revision = text(sts, "status", "currentRevision")
	generation, _ := value(sts, "metadata", "generation").(float64)
	if revision == original.Revision {
		return revision, "", generation == original.Generation+2
	}
	if !adoptingTemplate || generation <= original.Generation+2 {
		return "", "", false
	}
	artifact := fleetDMServingV2{MySQLImage: fleetDMReviewedMySQLPatch}
	tag, digest, _ := artifact.mysqlArtifact()
	return revision, digest, fleetDMMySQLDeclarationMatches(valueObject(sts, "spec", "template"), tag)
}

func readFleetDMServingV2(ctx context.Context, c client, record fleetDMCutoverRecord, replacement benchmarkResource,
	disks []cnpgRecoveryDiskBinding, adoptingTemplate bool,
) (fleetDMServingV2, error) {
	var none fleetDMServingV2
	original, stage := record.Witness.Original, record.Witness.Stage
	sts, err := c.get(ctx, "statefulset", fleetDMNamespace, fleetDMMySQLController, false)
	if err != nil || !recoveredNativeObject(sts, "apps/v1", "StatefulSet", fleetDMNamespace) ||
		benchmarkIdentity(sts) != original.Controller || !fleetDMMySQLStatefulSource(sts) {
		return none, errors.Join(err, errFleetDMServingV2)
	}
	revision, patchedImage, ok := fleetDMServingRevision(sts, original, adoptingTemplate)
	if !ok {
		return none, errFleetDMServingV2
	}
	serving := fleetDMServingV2{Controller: original.Controller, Revision: revision, MySQLImage: patchedImage}
	tag, digest, _ := serving.mysqlArtifact()
	pod, err := c.get(ctx, "pod", fleetDMNamespace, fleetDMMySQLPod, false)
	if err != nil || !recoveredNativeObject(pod, "v1", "Pod", fleetDMNamespace) ||
		text(pod, "metadata", "name") != fleetDMMySQLPod || benchmarkIdentity(pod) == original.Pod ||
		!fleetDMMySQLPodOwnedBy(pod, original.Controller) || text(pod, "metadata", "labels", "controller-revision-hash") != revision ||
		(tag != "" && !fleetDMMySQLDeclarationMatches(pod, tag)) ||
		text(pod, "status", "phase") != "Running" || !ready(valueObject(pod, "status")) || !fleetDMMySQLMountsSource(pod) {
		return none, errors.Join(err, errFleetDMServingV2)
	}
	node := text(pod, "spec", "nodeName")
	containers, _ := value(pod, "status", "containerStatuses").([]any)
	if !kubeName.MatchString(node) || len(containers) != 1 {
		return none, errFleetDMServingV2
	}
	mysql, _ := containers[0].(object)
	process, started := text(mysql, "containerID"), text(mysql, "state", "running", "startedAt")
	if !postgresContainerID.MatchString(process) || process == original.Container || started == "" ||
		text(mysql, "name") != "mysql" || text(mysql, "imageID") != digest || value(mysql, "ready") != true {
		return none, errFleetDMServingV2
	}
	claim, err := c.get(ctx, "persistentvolumeclaim", fleetDMNamespace, fleetDMMySQLClaim, false)
	if err != nil || benchmarkIdentity(claim) != replacement || text(claim, "spec", "volumeName") != stage.PV.Name {
		return none, errors.Join(err, errFleetDMServingV2)
	}
	pv, volume, err := readQualifiedV2Attachment(ctx, c, claim, node, fleetDMNamespace, fleetDMMySQLSize,
		fleetDMStageBytes, disks, errFleetDMServingV2)
	if err != nil || pv != stage.PV || volume != stage.Volume {
		return none, errors.Join(err, errFleetDMServingV2)
	}
	legacy, err := c.get(ctx, "persistentvolume", "", original.Volume.PV, false)
	oldPV := benchmarkResource{Name: original.Volume.PV, UID: original.Volume.PVUID}
	oldClaim := benchmarkResource{Name: original.Volume.Claim, UID: original.Volume.ClaimUID, Namespace: fleetDMNamespace}
	if err != nil || !retainedPVBinding(legacy, oldPV, oldClaim, fleetDMNamespace, "hcloud", hetznerCSIDriver, original.Volume.Handle) ||
		text(legacy, "status", "phase") != "Released" {
		return none, errors.Join(err, errFleetDMServingV2)
	}
	serving.Pod, serving.Node, serving.Process, serving.StartedAt = benchmarkIdentity(pod), node, process, started
	return serving, nil
}
