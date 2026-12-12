package main

import (
	"context"
	"errors"
	"maps"
	"reflect"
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

func (c client) readRustFSDataCopy(ctx context.Context, r rustFSCopyRecord, desired object) (object, error) {
	var earliest time.Time
	if r.Phase == "copy-requested" {
		earliest = time.Unix(r.Exited, 0)
	}
	return c.readRustFSOwnedWorkload(ctx, desired, r.Copy, earliest)
}

func (c client) readRustFSCopyMarker(ctx context.Context, r rustFSCopyRecord, desired object) (object, error) {
	var earliest time.Time
	if r.Phase == "marker-requested" {
		start, err := time.Parse(time.RFC3339Nano, r.Original.StartedAt)
		if err != nil {
			return nil, errRustFSCopy
		}
		earliest = start.Truncate(time.Second)
	}
	return c.readRustFSOwnedWorkload(ctx, desired, r.Marker, earliest)
}

// A protected attempt may end after Kubernetes creates the Pod and before the
// journal saves its UID. The caller must have a durable intent for adoption.
func (c client) readRustFSOwnedWorkload(ctx context.Context, desired object, receipt benchmarkResource, earliest time.Time) (object, error) {
	name := text(desired, "metadata", "name")
	pod, err := c.get(ctx, "pod", rustFSNamespace, name, true)
	if err != nil || pod == nil {
		return pod, err
	}
	id := benchmarkIdentity(pod)
	if receipt == (benchmarkResource{}) {
		created, err := time.Parse(time.RFC3339Nano, text(pod, "metadata", "creationTimestamp"))
		if earliest.IsZero() || err != nil || created.Before(earliest) {
			return nil, errRustFSCopy
		}
	} else if id != receipt {
		return nil, errRustFSCopy
	}
	node := text(desired, "spec", "nodeSelector", "kubernetes.io/hostname")
	want, err := c.expectedCopyPodTopology(ctx, pod, desired, node)
	if err != nil {
		return nil, err
	}
	shape := pod
	if value(pod, "metadata", "deletionTimestamp") != nil {
		// Check the remaining shape without treating a deleting Pod as usable.
		shape = maps.Clone(pod)
		metadata := maps.Clone(valueObject(pod, "metadata"))
		delete(metadata, "deletionTimestamp")
		shape["metadata"] = metadata
	}
	if !stageResourceMatches(id, name, rustFSNamespace) ||
		!reflect.DeepEqual(value(pod, "spec", "nodeSelector"), value(desired, "spec", "nodeSelector")) ||
		!matchStorageCopyVolumePod(shape, pod, want, rustFSNamespace, rustFSCopyOwner) {
		return nil, errRustFSCopy
	}
	return pod, nil
}

func (c client) removeRustFSObservedWorkload(ctx context.Context, source string, pod object) error {
	id := benchmarkIdentity(pod)
	if value(pod, "metadata", "deletionTimestamp") != nil {
		// A prior attempt may have submitted the delete before timing out.
		return waitReadyWithin(ctx, 5*time.Minute, func(ctx context.Context) error {
			current, err := c.get(ctx, "pod", rustFSNamespace, id.Name, true)
			if err != nil || current == nil {
				return err
			}
			if benchmarkIdentity(current) != id {
				return errors.Join(errReadinessTerminal, errRustFSCopy)
			}
			return errRustFSCopy
		})
	}
	return removeScratch(ctx, c, source, "pod", rustFSNamespace,
		"/api/v1/namespaces/"+rustFSNamespace+"/pods/"+id.Name, pod)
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
		if role == "copy" {
			message := text(status, "state", "terminated", "message")
			if _, err := rustFSCopyDigest(message); err != nil {
				return errors.Join(errReadinessTerminal, err)
			}
			completed, output = pod, message
			return nil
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
	const receipt = "RUSTFS_COPY=VERIFIED checksum="
	lines := strings.Split(strings.TrimSuffix(log, "\n"), "\n")
	for _, line := range lines[:len(lines)-1] {
		if strings.HasPrefix(line, receipt) {
			return "", errRustFSCopy
		}
	}
	digest, ok := strings.CutPrefix(lines[len(lines)-1], receipt)
	if !ok || !retentionDigest.MatchString(digest) {
		return "", errRustFSCopy
	}
	return digest, nil
}
