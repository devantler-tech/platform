package main

import (
	"context"
	"time"
)

// A busy server can take the restored provider out of service for a moment after
// it was accepted. That is the only state a later step waits for.
const (
	fixtureIdentityWait        = 5 * time.Minute
	fixtureIdentityUnavailable = "identity-not-available"
)

type pairedFixtureIdentityStart struct {
	Binding    pairedRestoreBinding        `json:"binding"`
	Deployment pairedRestoreRevision       `json:"deployment"`
	PodUID     string                      `json:"podUid"`
	Guard      pairedFixtureGuardRoute     `json:"guard"`
	Transport  pairedFixtureGuardTransport `json:"guardTransport"`
	Policies   [2]string                   `json:"policyUids"`
}

var pairedIdentityWorkload = pairedFixtureWorkload{pairedIdentityServiceName, "customer-identity", "identity", "identity"}

func (k client) startPairedFixtureIdentity(run string, imported pairedFixtureImportReceipt, material pairedFixtureIdentityMaterial) (pairedFixtureIdentityStart, error) {
	binding := imported.Binding
	namespace := pairedRestoreNamespace + run
	if !digits.MatchString(run) || run != binding.Run || run != imported.Source.Run || !imported.Imported ||
		imported.IdentityMaterialSHA256 != material.digest() || !k.matchesPairedRestoreBinding(binding) ||
		!k.matchesFixtureGuardRoute(binding, imported.Guard) || !k.fixtureIdentityAbsent(run, namespace) {
		return pairedFixtureIdentityStart{}, refusal{"fixture-identity-start-binding"}
	}
	authority := pairedRestoreAuthority{
		NamespaceUID: binding.NamespaceUID, Policy: binding.Policy, Portal: binding.Portal, Identity: binding.Identity,
	}
	plan, err := k.planPairedFixtureIdentity(run, authority, imported.Guard.Address)
	if err != nil {
		return pairedFixtureIdentityStart{}, err
	}
	if err := k.installFixtureIdentityInputs(binding, material); err != nil {
		return pairedFixtureIdentityStart{}, err
	}
	transport, err := k.installFixtureGuardTransport(binding, imported.Guard)
	if err != nil {
		return pairedFixtureIdentityStart{}, err
	}
	items := plan["items"].([]object)
	policies := items[:2]
	var policyUIDs [2]string
	for index, policy := range policies {
		policyUIDs[index], err = k.installHeldIdentityPolicy(binding, policy)
		if err != nil {
			return pairedFixtureIdentityStart{}, err
		}
	}
	// The Service was reserved by the import and must keep its exact identity.
	if !k.matchesPairedRestoreBinding(binding) || !k.matchesFixtureGuardRoute(binding, imported.Guard) ||
		!k.matchesFixtureGuardTransport(binding, transport) ||
		!k.fixtureIdentityAbsent(run, namespace) {
		return pairedFixtureIdentityStart{}, refusal{"fixture-identity-before-start"}
	}
	deployment, err := k.create(items[3])
	revision := pairedRestoreRevision{UID: str(deployment, "metadata", "uid"), Generation: 1}
	if err != nil || !pairedFixtureDeploymentMatches(deployment, items[3], binding, revision) {
		return pairedFixtureIdentityStart{}, refusal{"fixture-identity-deployment"}
	}
	if err := k.waitForHeldFixtureDeployment(binding, pairedIdentityWorkload, revision, deployment["spec"]); err != nil {
		return pairedFixtureIdentityStart{}, err
	}
	podSpec, _ := value(deployment, "spec", "template", "spec").(object)
	podUID, err := k.verifyHeldFixturePod(binding, pairedIdentityWorkload, revision, podSpec)
	if err != nil {
		return pairedFixtureIdentityStart{}, err
	}
	for index, policy := range policies {
		if !k.matchHeldFixturePolicy(binding, policy, policyUIDs[index]) {
			return pairedFixtureIdentityStart{}, refusal{"fixture-identity-policy-readback"}
		}
	}
	if !k.matchesPairedRestoreBinding(binding) {
		return pairedFixtureIdentityStart{}, refusal{"fixture-identity-post-ready-binding"}
	}
	if !k.matchesFixtureGuardRoute(binding, imported.Guard) {
		return pairedFixtureIdentityStart{}, refusal{"fixture-identity-post-ready-route"}
	}
	if !k.matchesFixtureGuardTransport(binding, transport) {
		return pairedFixtureIdentityStart{}, refusal{"fixture-identity-post-ready-transport"}
	}
	return pairedFixtureIdentityStart{
		Binding: binding, Deployment: revision, PodUID: podUID, Guard: imported.Guard, Transport: transport, Policies: policyUIDs,
	}, nil
}

func (k client) installFixtureIdentityInputs(binding pairedRestoreBinding, material pairedFixtureIdentityMaterial) error {
	namespace := pairedRestoreNamespace + binding.Run
	tls := pairedFixtureSecret(binding, namespace, pairedFixtureIdentityTLSSecret, "kubernetes.io/tls", map[string]string{
		"tls.crt": material.certificate, "tls.key": material.privateKey,
	})
	master := pairedFixtureSecret(binding, namespace, pairedFixtureIdentityMasterSecret, "Opaque", map[string]string{"masterkey": material.master})
	for _, expected := range []object{tls, master} {
		if !k.matchesPairedRestoreBinding(binding) || !k.fixtureIdentityAbsent(binding.Run, namespace) {
			return refusal{"fixture-identity-secret-hold"}
		}
		if _, err := k.installHeldFixtureSecret(binding, pairedIdentityWorkload, expected); err != nil {
			return err
		}
	}
	return nil
}

func (k client) installHeldIdentityPolicy(binding pairedRestoreBinding, expected object) (string, error) {
	namespace := pairedRestoreNamespace + binding.Run
	if !k.matchesPairedRestoreBinding(binding) || !k.fixtureIdentityAbsent(binding.Run, namespace) {
		return "", refusal{"fixture-identity-policy-hold"}
	}
	return k.installHeldFixturePolicy(binding, pairedIdentityWorkload, expected)
}

func (k client) matchesFixtureIdentity(identity pairedFixtureIdentityStart) bool {
	return k.checkFixtureIdentity(identity) == nil
}

// checkFixtureIdentity repeats the whole check while the provider is only
// unavailable, so what it accepts was all true in one pass. Any other
// difference refuses at once.
func (k client) checkFixtureIdentity(identity pairedFixtureIdentityStart) error {
	ctx, cancel := context.WithTimeout(k.ctx, fixtureIdentityWait)
	defer cancel()
	k.ctx = ctx
	unavailable := refusal{fixtureIdentityUnavailable}
	err := k.observeFixtureIdentity(identity)
	for err == unavailable {
		if k.pause() != nil {
			return unavailable
		}
		err = k.observeFixtureIdentity(identity)
		// Reads that the deadline cut off say nothing about the provider.
		if err != nil && ctx.Err() != nil {
			return unavailable
		}
	}
	return err
}

func (k client) observeFixtureIdentity(identity pairedFixtureIdentityStart) error {
	binding := identity.Binding
	authority := pairedRestoreAuthority{
		NamespaceUID: binding.NamespaceUID, Policy: binding.Policy, Portal: binding.Portal, Identity: binding.Identity,
	}
	if err := k.checkFixtureGuardRoute(binding, identity.Guard); err != nil {
		return err
	}
	if err := k.checkFixtureGuardTransport(binding, identity.Transport); err != nil {
		return err
	}
	if identity.Deployment.Generation != 1 {
		return refusal{"identity-generation"}
	}
	plan, err := k.planPairedFixtureIdentity(binding.Run, authority, identity.Guard.Address)
	if err != nil {
		return refusal{"identity-plan"}.because(err)
	}
	items := plan["items"].([]object)
	for index, policy := range items[:2] {
		if !k.matchHeldFixturePolicy(binding, policy, identity.Policies[index]) {
			return refusal{"identity-policy"}
		}
	}
	namespace := pairedRestoreNamespace + binding.Run
	live, err := k.get(namespace, "deployments.apps", pairedIdentityServiceName)
	if err != nil || !pairedFixtureDeploymentMatches(live, items[3], binding, identity.Deployment) {
		return refuseObject("identity-deployment", err)
	}
	if !fixtureDeploymentAvailable(live, identity.Deployment) {
		return refusal{fixtureIdentityUnavailable}
	}
	spec, _ := value(live, "spec", "template", "spec").(object)
	podUID, err := k.verifyHeldFixturePod(binding, pairedIdentityWorkload, identity.Deployment, spec)
	if err != nil {
		return err
	}
	if podUID != identity.PodUID {
		return refusal{"identity-pod-changed"}
	}
	return nil
}
