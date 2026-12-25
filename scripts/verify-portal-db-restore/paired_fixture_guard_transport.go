package main

import "encoding/json"

const (
	pairedFixtureGuardPort          = 8080
	pairedFixtureGuardServingSecret = "paired-fixture-guard-serving"
	pairedFixtureGuardTrustSecret   = "paired-fixture-guard-trust"
)

type pairedFixtureGuardTransport struct {
	ServingUID string `json:"servingUid"`
	TrustUID   string `json:"trustUid"`
	Digest     string `json:"digest"`
}

// The provider mounts only the public CA. The serving key and config stay with
// the TLS listener, independently of the signed guard's provider authority.
func pairedFixtureGuardTransportSecrets(binding pairedRestoreBinding) ([2]object, error) {
	host := pairedFixtureHost(pairedFixtureGuardService, binding.Run)
	ca, cert, key, err := generateFixtureServingTLS(host, "Portal recovery guard CA")
	if err != nil {
		return [2]object{}, refusal{"fixture-guard-tls"}
	}
	config, err := json.Marshal(pairedFixtureGuardEdgeConfig(binding.Run, "127.0.0.1", pairedFixtureGatewayPort))
	if err != nil {
		return [2]object{}, refusal{"fixture-guard-edge-config"}
	}
	ns := pairedRestoreNamespace + binding.Run
	return [2]object{
		pairedFixtureSecret(binding, ns, pairedFixtureGuardServingSecret, "Opaque", map[string]string{
			"envoy.json": string(config), "tls.crt": cert, "tls.key": key,
		}),
		pairedFixtureSecret(binding, ns, pairedFixtureGuardTrustSecret, "Opaque", map[string]string{"ca.crt": ca}),
	}, nil
}

func fixtureGuardTransportDigest(serving, trust object) string {
	raw, err := json.Marshal([2]any{serving["data"], trust["data"]})
	if err != nil {
		return ""
	}
	return pairedPolicyDigest(raw)
}

func (k client) installFixtureGuardTransport(binding pairedRestoreBinding, route pairedFixtureGuardRoute) (pairedFixtureGuardTransport, error) {
	secrets, err := pairedFixtureGuardTransportSecrets(binding)
	if err != nil {
		return pairedFixtureGuardTransport{}, err
	}
	var uids [2]string
	for index, secret := range secrets {
		ns := pairedRestoreNamespace + binding.Run
		if !k.matchesPairedRestoreBinding(binding) || !k.matchesFixtureGuardRoute(binding, route) ||
			!k.fixtureIdentityAbsent(binding.Run, ns) {
			return pairedFixtureGuardTransport{}, refusal{"fixture-guard-transport-hold"}
		}
		uids[index], err = k.installHeldFixtureSecret(binding, pairedIdentityWorkload, secret)
		if err != nil {
			return pairedFixtureGuardTransport{}, err
		}
	}
	return pairedFixtureGuardTransport{ServingUID: uids[0], TrustUID: uids[1], Digest: fixtureGuardTransportDigest(secrets[0], secrets[1])}, nil
}

func (k client) matchesFixtureGuardTransport(binding pairedRestoreBinding, transport pairedFixtureGuardTransport) bool {
	return k.checkFixtureGuardTransport(binding, transport) == nil
}

func (k client) checkFixtureGuardTransport(binding pairedRestoreBinding, transport pairedFixtureGuardTransport) error {
	if !distinctPairedResourceUIDs(binding.NamespaceUID, binding.IdentityService.UID, binding.PortalService.UID, transport.ServingUID, transport.TrustUID) ||
		!pairedReplaySHA256.MatchString(transport.Digest) {
		return refusal{"guard-transport"}
	}
	ns := pairedRestoreNamespace + binding.Run
	serving, err := k.get(ns, "secrets", pairedFixtureGuardServingSecret)
	if err != nil || !matchesGuardTransportSecret(serving, binding, ns, pairedFixtureGuardServingSecret, transport.ServingUID,
		"envoy.json", "tls.crt", "tls.key") {
		return refuseObject("guard-serving-secret", err)
	}
	trust, err := k.get(ns, "secrets", pairedFixtureGuardTrustSecret)
	if err != nil || !matchesGuardTransportSecret(trust, binding, ns, pairedFixtureGuardTrustSecret, transport.TrustUID, "ca.crt") {
		return refuseObject("guard-trust-secret", err)
	}
	if fixtureGuardTransportDigest(serving, trust) != transport.Digest {
		return refusal{"guard-transport-changed"}
	}
	return nil
}

func matchesGuardTransportSecret(live object, binding pairedRestoreBinding, namespace, name, uid string, keys ...string) bool {
	data, _ := live["data"].(object)
	if len(data) != len(keys) {
		return false
	}
	for _, key := range keys {
		if str(data, key) == "" {
			return false
		}
	}
	expected := pairedFixtureSecret(binding, namespace, name, "Opaque", nil)
	expected["data"] = data
	return matchesFixtureSecret(expected, live, binding, namespace, uid)
}
