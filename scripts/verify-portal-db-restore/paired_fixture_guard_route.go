package main

import (
	"net/netip"
	"slices"
)

type pairedFixtureGuardRoute struct {
	Service pairedRestoreService `json:"service"`
	Address string               `json:"address"`
}

func pairedFixtureGuardSelector(run string) object {
	return object{ownerKey: run, "app.kubernetes.io/component": pairedFixtureGuardService}
}

func pairedFixtureGuardServicePlan(run, namespace string) object {
	return object{
		"apiVersion": "v1", "kind": "Service", "metadata": metadata(pairedFixtureGuardService, namespace, run),
		"spec": object{
			"type": "ClusterIP", "ipFamilyPolicy": "SingleStack", "ipFamilies": []any{"IPv4"},
			"selector": pairedFixtureGuardSelector(run),
			"ports":    []any{object{"name": "https", "protocol": "TCP", "port": 443, "targetPort": pairedFixtureGatewayPort}},
		},
	}
}

func readFixtureGuardRoute(service object, binding pairedRestoreBinding) (pairedFixtureGuardRoute, error) {
	run := binding.Run
	address := str(service, "spec", "clusterIP")
	addresses, _ := value(service, "spec", "clusterIPs").([]any)
	families, _ := value(service, "spec", "ipFamilies").([]any)
	ref := pairedServiceRef(service)
	ip, parseErr := netip.ParseAddr(address)
	if parseErr != nil || !ip.Is4() || !ip.IsPrivate() || !slices.Equal(addresses, []any{address}) || !slices.Equal(families, []any{"IPv4"}) ||
		str(service, "spec", "ipFamilyPolicy") != "SingleStack" || value(service, "spec", "externalName") != nil ||
		!distinctPairedResourceUIDs(binding.NamespaceUID, binding.Policy.UID, binding.Portal.UID, binding.Identity.UID,
			binding.PortalService.UID, binding.IdentityService.UID, ref.UID) ||
		!pairedServiceRoutesTo(service, run, pairedRestoreNamespace+run, pairedFixtureGuardService, 443, pairedFixtureGatewayPort,
			pairedFixtureGuardSelector(run)) {
		return pairedFixtureGuardRoute{}, refusal{"fixture-guard-service"}
	}
	return pairedFixtureGuardRoute{Service: ref, Address: address}, nil
}

func (k client) reserveFixtureGuardRoute(binding pairedRestoreBinding) (pairedFixtureGuardRoute, error) {
	run, namespace := binding.Run, pairedRestoreNamespace+binding.Run
	if !k.matchesPairedRestoreBinding(binding) || !k.fixtureIdentityAbsent(run, namespace) {
		return pairedFixtureGuardRoute{}, refusal{"fixture-guard-service-hold"}
	}
	service, err := k.create(pairedFixtureGuardServicePlan(run, namespace))
	if err != nil {
		return pairedFixtureGuardRoute{}, refusal{"fixture-guard-service-create"}
	}
	route, err := readFixtureGuardRoute(service, binding)
	if err != nil || !k.matchesFixtureGuardRoute(binding, route) || !k.matchesPairedRestoreBinding(binding) {
		return pairedFixtureGuardRoute{}, refusal{"fixture-guard-service-readback"}
	}
	return route, nil
}

func (k client) matchesFixtureGuardRoute(binding pairedRestoreBinding, expected pairedFixtureGuardRoute) bool {
	return k.checkFixtureGuardRoute(binding, expected) == nil
}

func (k client) checkFixtureGuardRoute(binding pairedRestoreBinding, expected pairedFixtureGuardRoute) error {
	service, err := k.get(pairedRestoreNamespace+binding.Run, "services", pairedFixtureGuardService)
	if err != nil {
		return refuseObject("guard-service", err)
	}
	got, err := readFixtureGuardRoute(service, binding)
	if err != nil {
		return refusal{"guard-service"}
	}
	if got != expected {
		return refusal{"guard-service-changed"}
	}
	return nil
}
