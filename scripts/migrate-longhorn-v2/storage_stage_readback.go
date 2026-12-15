package main

import (
	"context"
	"errors"
)

func (c client) verifyV2StageConsumers(ctx context.Context, namespace, claim string, expected benchmarkResource, refused error) error {
	pods, err := c.list(ctx, "pods", namespace)
	if err != nil {
		return err
	}
	for _, pod := range pods {
		if podReferencesClaim(pod, claim) && benchmarkIdentity(pod) != expected {
			return refused
		}
	}
	return nil
}

func (c client) verifyV2StageHasNoCSIAttachment(ctx context.Context, pv, handle string, refused error) error {
	attachments, err := c.list(ctx, "volumeattachments.storage.k8s.io", "")
	if err != nil {
		return err
	}
	for _, attachment := range attachments {
		if text(attachment, "spec", "source", "persistentVolumeName") == pv ||
			text(attachment, "spec", "source", "inlineVolumeSpec", "csi", "volumeHandle") == handle {
			return refused
		}
	}
	return nil
}

func (c client) readIdleV2StageBackend(ctx context.Context, expected benchmarkResource, bytes string, refused error) (object, error) {
	return c.readIdleStageBackend(ctx, expected, "v2", bytes, refused)
}

func (c client) readIdleStageBackend(ctx context.Context, expected benchmarkResource, engine, bytes string, refused error) (object, error) {
	backend, err := c.get(ctx, "volumes.longhorn.io", "longhorn-system", expected.Name, false)
	if err != nil || !recoveredNativeObject(backend, "longhorn.io/v1beta2", "Volume", "longhorn-system") ||
		benchmarkIdentity(backend) != expected || text(backend, "spec", "dataEngine") != engine ||
		text(backend, "spec", "size") != bytes || verifyBenchmarkDetachedBackendState(backend) != nil {
		return nil, errors.Join(err, refused)
	}
	native, err := c.get(ctx, "volumeattachments.longhorn.io", "longhorn-system", expected.Name, false)
	if err != nil || !recoveredNativeObject(native, "longhorn.io/v1beta2", "VolumeAttachment", "longhorn-system") ||
		!recoveredVolumeOwner(native, backend) || text(native, "spec", "volume") != expected.Name ||
		!absentOrEmptyMap(value(native, "spec", "attachmentTickets")) ||
		!absentOrEmptyMap(value(native, "status", "attachmentTicketStatuses")) {
		return nil, errors.Join(err, refused)
	}
	return backend, nil
}
