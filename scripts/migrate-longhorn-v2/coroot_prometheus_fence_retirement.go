package main

import (
	"context"
	"errors"
)

func (c client) removeCorootPrometheusFence(ctx context.Context, source string, desired object, receipt benchmarkFenceReceipt, refused error) error {
	const policyKind = "validatingadmissionpolicy.admissionregistration.k8s.io"
	const bindingKind = "validatingadmissionpolicybinding.admissionregistration.k8s.io"
	const api = "/apis/admissionregistration.k8s.io/v1/"
	name := text(desired, "metadata", "name")
	policy, err := c.get(ctx, policyKind, "", name, true)
	if err != nil {
		return err
	}
	bindings, err := c.list(ctx, "validatingadmissionpolicybindings.admissionregistration.k8s.io", "")
	if err != nil || !recoveredStorageInventory(bindings, "admissionregistration.k8s.io/v1", "ValidatingAdmissionPolicyBinding", "") {
		return errors.Join(err, refused)
	}
	var ownedBinding object
	for _, binding := range bindings {
		if text(binding, "metadata", "name") != name && text(binding, "spec", "policyName") != name {
			continue
		}
		if ownedBinding != nil || !matchesOwnedBenchmarkFence(policy, binding, desired, receipt) {
			return refused
		}
		ownedBinding = binding
	}
	if policy == nil {
		return nil
	}
	if !matchesOwnedBenchmarkPolicy(policy, desired, receipt.PolicyUID) {
		return refused
	}
	if ownedBinding != nil {
		if err := removeScratch(ctx, c, source, bindingKind, "", api+"validatingadmissionpolicybindings/"+name, ownedBinding); err != nil {
			return err
		}
	}
	return removeScratch(ctx, c, source, policyKind, "", api+"validatingadmissionpolicies/"+name, policy)
}
