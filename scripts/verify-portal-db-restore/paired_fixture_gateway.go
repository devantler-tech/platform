package main

var pairedGatewayWorkload = pairedFixtureWorkload{pairedFixturePortalAppName, "fixture-portal-gateway", "gateway", "gateway"}

type pairedFixtureGatewayInput struct {
	Import pairedFixtureImportReceipt `json:"import"`
	Portal pairedFixturePortalStart   `json:"portal"`
}

type pairedFixtureGatewayStart struct {
	pairedFixturePortalStart
	TrustSecretUID string `json:"trustSecretUid"`
}

func (k client) startPairedFixtureGateway(run string, input pairedFixtureGatewayInput) (pairedFixtureGatewayStart, error) {
	binding := input.Import.Binding
	image := input.Import.Source.Image
	if !digits.MatchString(run) || run != binding.Run || input.Import.Source.Run != run ||
		!input.Import.Imported || input.Portal.Binding != binding || !pairedReplayImage.MatchString(image) ||
		!k.matchesPairedRestoreBinding(binding) || !k.matchesFixtureGatewayPortal(input.Portal, image) {
		return pairedFixtureGatewayStart{}, refusal{"fixture-gateway-binding"}
	}
	namespace := pairedRestoreNamespace + run
	pods, err := k.fixtureWorkloadPods(run, namespace, pairedGatewayWorkload.component)
	if err != nil || len(pods) != 0 {
		return pairedFixtureGatewayStart{}, refusal{"fixture-gateway-existing"}
	}
	secrets, err := pairedFixtureGatewaySecrets(binding)
	if err != nil {
		return pairedFixtureGatewayStart{}, err
	}
	var secretUIDs [2]string
	for index, secret := range secrets {
		if !k.matchesPairedRestoreBinding(binding) {
			return pairedFixtureGatewayStart{}, refusal{"fixture-gateway-secret-hold"}
		}
		secretUIDs[index], err = k.installHeldFixtureSecret(binding, pairedGatewayWorkload, secret)
		if err != nil {
			return pairedFixtureGatewayStart{}, err
		}
	}
	if !k.matchesPairedRestoreBinding(binding) {
		return pairedFixtureGatewayStart{}, refusal{"fixture-gateway-route-hold"}
	}
	service, err := k.create(pairedFixtureGatewayService(run, namespace))
	if err != nil || !matchesFixtureGatewayService(service, binding) {
		return pairedFixtureGatewayStart{}, refusal{"fixture-gateway-service"}
	}
	serviceRef := pairedServiceRef(service)
	policies := pairedFixtureGatewayPolicies(run, namespace)
	var policyUIDs [2]string
	for index, policy := range policies {
		if !k.matchesPairedRestoreBinding(binding) {
			return pairedFixtureGatewayStart{}, refusal{"fixture-gateway-policy-hold"}
		}
		policyUIDs[index], err = k.installHeldFixturePolicy(binding, pairedGatewayWorkload, policy)
		if err != nil {
			return pairedFixtureGatewayStart{}, err
		}
	}
	readyInputs := func() bool {
		live, err := k.get(namespace, "services", pairedFixturePortalAppName)
		if err != nil || !matchesFixtureGatewayService(live, binding) || serviceRef != pairedServiceRef(live) {
			return false
		}
		for index, secret := range secrets {
			if !k.matchHeldFixtureSecret(binding, secret, secretUIDs[index]) {
				return false
			}
		}
		for index, policy := range policies {
			if !k.matchHeldFixturePolicy(binding, policy, policyUIDs[index]) {
				return false
			}
		}
		return k.matchesFixtureGatewayPortal(input.Portal, image) && k.matchesPairedRestoreBinding(binding)
	}
	if !readyInputs() {
		return pairedFixtureGatewayStart{}, refusal{"fixture-gateway-before-start"}
	}
	if !k.matchesPairedFixtureHeldNetwork(binding) {
		return pairedFixtureGatewayStart{}, refusal{"fixture-gateway-held-network"}
	}
	expected := pairedFixtureGatewayDeployment(run, namespace)
	deployment, err := k.create(expected)
	revision := pairedRestoreRevision{UID: str(deployment, "metadata", "uid"), Generation: 1}
	if err != nil || !pairedFixtureDeploymentMatches(deployment, expected, binding, revision) {
		return pairedFixtureGatewayStart{}, refusal{"fixture-gateway-deployment"}
	}
	if err := k.waitForHeldFixtureDeployment(binding, pairedGatewayWorkload, revision, deployment["spec"]); err != nil {
		return pairedFixtureGatewayStart{}, err
	}
	spec, _ := value(deployment, "spec", "template", "spec").(object)
	podUID, err := k.verifyHeldFixturePod(binding, pairedGatewayWorkload, revision, spec)
	if err != nil || !readyInputs() || !distinctPairedResourceUIDs(binding.NamespaceUID, binding.Policy.UID,
		binding.PortalService.UID, binding.IdentityService.UID, input.Portal.PodUID, input.Portal.Deployment.UID,
		input.Portal.Service.UID, revision.UID, podUID, serviceRef.UID, secretUIDs[0], secretUIDs[1], policyUIDs[0], policyUIDs[1]) {
		return pairedFixtureGatewayStart{}, refusal{"fixture-gateway-ready-binding"}
	}
	if !k.matchesPairedFixtureHeldNetwork(binding) {
		return pairedFixtureGatewayStart{}, refusal{"fixture-gateway-held-network"}
	}
	return pairedFixtureGatewayStart{
		pairedFixturePortalStart: pairedFixturePortalStart{Binding: binding, Deployment: revision, Service: serviceRef, PodUID: podUID},
		TrustSecretUID:           secretUIDs[1],
	}, nil
}

func (k client) matchesFixtureGatewayPortal(portal pairedFixturePortalStart, image string) bool {
	binding := portal.Binding
	namespace := pairedRestoreNamespace + binding.Run
	caSecret, err := k.fixturePortalDatabaseCAName(binding)
	if err != nil || portal.Deployment.Generation != 1 {
		return false
	}
	service, err := k.get(namespace, "services", fixturePortalRuntime)
	if err != nil || !matchesFixturePortalService(service, binding) || portal.Service != pairedServiceRef(service) {
		return false
	}
	live, err := k.get(namespace, "deployments.apps", fixturePortalRuntime)
	if err != nil || !pairedFixtureDeploymentMatches(live, fixturePortalDeployment(binding.Run, namespace, image, caSecret),
		binding, portal.Deployment) || !fixtureDeploymentAvailable(live, portal.Deployment) {
		return false
	}
	spec, _ := value(live, "spec", "template", "spec").(object)
	podUID, err := k.verifyHeldFixturePod(binding, fixturePortalWorkload, portal.Deployment, spec)
	return err == nil && podUID == portal.PodUID
}

func pairedFixtureGatewaySelector(run string) object {
	return object{ownerKey: run, "app.kubernetes.io/component": pairedGatewayWorkload.component}
}

func pairedFixtureGatewayService(run, namespace string) object {
	return object{
		"apiVersion": "v1", "kind": "Service", "metadata": metadata(pairedFixturePortalAppName, namespace, run),
		"spec": object{"type": "ClusterIP", "selector": pairedFixtureGatewaySelector(run), "ports": []any{object{
			"name": "https", "protocol": "TCP", "port": 443, "targetPort": pairedFixtureGatewayPort,
		}}},
	}
}

func matchesFixtureGatewayService(service object, binding pairedRestoreBinding) bool {
	return pairedServiceRoutesTo(service, binding.Run, pairedRestoreNamespace+binding.Run, pairedFixturePortalAppName,
		443, pairedFixtureGatewayPort, pairedFixtureGatewaySelector(binding.Run)) &&
		distinctPairedResourceUIDs(binding.NamespaceUID, binding.IdentityService.UID, binding.PortalService.UID, pairedServiceRef(service).UID)
}

func pairedFixtureGatewayPolicies(run, namespace string) [2]object {
	gateway, portal := pairedFixtureGatewaySelector(run), fixturePortalSelector(run)
	egress := []any{
		object{"toEndpoints": []any{object{"matchLabels": portal}}, "toPorts": pairedTCPPorts(fixturePortalPort)},
		pairedDNSRule(pairedFixtureHost(fixturePortalRuntime, run)),
	}
	return [2]object{
		pairedNetworkPolicy("fixture-gateway-egress", namespace, run, gateway, "egress", egress),
		pairedScopedIngress("fixture-gateway-portal-ingress", namespace, run, gateway, portal, fixturePortalPort),
	}
}

func pairedFixtureGatewayDeployment(run, namespace string) object {
	host := pairedFixtureHost(pairedFixturePortalAppName, run)
	pod := restrictedFixturePod(65532)
	pod["volumes"] = []any{object{"name": "gateway", "secret": object{
		"secretName": pairedFixtureGatewayServing, "defaultMode": 0440,
	}}}
	pod["containers"] = []any{object{
		"name": "gateway", "image": pairedFixtureGatewayImage,
		"args":            []any{"--config-path", pairedFixtureGatewayDir + "/envoy.json", "--log-level", "warn"},
		"ports":           []any{object{"name": "https", "containerPort": pairedFixtureGatewayPort}},
		"readinessProbe":  pairedFixtureHealthProbe("HTTPS", "https", host),
		"resources":       pairedFixtureWebResources(),
		"securityContext": restrictedFixtureContainer(),
		"volumeMounts":    []any{object{"name": "gateway", "mountPath": pairedFixtureGatewayDir, "readOnly": true}},
	}}
	return pairedFixtureDeployment(run, namespace, pairedFixturePortalAppName, pairedFixtureGatewaySelector(run), pod)
}
