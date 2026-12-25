package main

import (
	"crypto/x509"
	"encoding/pem"
	"net"
	"net/url"
	"strings"
)

type pairedFixtureReplayDatabase struct {
	connection, ca               string
	caUID, caVersion, runtimeUID string
}

func (k client) fixtureReplayDatabase(binding pairedRestoreBinding) (pairedFixtureReplayDatabase, error) {
	run, namespace := binding.Run, pairedRestoreNamespace+binding.Run
	host := pairedFixtureHost(fixturePortalDatabaseHost, run)
	cluster, err := k.pairedRestoreCluster(run, namespace, "portal-restore", binding.Portal)
	name := str(cluster, "status", "certificates", "serverCASecret")
	names, _ := value(cluster, "status", "certificates", "serverAltDNSNames").([]any)
	roles, _ := value(cluster, "spec", "managed", "roles").([]any)
	if err != nil || !fixturePortalDatabaseCA.MatchString(name) || !pairedFixtureDatabaseNameVerified(names, host) ||
		!matchesFixturePortalRuntimeRole(roles) {
		return pairedFixtureReplayDatabase{}, refusal{"fixture-replay-database"}
	}
	runtime, err := k.get(namespace, "secrets", pairedFixtureRuntimeSecret)
	password := fixturePortalRuntimePassword(binding, runtime)
	if err != nil || password == "" {
		return pairedFixtureReplayDatabase{}, refusal{"fixture-replay-database-role"}
	}
	trust, err := k.get(namespace, "secrets", name)
	ca := decodedFixtureSecret(trust, "ca.crt")
	caUID, caVersion := str(trust, "metadata", "uid"), str(trust, "metadata", "resourceVersion")
	runtimeUID := str(runtime, "metadata", "uid")
	if err != nil || str(trust, "apiVersion") != "v1" || str(trust, "kind") != "Secret" || str(trust, "type") != "Opaque" ||
		str(trust, "metadata", "namespace") != namespace || str(trust, "metadata", "name") != name ||
		value(trust, "metadata", "deletionTimestamp") != nil || caVersion == "" ||
		!distinctPairedResourceUIDs(binding.NamespaceUID, binding.Portal.UID, runtimeUID, caUID) ||
		!pairedClusterOwns(trust, "portal-restore", binding.Portal.UID) || !fixturePublicCABundle(ca) {
		return pairedFixtureReplayDatabase{}, refusal{"fixture-replay-database-ca"}
	}
	connection := url.URL{
		Scheme: "postgres", Host: net.JoinHostPort(host, "5432"), Path: "/portal",
		User:     url.UserPassword("portal_runtime", password),
		RawQuery: url.Values{"sslmode": {"verify-full"}, "sslrootcert": {pairedReplayInputDir + "/database-ca.crt"}}.Encode(),
	}
	return pairedFixtureReplayDatabase{
		connection: connection.String(), ca: ca, caUID: caUID, caVersion: caVersion, runtimeUID: runtimeUID,
	}, nil
}

func fixturePublicCABundle(bundle string) bool {
	const begin = "-----BEGIN CERTIFICATE-----\n"
	const end = "\n-----END CERTIFICATE-----"
	remaining := strings.TrimSpace(bundle)
	if remaining == "" {
		return false
	}
	for remaining != "" {
		body, next, found := strings.Cut(remaining, end)
		encoded, starts := strings.CutPrefix(body, begin)
		if !found || !starts || strings.Contains(encoded, "-----") {
			return false
		}
		block, trailing := pem.Decode([]byte(body + end + "\n"))
		if block == nil || len(trailing) != 0 || block.Type != "CERTIFICATE" || len(block.Headers) != 0 {
			return false
		}
		certificate, err := x509.ParseCertificate(block.Bytes)
		if err != nil || !certificate.IsCA {
			return false
		}
		remaining = strings.TrimSpace(next)
	}
	return true
}
