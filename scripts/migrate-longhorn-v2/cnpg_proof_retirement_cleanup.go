package main

import (
	"context"
	"errors"
)

func (r cnpgProofRetirement) removeIsolatedRuntime(ctx context.Context, policies []object) error {
	if err := r.verifyStorageRemoved(ctx); err != nil {
		return err
	}
	id := r.scope.record.RestoreReceipt.Cluster
	cluster, err := r.c.get(ctx, "clusters.postgresql.cnpg.io", id.Namespace, id.Name, true)
	if err != nil {
		return err
	}
	if cluster != nil {
		if !recoveredNativeObject(cluster, "postgresql.cnpg.io/v1", "Cluster", id.Namespace) ||
			benchmarkIdentity(cluster) != id || !cnpgProofHibernated(cluster) {
			return errCNPGProofRetirementStorage
		}
		if err := r.guardRetireWrite(ctx); err != nil {
			return err
		}
		path := "/apis/postgresql.cnpg.io/v1/namespaces/" + id.Namespace + "/clusters/" + id.Name
		if err := r.c.deleteObserved(ctx, r.progress.Source, path, cluster); err != nil {
			return err
		}
	}
	if err := waitReady(ctx, func(ctx context.Context) error {
		return r.verifyRuntimeAbsent(ctx)
	}); err != nil {
		return err
	}
	for _, policy := range policies {
		if err := r.removeProofRetirementFence(ctx, policy); err != nil {
			return err
		}
	}
	return nil
}

func (r cnpgProofRetirement) removeProofRetirementFence(ctx context.Context, desired object) error {
	name := text(desired, "metadata", "name")
	receipt := r.progress.Fences[name]
	policy, err := r.c.get(ctx, reclaimPolicyKind, "", name, true)
	if err != nil {
		return err
	}
	binding, err := r.c.get(ctx, reclaimBindingKind, "", name, true)
	if err != nil {
		return err
	}
	if policy == nil && binding == nil {
		return nil
	}
	if !matchesOwnedBenchmarkPolicy(policy, desired, receipt.PolicyUID) {
		return errCNPGProofRetirementJournal
	}
	const admissionAPI = "/apis/admissionregistration.k8s.io/v1/"
	if binding != nil {
		if !matchesOwnedBenchmarkFence(policy, binding, desired, receipt) {
			return errCNPGProofRetirementJournal
		}
		if err := r.guardRetireWrite(ctx); err != nil {
			return err
		}
		if err := r.c.deleteObserved(ctx, r.progress.Source, admissionAPI+"validatingadmissionpolicybindings/"+name, binding); err != nil {
			return err
		}
		if err := waitReady(ctx, func(ctx context.Context) error {
			return r.requireRemoved(ctx, reclaimBindingKind, "", name)
		}); err != nil {
			return err
		}
	}
	if err := r.verifyRuntimeAbsent(ctx); err != nil {
		return err
	}
	if err := r.guardRetireWrite(ctx); err != nil {
		return err
	}
	if err := r.c.deleteObserved(ctx, r.progress.Source, admissionAPI+"validatingadmissionpolicies/"+name, policy); err != nil {
		return err
	}
	return waitReady(ctx, func(ctx context.Context) error {
		return r.requireRemoved(ctx, reclaimPolicyKind, "", name)
	})
}

func (r cnpgProofRetirement) requireRemoved(ctx context.Context, kind, ns, name string) error {
	o, err := r.c.get(ctx, kind, ns, name, true)
	if err != nil || o != nil {
		return errors.Join(err, errCNPGProofRetirementStorage)
	}
	return nil
}

func (r cnpgProofRetirement) verifyRuntimeAbsent(ctx context.Context) error {
	id := r.scope.record.RestoreReceipt.Cluster
	return errors.Join(r.requireRemoved(ctx, "clusters.postgresql.cnpg.io", id.Namespace, id.Name), r.verifyStorageRemoved(ctx))
}

func (r cnpgProofRetirement) verifyComplete(ctx context.Context, source string) error {
	if r.progress.Phase != cnpgProofRetirementComplete {
		return errCNPGProofRetirementJournal
	}
	if err := r.verifyRuntimeAbsent(ctx); err != nil {
		return err
	}
	for name := range r.progress.Fences {
		if err := errors.Join(r.requireRemoved(ctx, reclaimPolicyKind, "", name), r.requireRemoved(ctx, reclaimBindingKind, "", name)); err != nil {
			return err
		}
	}
	if err := readCNPGProofRetirementArchive(ctx, r.c, r.scope.record); err != nil {
		return err
	}
	return r.checkProof(ctx, source)
}
