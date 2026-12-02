package main

import "regexp"

const (
	pairedFixtureIdentityImage = "ghcr.io/zitadel/zitadel@sha256:1b30fea7ed88826dc0a98dacee4e2f2c8b05201fd26f5e4cb5386615b29f7638"
	pairedIdentityServiceName  = "accounts-restore"
	pairedIdentityDatabaseHost = "identity-restore-rw"
)

var pairedIdentityDatabaseCA = regexp.MustCompile(`^identity-restore-[a-z0-9](?:[a-z0-9-]{0,40}[a-z0-9])?$`)

// Render the native provider only against the exact held restore pair. The
// provider has no client ingress until the subsequent guarded replay and
// sign-in probe phases install their individually scoped policies.
func (k client) planPairedFixtureIdentity(run string, authority pairedRestoreAuthority) (object, error) {
	namespace := pairedRestoreNamespace + run
	cluster, err := k.rebindPairedFixtureIdentityDatabase(run, namespace, authority)
	if err != nil {
		return nil, errRefused
	}
	databaseCASecret := str(cluster, "status", "certificates", "serverCASecret")
	names, _ := value(cluster, "status", "certificates", "serverAltDNSNames").([]any)
	if !pairedIdentityDatabaseCA.MatchString(databaseCASecret) || !pairedFixtureDatabaseNameVerified(names) {
		return nil, refusal{"fixture-identity-database-trust"}
	}
	identity := pairedIdentitySelector(run)
	database := object{ownerKey: run, "cnpg.io/cluster": "identity-restore", "cnpg.io/instanceRole": "primary"}
	zone := "." + namespace + ".svc.cluster.local"
	egress := []any{
		object{"toEndpoints": []any{object{"matchLabels": database}}, "toPorts": pairedTCPPorts(5432)},
		pairedDNSRule(pairedIdentityDatabaseHost + zone),
	}
	databaseIngress := []any{object{"fromEndpoints": []any{object{"matchLabels": identity}}, "toPorts": pairedTCPPorts(5432)}}
	items := []object{
		pairedNetworkPolicy("fixture-identity-egress", namespace, run, identity, "egress", egress),
		pairedNetworkPolicy("fixture-identity-database-ingress", namespace, run, database, "ingress", databaseIngress),
		pairedFixtureIdentityService(run, namespace),
		pairedFixtureIdentityDeployment(run, namespace, pairedIdentityServiceName+zone, databaseCASecret, identity),
	}
	return object{"apiVersion": "v1", "kind": "List", "items": items}, nil
}

func pairedFixtureDatabaseNameVerified(names []any) bool {
	for _, name := range names {
		if name == pairedIdentityDatabaseHost {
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
		return nil, errRefused
	}
	if _, err := k.pairedRestoreCluster(run, namespace, "portal-restore", authority.Portal); err != nil {
		return nil, errRefused
	}
	cluster, err := k.pairedRestoreCluster(run, namespace, "identity-restore", authority.Identity)
	if err != nil || !k.pairedFixtureHoldActive(run, namespace, hold) {
		return nil, errRefused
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
	pods, err := k.list(namespace, "pods")
	if err != nil {
		return false
	}
	for _, pod := range pods {
		if str(pod, "metadata", "labels", ownerKey) == run &&
			str(pod, "metadata", "labels", "app.kubernetes.io/component") == "customer-identity" {
			return false
		}
	}
	return true
}

func pairedFixtureIdentityDeployment(run, namespace, domain, databaseCASecret string, identity object) object {
	pod := object{
		"automountServiceAccountToken": false, "enableServiceLinks": false,
		"dnsConfig": object{"options": []any{object{"name": "ndots", "value": "1"}}},
		"securityContext": object{
			"runAsNonRoot": true, "runAsUser": 1000, "runAsGroup": 1000, "fsGroup": 1000,
			"seccompProfile": object{"type": "RuntimeDefault"},
		},
		"volumes": []any{
			object{"name": "tls", "secret": object{
				"secretName": "paired-fixture-identity-tls", "defaultMode": 0440, "items": []any{
					object{"key": "tls.crt", "path": "tls.crt"}, object{"key": "tls.key", "path": "tls.key"},
				},
			}},
			object{"name": "master-key", "secret": object{
				"secretName": "paired-fixture-identity-master", "defaultMode": 0440,
				"items": []any{object{"key": "masterkey", "path": "masterkey"}},
			}},
			object{"name": "database-ca", "secret": object{
				"secretName": databaseCASecret, "defaultMode": 0440, "items": []any{object{"key": "ca.crt", "path": "ca.crt"}},
			}},
		},
		"containers": []any{object{
			"name": "identity", "image": pairedFixtureIdentityImage,
			"args":  []any{"start", "--tlsMode", "enabled", "--masterkeyFile", "/run/fixture-masterkey/masterkey"},
			"env":   pairedFixtureIdentityEnvironment(domain),
			"ports": []any{object{"name": "https", "containerPort": pairedProviderPort}},
			"readinessProbe": object{
				"exec": object{"command": []any{"/app/zitadel", "ready"}}, "periodSeconds": 5, "timeoutSeconds": 3,
			},
			"resources": object{
				"requests": object{"cpu": "100m", "memory": "128Mi"}, "limits": object{"memory": "512Mi"},
			},
			"securityContext": object{
				"allowPrivilegeEscalation": false, "readOnlyRootFilesystem": true, "capabilities": object{"drop": []any{"ALL"}},
			},
			"volumeMounts": []any{
				object{"name": "tls", "mountPath": "/run/fixture-tls", "readOnly": true},
				object{"name": "master-key", "mountPath": "/run/fixture-masterkey", "readOnly": true},
				object{"name": "database-ca", "mountPath": "/run/fixture-db-ca", "readOnly": true},
			},
		}},
	}
	return object{
		"apiVersion": "apps/v1", "kind": "Deployment", "metadata": metadata(pairedIdentityServiceName, namespace, run),
		"spec": object{
			"replicas": 1, "strategy": object{"type": "Recreate"}, "selector": object{"matchLabels": identity},
			"template": object{"metadata": object{"labels": identity}, "spec": pod},
		},
	}
}

func pairedFixtureIdentityEnvironment(domain string) []any {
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
	}
}
