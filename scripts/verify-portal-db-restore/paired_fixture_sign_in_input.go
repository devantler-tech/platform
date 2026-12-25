package main

import (
	"net/netip"
	"os"
	"regexp"
)

var restoredSignInFixturePassword = regexp.MustCompile(`^Aa9![a-f0-9]{36}$`)

func (k client) restoredSignInInputs(entry pairedFixtureHeldEntryInput, archives *os.Root, targets [3]pairedEntryProbePod) (object, error) {
	binding := entry.Import.Binding
	run, namespace := binding.Run, pairedRestoreNamespace+binding.Run
	if !entry.bound(run) || archives == nil {
		return nil, refusal{"fixture-sign-in-input-binding"}
	}
	identity, err := readPairedFixtureIdentityMaterial(archives, run)
	if err != nil || identity.digest() != entry.Import.IdentityMaterialSHA256 {
		return nil, refusal{"fixture-sign-in-provider-ca"}
	}
	gateway, err := k.restoredSignInTrustCA(binding, pairedFixtureGatewayTrust, entry.Gateway.TrustSecretUID)
	if err != nil {
		return nil, err
	}
	broker, err := k.restoredSignInTrustCA(binding, pairedFixturePortalOIDCSecret, entry.Broker.PortalSecretUID)
	if err != nil {
		return nil, err
	}
	password, err := pairedFixtureSeedFile(archives, "customer-password")
	if err != nil || !restoredSignInFixturePassword.MatchString(password) {
		return nil, refusal{"fixture-sign-in-customer-password"}
	}
	material, err := restoredSignInMountData(run, targets, [3]string{gateway, broker, identity.ca}, password)
	if err != nil {
		return nil, err
	}
	return pairedFixtureSecret(binding, namespace, pairedFixtureSignInProbe, "Opaque", material), nil
}

func (k client) restoredSignInTrustCA(binding pairedRestoreBinding, name, uid string) (string, error) {
	namespace := pairedRestoreNamespace + binding.Run
	live, err := k.get(namespace, "secrets", name)
	if err != nil || !distinctPairedResourceUIDs(binding.NamespaceUID, uid) ||
		!matchesPairedResource(live, "v1", "Secret", binding.Run, namespace, name) ||
		str(live, "metadata", "uid") != uid || live["immutable"] != true || live["type"] != "Opaque" {
		return "", refusal{"fixture-sign-in-trust-secret"}
	}
	ca := decodedFixtureSecret(live, "ca.crt")
	if ca == "" {
		return "", refusal{"fixture-sign-in-trust-secret"}
	}
	return ca, nil
}

func restoredSignInMountData(run string, targets [3]pairedEntryProbePod, roots [3]string, password string) (map[string]string, error) {
	if !digits.MatchString(run) || !restoredSignInFixturePassword.MatchString(password) ||
		!distinctPairedResourceUIDs(targets[0].uid, targets[1].uid, targets[2].uid) ||
		roots[0] == roots[1] || roots[1] == roots[2] || roots[0] == roots[2] {
		return nil, refusal{"fixture-sign-in-material-binding"}
	}
	values := map[string]string{"run-id": run, "customer-password": password}
	seen := make(map[netip.Addr]bool, len(targets))
	for index, target := range targets {
		ip, err := netip.ParseAddr(target.address)
		if err != nil || ip.Zone() != "" || !ip.IsPrivate() || seen[ip.Unmap()] || roots[index] == "" {
			return nil, refusal{"fixture-sign-in-listener-binding"}
		}
		seen[ip.Unmap()] = true
		phase := pairedEntryListeners[index].workload.phase
		values[phase+".address"] = ip.Unmap().String()
		values[phase+"-ca.crt"] = roots[index]
	}
	return values, nil
}
