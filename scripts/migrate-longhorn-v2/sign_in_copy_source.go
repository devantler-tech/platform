package main

import (
	"context"
	"errors"
	"regexp"
	"slices"
)

const (
	signInCopyNamespace = "codex-engineer"
	signInCopyOriginal  = "sign-in"
	signInCopyTarget    = "sign-in-v2"
	signInCopySize      = "1Gi"
	signInCopyBytes     = "1073741824"
)

var errSignInCopyQuiescence = errors.New("the Codex sign-in claims have an unverified or active consumer")

var errSignInCopySource = errors.New("the retained, detached Codex sign-in source cannot be proven")

var signInGenerationPattern = regexp.MustCompile(`^[1-9][0-9]{0,18}$`)

func signInCopyGeneration(cron object) (string, error) {
	var matching int
	generation := ""
	containers, _ := value(cron, "spec", "jobTemplate", "spec", "template", "spec", "containers").([]any)
	for _, raw := range containers {
		container, _ := raw.(object)
		if text(container, "name") != "run" {
			continue
		}
		if text(container, "image") != signInCopyImage {
			return "", errSignInCopyQuiescence
		}
		env, _ := value(container, "env").([]any)
		for _, raw := range env {
			entry, _ := raw.(object)
			if text(entry, "name") == "SIGN_IN_GENERATION" {
				matching++
				generation = text(entry, "value")
				if value(entry, "valueFrom") != nil {
					return "", errSignInCopyQuiescence
				}
			}
		}
	}
	if matching != 1 || !signInGenerationPattern.MatchString(generation) {
		return "", errSignInCopyQuiescence
	}
	return generation, nil
}

func observeSignInCopySource(ctx context.Context, c client, digest string) (benchmarkResource, error) {
	target := retentionTarget{namespace: signInCopyNamespace, claim: signInCopyOriginal, digest: digest}
	pv, err := c.observeRetainedSource(ctx, target)
	if err != nil {
		return benchmarkResource{}, errSignInCopySource
	}
	name := text(pv, "metadata", "name")
	claim, err := c.get(ctx, "persistentvolumeclaim", target.namespace, target.claim, false)
	if err != nil {
		return benchmarkResource{}, err
	}
	volume, err := c.get(ctx, "volumes.longhorn.io", "longhorn-system", name, false)
	if err != nil {
		return benchmarkResource{}, err
	}
	tickets, err := c.get(ctx, "volumeattachments.longhorn.io", "longhorn-system", name, false)
	if err != nil {
		return benchmarkResource{}, err
	}
	csi, err := c.list(ctx, "volumeattachments.storage.k8s.io", "")
	if err != nil {
		return benchmarkResource{}, err
	}
	if !verifySignInCopyStorage(claim, pv, volume, tickets, csi) {
		return benchmarkResource{}, errSignInCopySource
	}
	current, err := c.observeRetainedSource(ctx, target)
	if err != nil || benchmarkIdentity(current) != benchmarkIdentity(pv) ||
		text(current, "spec", "persistentVolumeReclaimPolicy") != "Retain" {
		return benchmarkResource{}, errSignInCopySource
	}
	return benchmarkIdentity(pv), nil
}

func verifySignInCopyStorage(claim, pv, volume, tickets object, csi []object) bool {
	name := text(pv, "metadata", "name")
	if !recoveredNativeObject(claim, "v1", "PersistentVolumeClaim", signInCopyNamespace) ||
		text(claim, "metadata", "name") != signInCopyOriginal ||
		text(claim, "metadata", "labels", "velero.io/exclude-from-backup") != "true" ||
		text(claim, "spec", "volumeName") != name || text(claim, "status", "phase") != "Bound" ||
		text(claim, "spec", "storageClassName") != "longhorn-wffc" ||
		text(claim, "status", "capacity", "storage") != signInCopySize || !providerRWOFilesystem(claim) ||
		!recoveredNativeObject(pv, "v1", "PersistentVolume", "") ||
		text(pv, "spec", "capacity", "storage") != signInCopySize ||
		text(pv, "spec", "claimRef", "uid") != text(claim, "metadata", "uid") ||
		text(pv, "spec", "persistentVolumeReclaimPolicy") != "Retain" || !providerRWOFilesystem(pv) {
		return false
	}
	if !recoveredNativeObject(volume, "longhorn.io/v1beta2", "Volume", "longhorn-system") ||
		text(volume, "metadata", "name") != name || text(volume, "spec", "dataEngine") != "v1" ||
		text(volume, "spec", "size") != signInCopyBytes || value(volume, "spec", "encrypted") != false ||
		verifyBenchmarkDetachedBackendState(volume) != nil ||
		!recoveredNativeObject(tickets, "longhorn.io/v1beta2", "VolumeAttachment", "longhorn-system") ||
		text(tickets, "metadata", "name") != name || text(tickets, "spec", "volume") != name ||
		!absentOrEmptyMap(value(tickets, "spec", "attachmentTickets")) ||
		!absentOrEmptyMap(value(tickets, "status", "attachmentTicketStatuses")) ||
		!recoveredStorageInventory(csi, "storage.k8s.io/v1", "VolumeAttachment", "") {
		return false
	}
	return !slices.ContainsFunc(csi, func(attachment object) bool {
		return text(attachment, "spec", "source", "persistentVolumeName") == name ||
			text(attachment, "spec", "source", "inlineVolumeSpec", "csi", "volumeHandle") == name
	})
}

func observeSignInCopyQuiescence(ctx context.Context, c client) error {
	return observeSignInCopyQuiescenceExcept(ctx, c, benchmarkResource{})
}

func observeSignInCopyQuiescenceExcept(ctx context.Context, c client, copyPod benchmarkResource) error {
	crons, err := c.list(ctx, "cronjobs", signInCopyNamespace)
	if err != nil {
		return err
	}
	jobs, err := c.list(ctx, "jobs", signInCopyNamespace)
	if err != nil {
		return err
	}
	pods, err := c.list(ctx, "pods", signInCopyNamespace)
	if err != nil {
		return err
	}
	if copyPod != (benchmarkResource{}) {
		pods = slices.DeleteFunc(pods, func(pod object) bool {
			return benchmarkIdentity(pod) == copyPod && text(pod, "kind") == "Pod"
		})
	}
	return verifySignInCopyQuiescence(crons, jobs, pods)
}

func verifySignInCopyQuiescence(crons, jobs, pods []object) error {
	foundSource := false
	for _, cron := range crons {
		spec := valueObject(cron, "spec", "jobTemplate", "spec", "template", "spec")
		if !mountsSignInCopyClaim(spec, signInCopyOriginal) && !mountsSignInCopyClaim(spec, signInCopyTarget) {
			continue
		}
		if foundSource || !recoveredNativeObject(cron, "batch/v1", "CronJob", signInCopyNamespace) ||
			text(cron, "metadata", "name") != signInCopyNamespace || value(cron, "spec", "suspend") != true ||
			!absentOrEmptyArray(value(cron, "status", "active")) ||
			!mountsSignInCopyClaim(spec, signInCopyOriginal) || mountsSignInCopyClaim(spec, signInCopyTarget) {
			return errSignInCopyQuiescence
		}
		foundSource = true
	}
	if !foundSource {
		return errSignInCopyQuiescence
	}
	for _, job := range jobs {
		spec := valueObject(job, "spec", "template", "spec")
		if !mountsSignInCopyClaim(spec, signInCopyOriginal) && !mountsSignInCopyClaim(spec, signInCopyTarget) {
			continue
		}
		if !recoveredNativeObject(job, "batch/v1", "Job", signInCopyNamespace) || !terminalSignInJob(job) ||
			!absentOrZero(value(job, "status", "active")) || !absentOrZero(value(job, "status", "terminating")) {
			return errSignInCopyQuiescence
		}
	}
	for _, pod := range pods {
		spec := valueObject(pod, "spec")
		if !mountsSignInCopyClaim(spec, signInCopyOriginal) && !mountsSignInCopyClaim(spec, signInCopyTarget) {
			continue
		}
		if !recoveredNativeObject(pod, "v1", "Pod", signInCopyNamespace) ||
			!slices.Contains([]string{"Succeeded", "Failed"}, text(pod, "status", "phase")) {
			return errSignInCopyQuiescence
		}
	}
	return nil
}

func mountsSignInCopyClaim(spec object, claim string) bool {
	volumes, _ := value(spec, "volumes").([]any)
	return slices.ContainsFunc(volumes, func(raw any) bool {
		volume, _ := raw.(object)
		return text(volume, "persistentVolumeClaim", "claimName") == claim
	})
}

func terminalSignInJob(job object) bool {
	conditions, _ := value(job, "status", "conditions").([]any)
	terminal := 0
	for _, raw := range conditions {
		condition, _ := raw.(object)
		kind := text(condition, "type")
		if (kind == "Complete" || kind == "Failed") && text(condition, "status") == "True" {
			terminal++
		}
	}
	return terminal == 1
}

func absentOrZero(raw any) bool {
	number, ok := nativeObservationUint(raw)
	return raw == nil || ok && number == 0
}
