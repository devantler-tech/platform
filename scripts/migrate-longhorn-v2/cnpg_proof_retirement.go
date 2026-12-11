package main

import (
	"context"
	"errors"
	"fmt"
)

func runCNPGProofRetirement(ctx context.Context, c client, target, digest, source, run string) error {
	if err := sourceCurrent(ctx, c.run, source); err != nil {
		return err
	}
	scope, err := readCNPGProofRetirementScope(ctx, c, target, run)
	if err != nil || scope.digest != digest {
		return errors.Join(err, errCNPGProofRetirementScope)
	}
	policies, err := cnpgProofRetirementFences(scope.record)
	if err != nil {
		return err
	}
	cm, _, err := readCNPGProofRetirementJournal(ctx, c, scope)
	if err != nil {
		return err
	}
	if cm == nil {
		if err := verifyCNPGProofBeforeHibernation(ctx, c, scope.record); err != nil {
			return err
		}
	}
	retirement, err := openCNPGProofRetirement(ctx, c, scope, source, run)
	if err != nil {
		return err
	}
	for retirement.progress.Phase != cnpgProofRetirementComplete {
		phase := retirement.progress.Phase
		if err := retirement.runPhase(ctx, policies); err != nil {
			return fmt.Errorf("proof retirement held at %s: %w", phase, err)
		}
	}
	return retirement.verifyComplete(ctx, source)
}

func verifyCNPGProofBeforeHibernation(ctx context.Context, c client, record cnpgProofRecord) error {
	if _, err := readCNPGProofRetirementStorage(ctx, c, record, "Retain"); err != nil {
		return err
	}
	snapshot, err := readRecoveredStorageSnapshot(ctx, c, record, nil)
	if err != nil || snapshot.binding.Cluster != record.RestoreReceipt.Cluster ||
		snapshot.binding.Pod != record.RestoreReceipt.Consumer || snapshot.binding.Claim != record.RestoreReceipt.Claim ||
		snapshot.binding.PV != record.RestoreReceipt.PV || snapshot.binding.Volume != record.RestoreReceipt.Volume ||
		value(snapshot.cluster, "metadata", "annotations", cnpgHibernationAnnotation) != nil {
		return errors.Join(err, errCNPGProofRetirementStorage)
	}
	return nil
}

func (r *cnpgProofRetirement) runPhase(ctx context.Context, policies []object) error {
	switch r.progress.Phase {
	case cnpgProofHibernationRequested:
		return r.hibernateAndFence(ctx, policies)
	case cnpgProofFencesBound:
		return r.advancePhase(ctx, cnpgProofReclaimRequested)
	case cnpgProofReclaimRequested:
		return r.prepareCSIReclaim(ctx, policies)
	case cnpgProofStorageRemovalRequested:
		if err := r.removeIsolatedClaim(ctx, policies); err != nil {
			return err
		}
		return r.advancePhase(ctx, cnpgProofStorageRemoved)
	case cnpgProofStorageRemoved:
		if err := r.removeIsolatedRuntime(ctx, policies); err != nil {
			return err
		}
		return r.advancePhase(ctx, cnpgProofRetirementComplete)
	default:
		return errCNPGProofRetirementJournal
	}
}

func (r *cnpgProofRetirement) advancePhase(ctx context.Context, phase string) error {
	next := r.progress
	next.Phase = phase
	return r.advance(ctx, next)
}

func (r *cnpgProofRetirement) hibernateAndFence(ctx context.Context, policies []object) error {
	record := r.scope.record
	storage, err := readCNPGProofRetirementStorage(ctx, r.c, record, "Retain")
	if err != nil {
		return err
	}
	changes, err := cnpgProofHibernationPatch(record, storage.cluster)
	if err != nil {
		return err
	}
	if len(changes) > 0 {
		if err := verifyCNPGProofBeforeHibernation(ctx, r.c, record); err != nil {
			return err
		}
		if err := r.guardRetireWrite(ctx); err != nil {
			return err
		}
		if err := r.c.patch(ctx, "clusters.postgresql.cnpg.io", record.RestoreReceipt.Cluster.Namespace, storage.cluster, changes...); err != nil {
			return err
		}
	}
	if err := waitReady(ctx, func(ctx context.Context) error {
		_, err := readDetachedCNPGProof(ctx, r.c, record, "Retain")
		return err
	}); err != nil {
		return err
	}
	for _, policy := range policies {
		if err := r.installProofRetirementFence(ctx, policy); err != nil {
			return err
		}
	}
	return r.advancePhase(ctx, cnpgProofFencesBound)
}

func (r cnpgProofRetirement) guardRetireWrite(ctx context.Context) error {
	if err := readCNPGProofRetirementArchive(ctx, r.c, r.scope.record); err != nil {
		return err
	}
	_, err := r.guard(ctx)
	return err
}
