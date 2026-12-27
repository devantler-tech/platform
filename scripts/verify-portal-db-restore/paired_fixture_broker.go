package main

import "os"

const (
	pairedFixtureBrokerImage           = "ghcr.io/devantler-tech/platform-dex@sha256:cffb54b332b8d957ca4c8611814ee1685837370ce5fa7069dacdbc39c0c2afc7"
	pairedFixtureBrokerPort            = 5556
	pairedFixtureBrokerEgress          = "fixture-dex-egress"
	pairedFixtureBrokerProviderIngress = "fixture-dex-identity-ingress"
)

var pairedBrokerWorkload = pairedFixtureWorkload{pairedFixtureDexServiceName, "fixture-dex", "dex", "broker"}

type pairedFixtureIdentityInput struct {
	Import   pairedFixtureImportReceipt `json:"import"`
	Identity pairedFixtureIdentityStart `json:"identity"`
}

type pairedFixtureBrokerStart struct {
	Binding         pairedRestoreBinding  `json:"binding"`
	Deployment      pairedRestoreRevision `json:"deployment"`
	Service         pairedRestoreService  `json:"service"`
	PodUID          string                `json:"podUid"`
	PortalSecretUID string                `json:"portalSecretUid"`
}

func (k client) startPairedFixtureBroker(run string, input pairedFixtureIdentityInput, root *os.Root) (pairedFixtureBrokerStart, error) {
	binding := input.Import.Binding
	if !digits.MatchString(run) || run != binding.Run || run != input.Import.Source.Run ||
		!input.Import.Imported || input.Identity.Binding != binding || input.Identity.Guard != input.Import.Guard {
		return pairedFixtureBrokerStart{}, refusal{"fixture-broker-binding"}
	}
	material, err := readPairedFixtureIdentityMaterial(root, run)
	if err != nil || material.digest() != input.Import.IdentityMaterialSHA256 {
		return pairedFixtureBrokerStart{}, refusal{"fixture-broker-provider-trust"}
	}
	credential, err := readPairedFixtureDexCredential(root, run, input.Import.Source.DexClientSHA256)
	if err != nil {
		return pairedFixtureBrokerStart{}, err
	}
	namespace := pairedRestoreNamespace + run
	heldWithoutBroker := func() error {
		pods, err := k.fixtureWorkloadPods(run, namespace, pairedBrokerWorkload.component)
		if err != nil || len(pods) != 0 {
			return refuseObject("broker-pods", err)
		}
		return k.checkPairedRestoreBinding(binding)
	}
	if err := heldWithoutBroker(); err != nil {
		return pairedFixtureBrokerStart{}, refusal{"fixture-broker-provider-binding"}.because(err)
	}
	if err := k.checkFixtureIdentity(input.Identity); err != nil {
		return pairedFixtureBrokerStart{}, refusal{"fixture-broker-provider-binding"}.because(err)
	}
	secrets, err := pairedFixtureBrokerSecrets(binding, material.ca, credential)
	if err != nil {
		return pairedFixtureBrokerStart{}, err
	}
	var secretUIDs [2]string
	for index, secret := range secrets {
		if err := heldWithoutBroker(); err != nil {
			return pairedFixtureBrokerStart{}, refusal{"fixture-broker-secret-hold"}.because(err)
		}
		secretUIDs[index], err = k.installHeldFixtureSecret(binding, pairedBrokerWorkload, secret)
		if err != nil {
			return pairedFixtureBrokerStart{}, err
		}
	}
	if err := heldWithoutBroker(); err != nil {
		return pairedFixtureBrokerStart{}, refusal{"fixture-broker-route-hold"}.because(err)
	}
	service, err := k.create(pairedFixtureBrokerService(run, namespace))
	if err != nil || !matchesFixtureBrokerService(service, binding) {
		return pairedFixtureBrokerStart{}, refusal{"fixture-broker-service"}
	}
	serviceRef := pairedServiceRef(service)
	if !k.matchHeldBrokerService(binding, serviceRef) {
		return pairedFixtureBrokerStart{}, refusal{"fixture-broker-service-readback"}
	}
	policies := pairedFixtureBrokerPolicies(run, namespace)
	var policyUIDs [2]string
	for index, policy := range policies {
		if err := heldWithoutBroker(); err != nil {
			return pairedFixtureBrokerStart{}, refusal{"fixture-broker-policy-hold"}.because(err)
		}
		policyUIDs[index], err = k.installHeldFixturePolicy(binding, pairedBrokerWorkload, policy)
		if err != nil {
			return pairedFixtureBrokerStart{}, err
		}
		if !k.matchHeldFixturePolicy(binding, policy, policyUIDs[index]) {
			return pairedFixtureBrokerStart{}, refusal{"fixture-broker-policy-readback"}
		}
	}
	policiesMatch := func() bool {
		for index, policy := range policies {
			if !k.matchHeldFixturePolicy(binding, policy, policyUIDs[index]) {
				return false
			}
		}
		return true
	}
	if err := heldWithoutBroker(); err != nil {
		return pairedFixtureBrokerStart{}, refusal{"fixture-broker-before-start"}.because(err)
	}
	if err := k.checkFixtureIdentity(input.Identity); err != nil {
		return pairedFixtureBrokerStart{}, refusal{"fixture-broker-before-start"}.because(err)
	}
	if !k.matchHeldBrokerService(binding, serviceRef) {
		return pairedFixtureBrokerStart{}, refusal{"fixture-broker-before-start"}
	}
	for index, secret := range secrets {
		if !k.matchHeldFixtureSecret(binding, secret, secretUIDs[index]) {
			return pairedFixtureBrokerStart{}, refusal{"fixture-broker-secret-readback"}
		}
	}
	if !policiesMatch() {
		return pairedFixtureBrokerStart{}, refusal{"fixture-broker-policy-readback"}
	}
	expected := pairedFixtureBrokerDeployment(run, namespace)
	deployment, err := k.create(expected)
	revision := pairedRestoreRevision{UID: str(deployment, "metadata", "uid"), Generation: 1}
	if err != nil || !pairedFixtureDeploymentMatches(deployment, expected, binding, revision) {
		return pairedFixtureBrokerStart{}, refusal{"fixture-broker-deployment"}
	}
	if err := k.waitForHeldFixtureDeployment(binding, pairedBrokerWorkload, revision, deployment["spec"]); err != nil {
		return pairedFixtureBrokerStart{}, err
	}
	spec, _ := value(deployment, "spec", "template", "spec").(object)
	podUID, err := k.verifyHeldFixturePod(binding, pairedBrokerWorkload, revision, spec)
	if err != nil {
		return pairedFixtureBrokerStart{}, err
	}
	for index, secret := range secrets {
		if !k.matchHeldFixtureSecret(binding, secret, secretUIDs[index]) {
			return pairedFixtureBrokerStart{}, refusal{"fixture-broker-secret-readback"}
		}
	}
	if !policiesMatch() {
		return pairedFixtureBrokerStart{}, refusal{"fixture-broker-policy-readback"}
	}
	if !k.matchHeldBrokerService(binding, serviceRef) || !k.matchesFixtureIdentity(input.Identity) ||
		!k.matchesPairedRestoreBinding(binding) ||
		!distinctPairedResourceUIDs(binding.NamespaceUID, binding.Policy.UID, binding.Portal.UID, binding.Identity.UID,
			binding.IdentityService.UID, binding.PortalService.UID, input.Identity.PodUID, input.Identity.Deployment.UID,
			serviceRef.UID, secretUIDs[0], secretUIDs[1], policyUIDs[0], policyUIDs[1], revision.UID, podUID) {
		return pairedFixtureBrokerStart{}, refusal{"fixture-broker-ready-binding"}
	}
	return pairedFixtureBrokerStart{
		Binding: binding, Deployment: revision, Service: serviceRef, PodUID: podUID, PortalSecretUID: secretUIDs[1],
	}, nil
}

func pairedFixtureBrokerSelector(run string) object {
	return object{ownerKey: run, "app.kubernetes.io/component": pairedBrokerWorkload.component}
}

func pairedFixtureBrokerService(run, namespace string) object {
	return object{
		"apiVersion": "v1", "kind": "Service", "metadata": metadata(pairedFixtureDexServiceName, namespace, run),
		"spec": object{"type": "ClusterIP", "selector": pairedFixtureBrokerSelector(run), "ports": []any{object{
			"name": "https", "protocol": "TCP", "port": 443, "targetPort": pairedFixtureBrokerPort,
		}}},
	}
}

func matchesFixtureBrokerService(service object, binding pairedRestoreBinding) bool {
	return pairedServiceRoutesTo(service, binding.Run, pairedRestoreNamespace+binding.Run, pairedFixtureDexServiceName,
		443, pairedFixtureBrokerPort, pairedFixtureBrokerSelector(binding.Run)) &&
		distinctPairedResourceUIDs(binding.NamespaceUID, binding.IdentityService.UID, binding.PortalService.UID, pairedServiceRef(service).UID)
}

func (k client) matchHeldBrokerService(binding pairedRestoreBinding, expected pairedRestoreService) bool {
	return k.checkHeldBrokerService(binding, expected) == nil
}

func (k client) checkHeldBrokerService(binding pairedRestoreBinding, expected pairedRestoreService) error {
	service, err := k.get(pairedRestoreNamespace+binding.Run, "services", pairedFixtureDexServiceName)
	if err != nil || !matchesFixtureBrokerService(service, binding) || expected != pairedServiceRef(service) {
		return refuseObject("fixture-broker-service", err)
	}
	return nil
}

func pairedFixtureBrokerPolicies(run, namespace string) [2]object {
	broker, provider := pairedFixtureBrokerSelector(run), pairedIdentitySelector(run)
	egress := []any{
		object{"toEndpoints": []any{object{"matchLabels": provider}}, "toPorts": pairedTCPPorts(pairedProviderPort)},
		pairedDNSRule(pairedFixtureHost(pairedIdentityServiceName, run)),
	}
	return [2]object{
		pairedNetworkPolicy(pairedFixtureBrokerEgress, namespace, run, broker, "egress", egress),
		pairedScopedIngress(pairedFixtureBrokerProviderIngress, namespace, run, broker, provider, pairedProviderPort),
	}
}

func pairedFixtureBrokerDeployment(run, namespace string) object {
	selector := pairedFixtureBrokerSelector(run)
	pod := restrictedFixturePod(1000)
	pod["volumes"] = []any{object{"name": "broker-serving", "secret": object{
		"secretName": pairedFixtureBrokerSecret, "defaultMode": 0440,
	}}}
	pod["containers"] = []any{object{
		"name": "dex", "image": pairedFixtureBrokerImage,
		"args":            []any{"dex", "serve", pairedFixtureBrokerDir + "/dex.json"},
		"ports":           []any{object{"name": "https", "containerPort": pairedFixtureBrokerPort}},
		"readinessProbe":  pairedFixtureHealthProbe("HTTPS", "https", ""),
		"resources":       pairedFixtureWebResources(),
		"securityContext": restrictedFixtureContainer(),
		"volumeMounts":    []any{object{"name": "broker-serving", "mountPath": pairedFixtureBrokerDir, "readOnly": true}},
	}}
	return pairedFixtureDeployment(run, namespace, pairedFixtureDexServiceName, selector, pod)
}
