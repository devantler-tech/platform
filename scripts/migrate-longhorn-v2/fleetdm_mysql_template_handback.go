package main

import (
	"context"
	"errors"
	"strings"
	"time"
)

const fleetDMTemplateHandbackOperation = "release-fleetdm-mysql-v2-template"

func authorizeFleetDMTemplateHandback(getenv func(string) string) (string, error) {
	raw := getenv("LONGHORN_V2_CONFIRM")
	run, exact := strings.CutPrefix(raw, fleetDMTemplateHandbackOperation+":")
	if !exact || !validCanonicalRunID(run) || run == getenv("GITHUB_RUN_ID") ||
		getenv("LONGHORN_V2_OPERATION") != fleetDMTemplateHandbackOperation || getenv("LONGHORN_V2_NODE") != "" ||
		getenv("LONGHORN_V2_DATABASE") != "" {
		return "", errFleetDMTemplateAdoption
	}
	return run, authorizeWorkflow(getenv, raw)
}

func fleetDMTemplateHandbackChanges(release object, record fleetDMTemplateAdoptionRecord) ([]object, error) {
	if !record.activeV2HelmRelease(release) || value(release, "metadata", "labels", fleetDMFluxReconcile) != nil {
		return nil, errFleetDMTemplateAdoption
	}
	if value(release, "metadata", "annotations", fleetDMPauseOwner) == nil &&
		value(release, "metadata", "annotations", fleetDMFluxReconcile) == nil {
		return nil, nil
	}
	if !record.ownsActiveV2HelmRelease(release) {
		return nil, errFleetDMTemplateAdoption
	}
	ownerPath := "/metadata/annotations/storage.platform.devantler.tech~1fleetdm-cutover-owner"
	holdPath := "/metadata/annotations/kustomize.toolkit.fluxcd.io~1reconcile"
	return []object{
		{"op": "test", "path": "/spec/values/mysql/primary/persistence/storageClass", "value": "longhorn-v2"},
		{"op": "test", "path": ownerPath, "value": record.Run + ":" + record.Source},
		{"op": "test", "path": holdPath, "value": "disabled"},
		{"op": "remove", "path": ownerPath},
		{"op": "remove", "path": holdPath},
	}, nil
}

func fleetDMTemplateGitOpsV2(render []byte) bool {
	docs, err := runtimePublicationDocuments(render)
	if err != nil {
		return false
	}
	count := 0
	for _, doc := range docs {
		if text(doc, "kind") != "HelmRelease" || text(doc, "metadata", "namespace") != fleetDMNamespace ||
			text(doc, "metadata", "name") != fleetDMNamespace {
			continue
		}
		count++
		if text(doc, "apiVersion") != "helm.toolkit.fluxcd.io/v2" ||
			text(doc, "spec", "values", "mysql", "primary", "persistence", "storageClass") != "longhorn-v2" ||
			value(doc, "metadata", "annotations", fleetDMFluxReconcile) != nil ||
			value(doc, "metadata", "labels", fleetDMFluxReconcile) != nil ||
			value(doc, "metadata", "annotations", fleetDMPauseOwner) != nil || !falseOrAbsent(value(doc, "spec", "suspend")) {
			return false
		}
	}
	return count == 1
}

func runFleetDMTemplateHandback(ctx context.Context, c client, source, digest, adoption string) error {
	if c.context != "admin@prod" || !validCanonicalRunID(adoption) || !validFleetDMAppliedDigest(digest) ||
		sourceCurrent(ctx, c.run, source) != nil {
		return errFleetDMTemplateAdoption
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	render, err := inventoryExecuteCommand(ctx, "kubectl", "kustomize", "k8s/providers/hetzner/infrastructure")
	if err != nil || !fleetDMTemplateGitOpsV2(render) {
		return errFleetDMTemplateAdoption
	}
	if err := c.verifyFleetDMResumeRelease(ctx, digest); err != nil {
		return err
	}
	cm, err := c.get(ctx, "configmap", fleetDMCutoverJournalNamespace, fleetDMTemplateAdoptionJournalName, false)
	if err != nil {
		return err
	}
	record, err := readFleetDMTemplateAdoptionRecord(cm)
	if err != nil || record.Phase != "template-active" || record.AttemptRun != adoption {
		return errFleetDMTemplateAdoption
	}
	finished, err := readFinishedMigrationRunAttempt(ctx, c, adoption, record.AttemptSource, true)
	if err != nil || finished.Conclusion != "success" ||
		finished.Path != ".github/workflows/prepare-longhorn-v2-node.yaml" {
		return errFleetDMTemplateAdoption
	}
	activation := temporaryV2Activation{c: c, source: source, owner: adoption, pools: c.inventoryPools}
	storage, err := activation.observeRecoveryStorage(ctx, nil)
	if err != nil {
		return err
	}
	release, err := verifyFleetDMTemplateHandbackLive(ctx, c, record, storage.Disks)
	if err != nil {
		return err
	}
	changes, err := fleetDMTemplateHandbackChanges(release, record)
	if err != nil || c.verifyFleetDMResumeRelease(ctx, digest) != nil || sourceCurrent(ctx, c.run, source) != nil {
		return errFleetDMTemplateAdoption
	}
	var writeErr error
	if len(changes) != 0 {
		writeErr = c.patch(ctx, "helmrelease", fleetDMNamespace, release, changes...)
	}
	err = waitReadyWithin(ctx, 3*time.Minute, func(ctx context.Context) error {
		current, err := verifyFleetDMTemplateHandbackLive(ctx, c, record, storage.Disks)
		if err != nil {
			return err
		}
		pending, err := fleetDMTemplateHandbackChanges(current, record)
		if err != nil || len(pending) != 0 {
			return errFleetDMTemplateAdoption
		}
		return c.verifyFleetDMResumeRelease(ctx, digest)
	})
	if err != nil {
		return errors.Join(err, writeErr, errFleetDMTemplateAdoption)
	}
	return sourceCurrent(ctx, c.run, source)
}

func verifyFleetDMTemplateHandbackLive(ctx context.Context, c client, r fleetDMTemplateAdoptionRecord, disks []cnpgRecoveryDiskBinding) (object, error) {
	desired, strategy, err := r.objects()
	if err != nil {
		return nil, err
	}
	current, err := readFleetDMTemplateObjects(ctx, c, r.Revision.Name)
	if err != nil || !r.matchesRollingTemplate(current, desired, strategy) || !r.activeV2HelmRelease(current.release) {
		return nil, errFleetDMTemplateAdoption
	}
	pv, volume, err := readQualifiedV2Attachment(ctx, c, current.claim, r.Serving.Node, fleetDMNamespace,
		fleetDMMySQLSize, fleetDMStageBytes, disks, errFleetDMTemplateAdoption)
	if err != nil || pv != r.PV || volume != r.Volume {
		return nil, errFleetDMTemplateAdoption
	}
	_, _, version := r.Serving.mysqlArtifact()
	identity, err := readFleetDMMySQLIdentityAtVersion(ctx, c, version)
	if err != nil || fleetDMMySQLIdentityDigest(identity) != r.MySQLIdentity {
		return nil, errFleetDMServingV2
	}
	return current.release, probeFleetDMApplication(ctx)
}
