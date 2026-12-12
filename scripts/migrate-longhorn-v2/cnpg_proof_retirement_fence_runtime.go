package main

import (
	"context"
	"maps"
	"net/http"
	"net/netip"
	"net/url"
	"os"

	"github.com/devantler-tech/platform/internal/namespaceinventory"
)

func (r *cnpgProofRetirement) installProofRetirementFence(ctx context.Context, desired object) error {
	name := text(desired, "metadata", "name")
	if r.progress.Phase != cnpgProofHibernationRequested || r.progress.FencePending != "" || !cnpgProofFenceName(r.scope, name) {
		return errCNPGProofRetirementJournal
	}
	receipt := r.progress.Fences[name]
	policy, err := r.c.get(ctx, reclaimPolicyKind, "", name, true)
	if err != nil {
		return err
	}
	if receipt.PolicyUID == "" {
		if policy != nil {
			return errCNPGProofRetirementJournal
		}
		if err := r.fenceCreateIntent(ctx, "policy/"+name); err != nil {
			return err
		}
		policy, err = r.c.create(ctx, r.progress.Source, desired)
		receipt.PolicyUID = text(policy, "metadata", "uid")
		if err != nil || !matchesOwnedBenchmarkPolicy(policy, desired, receipt.PolicyUID) {
			return errCNPGProofRetirementJournal
		}
		if err := r.finishFenceCreate(ctx, name, receipt); err != nil {
			return err
		}
	}
	if !matchesOwnedBenchmarkPolicy(policy, desired, receipt.PolicyUID) {
		return errCNPGProofRetirementJournal
	}
	binding, err := r.c.get(ctx, reclaimBindingKind, "", name, true)
	if err != nil {
		return err
	}
	if receipt.BindingUID == "" {
		if binding != nil {
			return errCNPGProofRetirementJournal
		}
		if err := r.fenceCreateIntent(ctx, "binding/"+name); err != nil {
			return err
		}
		binding, err = r.c.create(ctx, r.progress.Source, benchmarkDenyBinding(name, receipt.PolicyUID))
		receipt.BindingUID = text(binding, "metadata", "uid")
		if err != nil || !matchesOwnedBenchmarkFence(policy, binding, desired, receipt) {
			return errCNPGProofRetirementJournal
		}
		if err := r.finishFenceCreate(ctx, name, receipt); err != nil {
			return err
		}
	}
	_, err = observeBenchmarkReferenceFence(ctx, r.c, desired, receipt)
	return err
}

func (r *cnpgProofRetirement) fenceCreateIntent(ctx context.Context, intent string) error {
	cm, err := r.guard(ctx)
	if err != nil || r.progress.Phase != cnpgProofHibernationRequested || r.progress.FencePending != "" {
		return errCNPGProofRetirementJournal
	}
	next := r.progress
	next.FencePending = intent
	return r.writeProgress(ctx, cm, next)
}

func (r *cnpgProofRetirement) finishFenceCreate(ctx context.Context, name string, receipt benchmarkFenceReceipt) error {
	cm, err := r.guard(ctx)
	before := r.progress.Fences[name]
	policyCreated := r.progress.FencePending == "policy/"+name && before == (benchmarkFenceReceipt{}) &&
		receipt.PolicyUID != "" && receipt.BindingUID == ""
	bindingCreated := r.progress.FencePending == "binding/"+name && before.PolicyUID != "" &&
		before.BindingUID == "" && receipt.PolicyUID == before.PolicyUID && receipt.BindingUID != ""
	if err != nil || (!policyCreated && !bindingCreated) {
		return errCNPGProofRetirementJournal
	}
	next := r.progress
	next.FencePending, next.Fences = "", maps.Clone(r.progress.Fences)
	if next.Fences == nil {
		next.Fences = map[string]benchmarkFenceReceipt{}
	}
	next.Fences[name] = receipt
	return r.writeProgress(ctx, cm, next)
}

func (r cnpgProofRetirement) proveProofRetirementFences(ctx context.Context, policies []object, storage cnpgProofRetirementStorage) (nativeRestoreFenceProof, error) {
	roster, err := observeBenchmarkAPIServers(ctx, r.c)
	if err != nil {
		return nativeRestoreFenceProof{}, err
	}
	proof := nativeRestoreFenceProof{roster: roster, epochs: map[string]benchmarkAdmissionEpoch{}}
	receipts := r.scope.record.RestoreReceipt
	load := func(ip netip.Addr) (*http.Client, *url.URL, error) {
		return namespaceinventory.LoadCNPGProofRetirementAdmissionClient(os.Getenv, ip, r.scope.record.Run, receipts.PV.Name, receipts.Claim.Name)
	}
	for i, policy := range policies {
		name := text(policy, "metadata", "name")
		probe := func(ctx context.Context, direct *http.Client, endpoint *url.URL) error {
			if i == 0 {
				return probeRetainedCSIReclaimPV(ctx, direct, endpoint, r.progress.Run, receipts.PV, storage.pv, policy)
			}
			return probeRetainedCSIReclaimClaim(ctx, direct, endpoint, r.progress.Run, receipts.PV.Name, receipts.Claim, storage.claim, policy)
		}
		epoch, err := proveReferenceFenceWithClient(ctx, r.c, r.progress.Source, policy, r.progress.Fences[name], roster, load, probe)
		if err != nil {
			return nativeRestoreFenceProof{}, err
		}
		proof.epochs[name] = epoch
	}
	return proof, r.rebindProofRetirementFences(ctx, policies, proof)
}

func (r cnpgProofRetirement) rebindProofRetirementFences(ctx context.Context, policies []object, proof nativeRestoreFenceProof) error {
	if len(policies) != 2 || len(proof.epochs) != 2 {
		return errCNPGProofRetirementStorage
	}
	for _, policy := range policies {
		name := text(policy, "metadata", "name")
		epoch, err := observeBenchmarkReferenceFence(ctx, r.c, policy, r.progress.Fences[name])
		if err != nil || epoch != proof.epochs[name] {
			return errCNPGProofRetirementStorage
		}
	}
	return rebindBenchmarkAPIServers(ctx, r.c, proof.roster)
}
