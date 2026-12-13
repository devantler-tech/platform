package main

import (
	"context"
	"errors"
	"reflect"
	"strconv"
)

var errCorootApplicationPeer = errors.New("the other Coroot application member is not verified to serve throughout cutover")

func corootApplicationCutoverControllerMatches(controller object, record corootApplicationCutoverRecord, readyCount float64) bool {
	sources := record.Stage.Before
	if !corootApplicationControllerHasReadyMembers(controller, readyCount) ||
		benchmarkIdentity(controller) != sources.Controller ||
		value(controller, "metadata", "generation") != sources.Generation ||
		text(controller, "status", "currentRevision") != sources.Revision {
		return false
	}
	refs, _ := value(controller, "metadata", "ownerReferences").([]any)
	owner, _ := refs[0].(object)
	return text(owner, "uid") == record.Owner.UID
}

func corootApplicationCutoverServiceMatches(service, controller object, expected benchmarkResource) bool {
	return recoveredNativeObject(service, "v1", "Service", corootApplicationNamespace) &&
		benchmarkIdentity(service) == expected &&
		text(service, "spec", "type") == "ClusterIP" &&
		(value(service, "spec", "publishNotReadyAddresses") == nil || value(service, "spec", "publishNotReadyAddresses") == false) &&
		(text(service, "spec", "internalTrafficPolicy") == "" || text(service, "spec", "internalTrafficPolicy") == "Cluster") &&
		value(service, "spec", "trafficDistribution") == nil &&
		valueObject(service, "spec", "selector") != nil &&
		reflect.DeepEqual(value(service, "spec", "selector"), value(controller, "spec", "selector", "matchLabels"))
}

func (j corootApplicationCutoverJournal) verifyServingPeer(ctx context.Context, disks []cnpgRecoveryDiskBinding) error {
	controller, err := j.readServingPeerStorage(ctx, disks)
	if err != nil {
		return err
	}
	r := j.record
	sources := r.Stage.Before
	if r.Serving.UID != "" {
		if !corootApplicationCutoverControllerMatches(controller, r, 2) ||
			!verifyCorootApplicationEndpoints(ctx, j.client, sources.Service, r.Serving, r.Peer) {
			return errCorootApplicationPeer
		}
		return nil
	}
	selected := sources.Members[r.Stage.Ordinal].Pod
	if !verifyCorootApplicationEndpoints(ctx, j.client, sources.Service, selected, r.Peer) &&
		!verifyCorootApplicationPeerEndpoint(ctx, j.client, sources.Service, r.Peer, selected) {
		return errCorootApplicationPeer
	}
	return nil
}

func (j corootApplicationCutoverJournal) readServingPeerStorage(ctx context.Context, disks []cnpgRecoveryDiskBinding) (object, error) {
	r := j.record
	if !r.valid() {
		return nil, errCorootApplicationPeer
	}
	sources := r.Stage.Before
	controller, err := j.client.get(ctx, "statefulset", corootApplicationNamespace, corootApplication, false)
	if err != nil || (!corootApplicationCutoverControllerMatches(controller, r, 1) &&
		!corootApplicationCutoverControllerMatches(controller, r, 2)) {
		return nil, errors.Join(err, errCorootApplicationPeer)
	}
	service, err := j.client.get(ctx, "service", corootApplicationNamespace, corootApplication, false)
	if err != nil || !corootApplicationCutoverServiceMatches(service, controller, sources.Service) {
		return nil, errors.Join(err, errCorootApplicationPeer)
	}
	ordinal := 1 - r.Stage.Ordinal
	originalPeer := sources.Members[ordinal]
	if r.Peer == originalPeer.Pod {
		observed, err := readCorootApplicationMember(ctx, j.client, sources, ordinal)
		if err != nil {
			return nil, err
		}
		observed.Source.ClaimVersion, observed.Source.PVVersion = originalPeer.Source.ClaimVersion, originalPeer.Source.PVVersion
		if observed != originalPeer {
			return nil, errCorootApplicationPeer
		}
	} else if err := j.verifyEarlierV2Peer(ctx, ordinal, disks); err != nil {
		return nil, err
	}
	return controller, nil
}

func (j corootApplicationCutoverJournal) verifyEarlierV2Peer(ctx context.Context, ordinal int, disks []cnpgRecoveryDiskBinding) error {
	r := j.record
	name := (corootApplicationCutoverRecord{Stage: corootApplicationStageRecord{Ordinal: ordinal}}).name()
	cm, err := j.client.get(ctx, "configmap", "longhorn-system", name, false)
	peer, decodeErr := readCorootApplicationCutoverRecord(cm, ordinal)
	if err != nil || decodeErr != nil || !corootApplicationV2PeerMatches(r, peer) {
		return errors.Join(err, decodeErr, errCorootApplicationPeer)
	}
	pod, podErr := j.client.get(ctx, "pod", r.Peer.Namespace, r.Peer.Name, false)
	claim, claimErr := j.client.get(ctx, "persistentvolumeclaim", peer.Replacement.Namespace, peer.Replacement.Name, false)
	if podErr != nil || claimErr != nil || benchmarkIdentity(pod) != peer.Serving || benchmarkIdentity(claim) != peer.Replacement ||
		!corootApplicationClaimMountedPod(pod, r.Stage.Before, peer.Serving.Name, peer.Replacement.Name) {
		return errors.Join(podErr, claimErr, errCorootApplicationPeer)
	}
	pv, volume, err := readQualifiedV2Attachment(ctx, j.client, claim, text(pod, "spec", "nodeName"), corootApplicationNamespace,
		corootApplicationVolumeSize, strconv.FormatUint(10*recoveryGiB, 10), disks, errCorootApplicationPeer)
	if err != nil || pv != peer.Stage.PV || volume != peer.Stage.Volume {
		return errors.Join(err, errCorootApplicationPeer)
	}
	return nil
}

func corootApplicationV2PeerMatches(current, previous corootApplicationCutoverRecord) bool {
	return current.valid() && previous.valid() && previous.Phase == "serving-v2" &&
		previous.Stage.Ordinal == 1-current.Stage.Ordinal && previous.Serving == current.Peer &&
		previous.Owner == current.Owner && current.Stage.matchesSourceLineage(previous.Stage.Before) &&
		previous.Stage.Volume.Name != current.Stage.Volume.Name && previous.Stage.Volume.UID != current.Stage.Volume.UID &&
		previous.Stage.Claim.UID != current.Stage.Claim.UID && previous.Replacement.UID != current.Stage.Claim.UID
}
