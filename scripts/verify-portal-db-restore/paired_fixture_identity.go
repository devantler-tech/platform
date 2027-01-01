package main

import "regexp"

const (
	pairedFixtureIdentityImage        = "ghcr.io/zitadel/zitadel@sha256:4faf6b9c782592d2292f608baa730b9f93d24bba0104d0eb77475e7f6be95323"
	pairedIdentityServiceName         = "accounts-restore"
	pairedIdentityDatabaseHost        = "identity-restore-rw"
	pairedFixtureIdentityTLSSecret    = "paired-fixture-identity-tls"
	pairedFixtureIdentityMasterSecret = "paired-fixture-identity-master"
)

var pairedIdentityDatabaseCA = regexp.MustCompile(`^identity-restore-[a-z0-9](?:[a-z0-9-]{0,40}[a-z0-9])?$`)

// Render the native provider only against the exact held restore pair. The
// provider has no client ingress until the subsequent guarded replay and
// sign-in probe phases install their individually scoped policies.
func (k client) planPairedFixtureIdentity(run string, authority pairedRestoreAuthority, guardAddress string) (object, error) {
	denylist, err := pairedFixtureGuardDenylist(guardAddress)
	if err != nil {
		return nil, err
	}
	namespace := pairedRestoreNamespace + run
	cluster, err := k.rebindPairedFixtureIdentityDatabase(run, namespace, authority)
	if err != nil {
		return nil, err
	}
	databaseCASecret := str(cluster, "status", "certificates", "serverCASecret")
	names, _ := value(cluster, "status", "certificates", "serverAltDNSNames").([]any)
	if !pairedIdentityDatabaseCA.MatchString(databaseCASecret) || !pairedFixtureDatabaseNameVerified(names, pairedIdentityDatabaseHost) {
		return nil, refusal{"fixture-identity-database-trust"}
	}
	identity := pairedIdentitySelector(run)
	zone := "." + namespace + ".svc.cluster.local"
	policies := pairedFixtureIdentityPolicies(run, namespace)
	items := []object{
		policies[0], policies[1], pairedFixtureIdentityService(run, namespace),
		pairedFixtureIdentityDeployment(run, namespace, pairedIdentityServiceName+zone, databaseCASecret, denylist, identity),
	}
	return object{"apiVersion": "v1", "kind": "List", "items": items}, nil
}

func pairedFixtureIdentityPolicies(run, namespace string) [2]object {
	identity := pairedIdentitySelector(run)
	database := object{ownerKey: run, "cnpg.io/cluster": "identity-restore", "cnpg.io/instanceRole": "primary"}
	zone := "." + namespace + ".svc.cluster.local"
	egress := []any{
		object{"toEndpoints": []any{object{"matchLabels": database}}, "toPorts": pairedTCPPorts(5432)},
		object{"toEndpoints": []any{object{"matchLabels": pairedFixtureGuardSelector(run)}}, "toPorts": pairedTCPPorts(pairedFixtureGatewayPort)},
		pairedDNSRule(pairedIdentityDatabaseHost+zone, pairedFixtureHost(pairedFixtureGuardService, run)),
	}
	databaseIngress := []any{object{"fromEndpoints": []any{object{"matchLabels": identity}}, "toPorts": pairedTCPPorts(5432)}}
	return [2]object{
		pairedNetworkPolicy("fixture-identity-egress", namespace, run, identity, "egress", egress),
		pairedNetworkPolicy("fixture-identity-database-ingress", namespace, run, database, "ingress", databaseIngress),
	}
}

func pairedFixtureDatabaseNameVerified(names []any, expected string) bool {
	for _, name := range names {
		if name == expected {
			return true
		}
	}
	return false
}

func (k client) rebindPairedFixtureIdentityDatabase(run, namespace string, authority pairedRestoreAuthority) (object, error) {
	if !digits.MatchString(run) || !authority.valid() {
		return nil, errRefused
	}
	hold := pairedFixtureHold{NamespaceUID: authority.NamespaceUID, Policy: authority.Policy}
	if !k.pairedFixtureHoldActive(run, namespace, hold) {
		return nil, refusal{"hold"}
	}
	if _, err := k.pairedRestoreCluster(run, namespace, "portal-restore", authority.Portal); err != nil {
		return nil, err
	}
	cluster, err := k.pairedRestoreCluster(run, namespace, "identity-restore", authority.Identity)
	if err != nil {
		return nil, err
	}
	if !k.pairedFixtureHoldActive(run, namespace, hold) {
		return nil, refusal{"hold"}
	}
	return cluster, nil
}

func pairedFixtureIdentityService(run, namespace string) object {
	return object{
		"apiVersion": "v1", "kind": "Service", "metadata": metadata(pairedIdentityServiceName, namespace, run),
		"spec": object{"type": "ClusterIP", "selector": pairedIdentitySelector(run), "ports": []any{object{
			"name": "https", "protocol": "TCP", "port": pairedProviderServicePort, "targetPort": pairedProviderPort,
		}}},
	}
}

// Reserve the endpoint identity before importing either archive. The
// protected workflow must not start a provider pod to populate this Service.
func (k client) reservePairedFixtureIdentityRoute(run string, authority pairedRestoreAuthority) (pairedRestoreBinding, error) {
	namespace := pairedRestoreNamespace + run
	if _, err := k.rebindPairedFixtureIdentityDatabase(run, namespace, authority); err != nil || !k.fixtureIdentityAbsent(run, namespace) {
		return pairedRestoreBinding{}, errRefused
	}
	created, err := k.create(pairedFixtureIdentityService(run, namespace))
	if err != nil {
		return pairedRestoreBinding{}, errRefused
	}
	binding, err := k.bindPairedRestore(run, authority)
	if err != nil || binding.IdentityService.UID != str(created, "metadata", "uid") || !k.fixtureIdentityAbsent(run, namespace) {
		return pairedRestoreBinding{}, errRefused
	}
	return binding, nil
}

func (k client) fixtureIdentityAbsent(run, namespace string) bool {
	pods, err := k.fixtureWorkloadPods(run, namespace, pairedIdentityWorkload.component)
	return err == nil && len(pods) == 0
}

func (k client) fixtureWorkloadPods(run, namespace, component string) ([]object, error) {
	pods, err := k.list(namespace, "pods")
	if err != nil {
		return nil, err
	}
	var selected []object
	for _, pod := range pods {
		if str(pod, "metadata", "labels", ownerKey) == run &&
			str(pod, "metadata", "labels", "app.kubernetes.io/component") == component {
			selected = append(selected, pod)
		}
	}
	return selected, nil
}

func pairedFixtureIdentityDeployment(run, namespace, domain, databaseCASecret, denylist string, identity object) object {
	pod := restrictedFixturePod(1000)
	pod["volumes"] = []any{
		object{"name": "tls", "secret": object{
			"secretName": pairedFixtureIdentityTLSSecret, "defaultMode": 0440, "items": []any{
				object{"key": "tls.crt", "path": "tls.crt"}, object{"key": "tls.key", "path": "tls.key"},
			},
		}},
		object{"name": "master-key", "secret": object{
			"secretName": pairedFixtureIdentityMasterSecret, "defaultMode": 0440,
			"items": []any{object{"key": "masterkey", "path": "masterkey"}},
		}},
		object{"name": "database-ca", "secret": object{
			"secretName": databaseCASecret, "defaultMode": 0440, "items": []any{object{"key": "ca.crt", "path": "ca.crt"}},
		}},
		object{"name": "guard-ca", "secret": object{
			"secretName": pairedFixtureGuardTrustSecret, "defaultMode": 0440,
			"items": []any{object{"key": "ca.crt", "path": "ca.crt"}},
		}},
	}
	pod["containers"] = []any{object{
		"name": "identity", "image": pairedFixtureIdentityImage,
		"args":  []any{"start", "--tlsMode", "enabled", "--masterkeyFile", "/run/fixture-masterkey/masterkey"},
		"env":   pairedFixtureIdentityEnvironment(domain, denylist),
		"ports": []any{object{"name": "https", "containerPort": pairedProviderPort}},
		// Ask the running provider, as production does. Its own "ready" command
		// starts a second copy, which needs about ten seconds on the processor
		// time requested below, so the provider kept dropping out of service.
		"readinessProbe": object{
			"httpGet":       object{"path": "/debug/ready", "port": "https", "scheme": "HTTPS"},
			"periodSeconds": 5, "timeoutSeconds": 3,
		},
		"resources": object{
			"requests": object{"cpu": "100m", "memory": "128Mi"}, "limits": object{"memory": "512Mi"},
		},
		"securityContext": restrictedFixtureContainer(),
		"volumeMounts": []any{
			object{"name": "tls", "mountPath": "/run/fixture-tls", "readOnly": true},
			object{"name": "master-key", "mountPath": "/run/fixture-masterkey", "readOnly": true},
			object{"name": "database-ca", "mountPath": "/run/fixture-db-ca", "readOnly": true},
			object{"name": "guard-ca", "mountPath": "/run/fixture-guard-ca", "readOnly": true},
		},
	}}
	return pairedFixtureDeployment(run, namespace, pairedIdentityServiceName, identity, pod)
}

func pairedFixtureIdentityEnvironment(domain, denylist string) []any {
	return []any{
		object{"name": "ZITADEL_PORT", "value": "8443"},
		object{"name": "ZITADEL_EXTERNALDOMAIN", "value": domain},
		object{"name": "ZITADEL_EXTERNALPORT", "value": "443"},
		object{"name": "ZITADEL_EXTERNALSECURE", "value": "true"},
		object{"name": "ZITADEL_TLS_ENABLED", "value": "true"},
		object{"name": "ZITADEL_TLS_CERTPATH", "value": "/run/fixture-tls/tls.crt"},
		object{"name": "ZITADEL_TLS_KEYPATH", "value": "/run/fixture-tls/tls.key"},
		object{"name": "ZITADEL_DATABASE_POSTGRES_HOST", "value": pairedIdentityDatabaseHost},
		object{"name": "ZITADEL_DATABASE_POSTGRES_PORT", "value": "5432"},
		object{"name": "ZITADEL_DATABASE_POSTGRES_DATABASE", "value": "zitadel"},
		object{"name": "ZITADEL_DATABASE_POSTGRES_USER_USERNAME", "value": "zitadel"},
		object{"name": "ZITADEL_DATABASE_POSTGRES_USER_PASSWORD",
			"valueFrom": object{"secretKeyRef": object{"name": "identity-restore-app", "key": "password"}}},
		object{"name": "ZITADEL_DATABASE_POSTGRES_USER_SSL_MODE", "value": "verify-full"},
		object{"name": "ZITADEL_DATABASE_POSTGRES_USER_SSL_ROOTCERT", "value": "/run/fixture-db-ca/ca.crt"},
		object{"name": "ZITADEL_HTTPCLIENT_DENYLIST", "value": denylist},
		object{"name": "ZITADEL_HTTPCLIENT_MAXREDIRECTS", "value": "0"},
		object{"name": "SSL_CERT_FILE", "value": "/run/fixture-guard-ca/ca.crt"},
	}
}
