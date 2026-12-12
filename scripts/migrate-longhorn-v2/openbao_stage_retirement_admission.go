package main

import (
	"context"
	"net/http"
	"net/url"
	"time"
)

func (j *openBaoStageRetirementJournal) bindFences(ctx context.Context, policies []object) error {
	for index, desired := range policies {
		if _, err := j.current(ctx); err != nil {
			return err
		}
		name := text(desired, "metadata", "name")
		owner := j.receipt.Run + ":" + j.receipt.Source
		valueObject(desired, "metadata")["annotations"] = object{openBaoCopyFenceOwner: owner}
		prior := j.receipt.Admission[index]
		policy, err := j.client.get(ctx, keeperPolicyKind, "", name, true)
		if err != nil {
			return err
		}
		if prior.PolicyUID == "" {
			if policy != nil {
				return errOpenBaoProviderStorage
			}
			policy, err = j.client.create(ctx, j.source, desired)
		}
		policyUID := text(policy, "metadata", "uid")
		if err != nil || (prior.PolicyUID != "" && prior.PolicyUID != policyUID) ||
			!matchesOwnedBenchmarkPolicy(policy, desired, policyUID) || text(policy, "metadata", "annotations", openBaoCopyFenceOwner) != owner {
			return errOpenBaoProviderStorage
		}
		if prior.PolicyUID == "" {
			prior.PolicyUID = policyUID
			next := j.receipt
			next.Admission[index] = prior
			if err := j.advance(ctx, next); err != nil {
				return err
			}
		}
		binding, err := j.client.get(ctx, keeperBindingKind, "", name, true)
		if err != nil {
			return err
		}
		if prior.BindingUID == "" {
			if binding != nil {
				return errOpenBaoProviderStorage
			}
			intended := benchmarkDenyBinding(name, policyUID)
			valueObject(intended, "metadata")["annotations"] = object{openBaoCopyFenceOwner: owner}
			binding, err = j.client.create(ctx, j.source, intended)
		}
		receipt := benchmarkFenceReceipt{PolicyUID: policyUID, BindingUID: text(binding, "metadata", "uid")}
		if err != nil || (prior.BindingUID != "" && prior != receipt) ||
			!matchesOwnedBenchmarkFence(policy, binding, desired, receipt) ||
			text(binding, "metadata", "annotations", openBaoCopyFenceOwner) != owner {
			return errOpenBaoProviderStorage
		}
		if prior != receipt {
			next := j.receipt
			next.Admission[index] = receipt
			if err := j.advance(ctx, next); err != nil {
				return err
			}
		}
	}
	return nil
}

func (j openBaoStageRetirementJournal) proveFences(ctx context.Context, policies []object, observed nativeRestoreDetachedObservation) error {
	roster, err := observeBenchmarkAPIServers(ctx, j.client)
	if err != nil {
		return err
	}
	for index, policy := range policies {
		if err := waitReadyWithin(ctx, 75*time.Second, func(ctx context.Context) error {
			_, err := proveReferenceFenceForRoster(ctx, j.client, j.source, j.receipt.Progress.ArchiveRun,
				policy, j.receipt.Admission[index], roster, func(ctx context.Context, direct *http.Client, endpoint *url.URL) error {
					return probeOpenBaoRetirementFence(ctx, direct, endpoint, j.receipt.Progress, observed, policy, index)
				})
			return err
		}); err != nil {
			return err
		}
	}
	return rebindBenchmarkAPIServers(ctx, j.client, roster)
}

func (j openBaoStageRetirementJournal) removeFences(ctx context.Context, policies []object) error {
	for index, desired := range policies {
		name := text(desired, "metadata", "name")
		authority := j.receipt.Admission[index]
		policy, err := j.client.get(ctx, keeperPolicyKind, "", name, true)
		if err != nil {
			return err
		}
		binding, err := j.client.get(ctx, keeperBindingKind, "", name, true)
		if err != nil {
			return err
		}
		if policy == nil && binding == nil {
			continue
		}
		owner := j.receipt.Run + ":" + j.receipt.Source
		if !matchesOwnedBenchmarkPolicy(policy, desired, authority.PolicyUID) ||
			text(policy, "metadata", "annotations", openBaoCopyFenceOwner) != owner {
			return errOpenBaoProviderStorage
		}
		if binding != nil {
			if !matchesOwnedBenchmarkFence(policy, binding, desired, authority) ||
				text(binding, "metadata", "annotations", openBaoCopyFenceOwner) != owner {
				return errOpenBaoProviderStorage
			}
			if err := removeScratch(ctx, j.client, j.source, keeperBindingKind, "",
				keeperPolicyAPI+"validatingadmissionpolicybindings/"+name, binding); err != nil {
				return err
			}
		}
		if err := removeScratch(ctx, j.client, j.source, keeperPolicyKind, "",
			keeperPolicyAPI+"validatingadmissionpolicies/"+name, policy); err != nil {
			return err
		}
	}
	return nil
}
