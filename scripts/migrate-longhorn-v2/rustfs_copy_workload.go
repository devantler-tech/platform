package main

import (
	"context"
	"errors"
	"strings"
	"time"
)

func (c client) createRustFSCopyWorkload(ctx context.Context, r rustFSCopyRecord, desired object) (benchmarkResource, error) {
	var zero benchmarkResource
	name := text(desired, "metadata", "name")
	if c.context != "admin@prod" || !r.valid() || !kubeName.MatchString(name) {
		return zero, errRustFSCopy
	}
	existing, err := c.get(ctx, "pod", rustFSNamespace, name, true)
	if err != nil || existing != nil {
		return zero, errors.Join(err, errRustFSCopy)
	}
	if err := c.verifyRustFSWorkloadAdmission(ctx, desired, rustFSCopyOwner, errRustFSCopy); err != nil {
		return zero, err
	}
	created, err := c.create(ctx, r.AttemptSource, desired)
	id := benchmarkIdentity(created)
	if err != nil || !stageResourceMatches(id, name, rustFSNamespace) ||
		!matchStorageCopyVolumePod(created, created, desired, rustFSNamespace, rustFSCopyOwner) {
		return zero, errors.Join(err, errRustFSCopy)
	}
	return id, nil
}

func (c client) awaitRustFSCopyWorkload(ctx context.Context, desired object, owner benchmarkResource,
	role string, limit time.Duration) (object, string, error) {
	var completed object
	var output string
	node := text(desired, "spec", "nodeSelector", "kubernetes.io/hostname")
	err := waitReadyWithin(ctx, limit, func(ctx context.Context) error {
		pod, err := c.get(ctx, "pod", rustFSNamespace, owner.Name, false)
		if err != nil {
			return err
		}
		expected, err := c.expectedCopyPodTopology(ctx, pod, desired, node)
		if err != nil {
			return err
		}
		if benchmarkIdentity(pod) != owner ||
			!matchStorageCopyVolumePod(pod, pod, expected, rustFSNamespace, rustFSCopyOwner) ||
			text(pod, "status", "phase") == "Failed" {
			return errors.Join(errReadinessTerminal, errRustFSCopy)
		}
		if text(pod, "status", "phase") != "Succeeded" || text(pod, "spec", "nodeName") != node {
			return errRustFSCopy
		}
		statuses, _ := value(pod, "status", "containerStatuses").([]any)
		if len(statuses) != 1 {
			return errors.Join(errReadinessTerminal, errRustFSCopy)
		}
		status, _ := statuses[0].(object)
		if text(status, "name") != role || text(status, "imageID") != fleetDMMySQLImage ||
			value(status, "restartCount") != float64(0) ||
			value(status, "state", "terminated", "exitCode") != float64(0) {
			return errors.Join(errReadinessTerminal, errRustFSCopy)
		}
		raw, err := c.kubectl(ctx, nil, "logs", owner.Name, "--namespace="+rustFSNamespace, "--container="+role)
		if err != nil {
			return err
		}
		completed, output = pod, string(raw)
		return nil
	})
	return completed, output, err
}

func rustFSCopyDigest(log string) (string, error) {
	digest, ok := strings.CutPrefix(strings.TrimSuffix(log, "\n"), "RUSTFS_COPY=VERIFIED checksum=")
	if !ok || !retentionDigest.MatchString(digest) {
		return "", errRustFSCopy
	}
	return digest, nil
}
