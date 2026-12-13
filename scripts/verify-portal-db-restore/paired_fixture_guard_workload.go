package main

const (
	pairedFixtureGuardReaderSecret = "paired-fixture-guard-reader"
	pairedFixtureGuardReaderDir    = "/run/fixture-guard"
	pairedFixtureGuardReaderFile   = pairedFixtureGuardReaderDir + "/reader.json"
)

var pairedGuardWorkload = pairedFixtureWorkload{pairedFixtureGuardService, pairedFixtureGuardService, "guard", "guard"}

func pairedFixtureGuardPolicies(run, namespace string) [3]object {
	guard, provider := pairedFixtureGuardSelector(run), pairedIdentitySelector(run)
	egress := []any{
		object{"toEndpoints": []any{object{"matchLabels": provider}}, "toPorts": pairedTCPPorts(pairedProviderPort)},
		pairedDNSRule(pairedFixtureHost(pairedIdentityServiceName, run)),
	}
	return [3]object{
		pairedNetworkPolicy("fixture-guard-egress", namespace, run, guard, "egress", egress),
		pairedScopedIngress("fixture-guard-provider-ingress", namespace, run, provider, guard, pairedFixtureGatewayPort),
		pairedScopedIngress("fixture-provider-guard-ingress", namespace, run, guard, provider, pairedProviderPort),
	}
}

func pairedFixtureGuardDeployment(run, namespace, image string) object {
	pod := restrictedFixturePod(1000)
	pod["volumes"] = []any{
		object{"name": "serving", "secret": object{"secretName": pairedFixtureGuardServingSecret, "defaultMode": 0440}},
		object{"name": "reader", "secret": object{"secretName": pairedFixtureGuardReaderSecret, "defaultMode": 0440}},
	}
	pod["containers"] = []any{
		object{
			"name": "edge", "image": pairedFixtureGatewayImage,
			"args":  []any{"--config-path", pairedFixtureGatewayDir + "/envoy.json", "--log-level", "warn"},
			"ports": []any{object{"name": "https", "containerPort": pairedFixtureGatewayPort}},
			"readinessProbe": object{
				"tcpSocket": object{"port": "https"}, "periodSeconds": 5, "timeoutSeconds": 3,
			},
			"resources":       pairedFixtureWebResources(),
			"securityContext": restrictedFixtureContainer(),
			"volumeMounts":    []any{object{"name": "serving", "mountPath": pairedFixtureGatewayDir, "readOnly": true}},
		},
		object{
			"name": pairedGuardWorkload.container, "image": image,
			"args":  []any{"--customer-grant-guard-projection", pairedFixtureGuardReaderFile, "--listen", "127.0.0.1:8080"},
			"env":   []any{object{"name": "SSL_CERT_FILE", "value": pairedFixtureGuardReaderDir + "/provider-ca.crt"}},
			"ports": []any{object{"name": "guard", "containerPort": pairedFixtureGuardPort}},
			"readinessProbe": object{
				"exec":          object{"command": []any{"/app/business-site", "--verify-customer-grant-guard-projection", pairedFixtureGuardReaderFile}},
				"periodSeconds": 15, "timeoutSeconds": 10,
			},
			"resources":       pairedFixtureWebResources(),
			"securityContext": restrictedFixtureContainer(),
			"volumeMounts":    []any{object{"name": "reader", "mountPath": pairedFixtureGuardReaderDir, "readOnly": true}},
		},
	}
	return pairedFixtureDeployment(run, namespace, pairedFixtureGuardService, pairedFixtureGuardSelector(run), pod)
}
