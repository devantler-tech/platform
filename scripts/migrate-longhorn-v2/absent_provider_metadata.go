package main

import "errors"

const (
	absentSPIREMetadata   = "spire"
	absentOpenBaoMetadata = "openbao"
)

var errAbsentProviderMetadata = errors.New("the retired Hetzner claim and volume metadata are unverified")

type absentProviderMetadataGraph struct {
	claim                      object
	pvs, attachments, podSpecs []object
}

type absentProviderMetadataBinding struct {
	Claim, PV benchmarkResource
	Handle    string
}

func absentProviderMetadataTarget(target string) (namespace, claim string) {
	switch target {
	case absentSPIREMetadata:
		return spireOrphanNamespace, spireOrphanClaim
	case absentOpenBaoMetadata:
		return "openbao", "vault-snapshots"
	default:
		return "", ""
	}
}

func bindAbsentProviderMetadata(target string, g absentProviderMetadataGraph) (absentProviderMetadataBinding, object, error) {
	namespace, name := absentProviderMetadataTarget(target)
	if namespace == "" {
		return absentProviderMetadataBinding{}, nil, errAbsentProviderMetadata
	}
	return bindProviderMetadata(namespace, name, g)
}

func bindProviderMetadata(namespace, name string, g absentProviderMetadataGraph) (absentProviderMetadataBinding, object, error) {
	var zero absentProviderMetadataBinding
	var pv object
	for _, current := range g.pvs {
		if text(current, "spec", "claimRef", "namespace") != namespace ||
			text(current, "spec", "claimRef", "name") != name {
			continue
		}
		if pv != nil {
			return zero, nil, errAbsentProviderMetadata
		}
		pv = current
	}
	if !recoveredNativeObject(pv, "v1", "PersistentVolume", "") ||
		text(pv, "spec", "persistentVolumeReclaimPolicy") != "Retain" || text(pv, "spec", "storageClassName") != "hcloud" ||
		text(pv, "spec", "csi", "driver") != "csi.hetzner.cloud" {
		return zero, nil, errAbsentProviderMetadata
	}
	claimUID := text(pv, "spec", "claimRef", "uid")
	pvID := benchmarkIdentity(pv)
	handle := text(pv, "spec", "csi", "volumeHandle")
	if _, ok := parseProviderVolumeHandle(handle); !ok || !isolationUID.MatchString(claimUID) {
		return zero, nil, errAbsentProviderMetadata
	}
	if g.claim == nil {
		if text(pv, "status", "phase") != "Released" {
			return zero, nil, errAbsentProviderMetadata
		}
	} else if !recoveredNativeObject(g.claim, "v1", "PersistentVolumeClaim", namespace) ||
		text(g.claim, "metadata", "name") != name || text(g.claim, "metadata", "uid") != claimUID ||
		text(g.claim, "spec", "storageClassName") != "hcloud" || text(g.claim, "spec", "volumeName") != pvID.Name ||
		text(g.claim, "status", "phase") != "Bound" || text(pv, "status", "phase") != "Bound" {
		return zero, nil, errAbsentProviderMetadata
	}
	for _, other := range g.pvs {
		if benchmarkIdentity(other) != pvID && text(other, "spec", "csi", "driver") == "csi.hetzner.cloud" &&
			text(other, "spec", "csi", "volumeHandle") == handle {
			return zero, nil, errAbsentProviderMetadata
		}
	}
	for _, spec := range g.podSpecs {
		if podReferencesClaim(object{"spec": spec}, name) {
			return zero, nil, errAbsentProviderMetadata
		}
	}
	for _, attachment := range g.attachments {
		if text(attachment, "spec", "source", "persistentVolumeName") == pvID.Name {
			return zero, nil, errAbsentProviderMetadata
		}
	}
	return absentProviderMetadataBinding{
		Claim: benchmarkResource{Name: name, Namespace: namespace, UID: claimUID}, PV: pvID, Handle: handle,
	}, pv, nil
}
