package main

import (
	"encoding/json"
	"os"
)

type pairedFixtureGuardStart struct {
	Binding         pairedRestoreBinding    `json:"binding"`
	Route           pairedFixtureGuardRoute `json:"route"`
	Deployment      pairedRestoreRevision   `json:"deployment"`
	PodUID          string                  `json:"podUid"`
	ReaderSecretUID string                  `json:"readerSecretUid"`
	Policies        [3]string               `json:"policyUids"`
}

func (k client) startPairedFixtureGuard(run string, input pairedFixtureIdentityInput, root *os.Root) (pairedFixtureGuardStart, error) {
	binding, identity, image := input.Import.Binding, input.Identity, input.Import.Source.Image
	if !digits.MatchString(run) || run != binding.Run || run != input.Import.Source.Run || !input.Import.Imported ||
		binding != identity.Binding || input.Import.Guard != identity.Guard || !pairedReplayImage.MatchString(image) {
		return pairedFixtureGuardStart{}, refusal{"fixture-guard-binding"}
	}
	secret, err := readFixtureGuardReaderSecret(root, input.Import)
	if err != nil {
		return pairedFixtureGuardStart{}, err
	}
	namespace := pairedRestoreNamespace + run
	heldWithoutGuard := func() bool {
		pods, err := k.fixtureWorkloadPods(run, namespace, pairedGuardWorkload.component)
		return err == nil && len(pods) == 0 && k.matchesPairedRestoreBinding(binding) &&
			k.matchesFixtureGuardRoute(binding, identity.Guard) && k.matchesFixtureGuardTransport(binding, identity.Transport)
	}
	if !heldWithoutGuard() || !k.matchesFixtureIdentity(identity) {
		return pairedFixtureGuardStart{}, refusal{"fixture-guard-provider-binding"}
	}
	readerUID, err := k.installHeldFixtureSecret(binding, pairedGuardWorkload, secret)
	if err != nil {
		return pairedFixtureGuardStart{}, err
	}
	policies := pairedFixtureGuardPolicies(run, namespace)
	var policyUIDs [3]string
	for index, policy := range policies {
		if !heldWithoutGuard() {
			return pairedFixtureGuardStart{}, refusal{"fixture-guard-policy-hold"}
		}
		policyUIDs[index], err = k.installHeldFixturePolicy(binding, pairedGuardWorkload, policy)
		if err != nil {
			return pairedFixtureGuardStart{}, err
		}
	}
	readyInputs := func() bool {
		if !k.matchesFixtureIdentity(identity) || !k.matchHeldFixtureSecret(binding, secret, readerUID) {
			return false
		}
		for index, policy := range policies {
			if !k.matchHeldFixturePolicy(binding, policy, policyUIDs[index]) {
				return false
			}
		}
		return k.matchesPairedRestoreBinding(binding)
	}
	if !heldWithoutGuard() || !readyInputs() {
		return pairedFixtureGuardStart{}, refusal{"fixture-guard-before-start"}
	}
	expected := pairedFixtureGuardDeployment(run, namespace, image)
	deployment, err := k.create(expected)
	revision := pairedRestoreRevision{UID: str(deployment, "metadata", "uid"), Generation: 1}
	if err != nil || !pairedFixtureDeploymentMatches(deployment, expected, binding, revision) {
		return pairedFixtureGuardStart{}, refusal{"fixture-guard-deployment"}
	}
	if err := k.waitForHeldFixtureDeployment(binding, pairedGuardWorkload, revision, deployment["spec"]); err != nil {
		return pairedFixtureGuardStart{}, err
	}
	spec, _ := value(deployment, "spec", "template", "spec").(object)
	podUID, err := k.verifyHeldFixturePod(binding, pairedGuardWorkload, revision, spec)
	if err != nil || !readyInputs() || !distinctPairedResourceUIDs(binding.NamespaceUID, binding.Policy.UID,
		binding.IdentityService.UID, binding.PortalService.UID, identity.Deployment.UID, identity.PodUID, identity.Guard.Service.UID,
		identity.Transport.ServingUID, identity.Transport.TrustUID, identity.Policies[0], identity.Policies[1],
		readerUID, policyUIDs[0], policyUIDs[1], policyUIDs[2], revision.UID, podUID) {
		return pairedFixtureGuardStart{}, refusal{"fixture-guard-ready-binding"}
	}
	return pairedFixtureGuardStart{
		Binding: binding, Route: identity.Guard, Deployment: revision, PodUID: podUID, ReaderSecretUID: readerUID, Policies: policyUIDs,
	}, nil
}

func readFixtureGuardReaderSecret(root *os.Root, imported pairedFixtureImportReceipt) (object, error) {
	authorities, ca, err := readFixtureGuardInputs(root, imported)
	if err != nil {
		return nil, err
	}
	return fixtureGuardReaderSecret(imported.Binding, authorities.Reader, ca)
}

func readFixtureGuardInputs(root *os.Root, imported pairedFixtureImportReceipt) (pairedFixtureGuardAuthorities, string, error) {
	binding := imported.Binding
	material, err := readPairedFixtureIdentityMaterial(root, binding.Run)
	if err != nil || imported.IdentityMaterialSHA256 != material.digest() {
		return pairedFixtureGuardAuthorities{}, "", refusal{"fixture-guard-provider-trust"}
	}
	users, err := readPairedFixtureArchiveUsers(root, imported.Source)
	if err != nil {
		return pairedFixtureGuardAuthorities{}, "", err
	}
	authorities, err := readPairedFixtureGuard(root, users, imported.Source.GuardSHA256)
	if err != nil {
		return pairedFixtureGuardAuthorities{}, "", err
	}
	return authorities, material.ca, nil
}

func fixtureGuardReaderSecret(binding pairedRestoreBinding, authority pairedFixtureGuardReader, ca string) (object, error) {
	reader, err := json.Marshal(authority)
	if err != nil {
		return nil, refusal{"fixture-guard-reader-projection"}
	}
	return pairedFixtureSecret(binding, pairedRestoreNamespace+binding.Run, pairedFixtureGuardReaderSecret, "Opaque", map[string]string{
		"reader.json": string(reader), "provider-ca.crt": ca,
	}), nil
}
