package main

func fixturePortalSelector(run string) object {
	return object{ownerKey: run, "app.kubernetes.io/component": fixturePortalWorkload.component}
}

func pairedFixturePortalService(run, namespace string) object {
	return object{
		"apiVersion": "v1", "kind": "Service", "metadata": metadata(fixturePortalRuntime, namespace, run),
		"spec": object{"type": "ClusterIP", "selector": fixturePortalSelector(run), "ports": []any{object{
			"name": "http", "protocol": "TCP", "port": fixturePortalPort, "targetPort": fixturePortalPort,
		}}},
	}
}

func matchesFixturePortalService(service object, binding pairedRestoreBinding) bool {
	return pairedServiceRoutesTo(service, binding.Run, pairedRestoreNamespace+binding.Run, fixturePortalRuntime,
		fixturePortalPort, fixturePortalPort, fixturePortalSelector(binding.Run)) &&
		distinctPairedResourceUIDs(binding.NamespaceUID, binding.IdentityService.UID, binding.PortalService.UID, pairedServiceRef(service).UID)
}

func pairedFixturePortalPolicies(run, namespace string) [3]object {
	portal := fixturePortalSelector(run)
	database := pairedPortalSelector()
	database[ownerKey] = run
	broker := pairedFixtureBrokerSelector(run)
	egress := []any{
		object{"toEndpoints": []any{object{"matchLabels": database}}, "toPorts": pairedTCPPorts(pairedPortalPort)},
		object{"toEndpoints": []any{object{"matchLabels": broker}}, "toPorts": pairedTCPPorts(pairedFixtureBrokerPort)},
		pairedDNSRule(pairedFixtureHost(fixturePortalDatabaseHost, run), pairedFixtureHost(pairedFixtureDexServiceName, run)),
	}
	return [3]object{
		pairedNetworkPolicy("fixture-portal-egress", namespace, run, portal, "egress", egress),
		pairedScopedIngress("fixture-portal-database-ingress", namespace, run, portal, database, pairedPortalPort),
		pairedScopedIngress("fixture-portal-broker-ingress", namespace, run, portal, broker, pairedFixtureBrokerPort),
	}
}

func fixturePortalDeployment(run, namespace, image, caSecret string) object {
	host := pairedFixtureHost(pairedFixturePortalAppName, run)
	selector := fixturePortalSelector(run)
	pod := restrictedFixturePod(65532)
	pod["volumes"] = []any{
		object{"name": "settings", "secret": object{
			"secretName": fixturePortalSettingsSecret, "defaultMode": 0440,
		}},
		object{"name": "oidc", "secret": object{
			"secretName": pairedFixturePortalOIDCSecret, "defaultMode": 0440,
		}},
		object{"name": "database-ca", "secret": object{
			"secretName": caSecret, "defaultMode": 0440,
			"items": []any{object{"key": "ca.crt", "path": "ca.crt"}},
		}},
	}
	pod["containers"] = []any{object{
		"name": "portal", "image": image,
		"args": []any{
			"--public", "/app/public", "--listen", "0.0.0.0:8080",
			"--company-disclosure-projection", fixturePortalSettingsDirectory + "/disclosure",
			"--portal-settings-projection", fixturePortalSettingsDirectory + "/settings",
			"--public-host", pairedFixtureHost("site-restore", run), "--portal-host", host,
		},
		"env":             []any{object{"name": "SSL_CERT_FILE", "value": fixturePortalOIDCDirectory + "/ca.crt"}},
		"ports":           []any{object{"name": "http", "containerPort": fixturePortalPort}},
		"readinessProbe":  pairedFixtureHealthProbe("HTTP", "http", host),
		"resources":       pairedFixtureWebResources(),
		"securityContext": restrictedFixtureContainer(),
		"volumeMounts": []any{
			object{"name": "settings", "mountPath": fixturePortalSettingsDirectory, "readOnly": true},
			object{"name": "oidc", "mountPath": fixturePortalOIDCDirectory, "readOnly": true},
			object{"name": "database-ca", "mountPath": fixturePortalDatabaseCADirectory, "readOnly": true},
		},
	}}
	return pairedFixtureDeployment(run, namespace, fixturePortalRuntime, selector, pod)
}
