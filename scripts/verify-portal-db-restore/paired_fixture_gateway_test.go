package main

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestRestoredGatewayProjectsOnlyTheSinglePrivatePortal(t *testing.T) {
	binding := newPairedReplayEvidenceFixture(t).proof.Binding
	secrets, err := pairedFixtureGatewaySecrets(binding)
	if err != nil {
		t.Fatal(err)
	}
	serving, trust := secrets[0], secrets[1]
	host := "portal-restore." + fixturePairedNamespace + ".svc.cluster.local"
	if len(serving["data"].(object)) != 3 || len(trust["data"].(object)) != 1 ||
		!validPairedFixtureIdentityTLS(decodedFixtureSecret(trust, "ca.crt"),
			decodedFixtureSecret(serving, "tls.crt"), decodedFixtureSecret(serving, "tls.key"), host) {
		t.Fatal("gateway did not receive an independent private TLS projection")
	}
	config := object{}
	if err := json.Unmarshal([]byte(decodedFixtureSecret(serving, "envoy.json")), &config); err != nil {
		t.Fatal(err)
	}
	listeners := value(config, "static_resources", "listeners").([]any)
	clusters := value(config, "static_resources", "clusters").([]any)
	if len(listeners) != 1 || len(clusters) != 1 || config["admin"] != nil || config["dynamic_resources"] != nil {
		t.Fatal("gateway has an unexpected listener, upstream, or management surface")
	}
	listener := listeners[0].(object)
	filterChain := listener["filter_chains"].([]any)[0].(object)
	filter := filterChain["filters"].([]any)[0].(object)
	vhost := value(filter, "typed_config", "route_config", "virtual_hosts").([]any)[0].(object)
	upstream := clusters[0].(object)
	if !reflect.DeepEqual(vhost["domains"], []any{host}) ||
		str(upstream, "name") != "restored_portal" || str(upstream, "cluster_type", "name") != "envoy.clusters.dns" ||
		str(filterChain, "transport_socket", "typed_config", "common_tls_context", "tls_params", "tls_minimum_protocol_version") != "TLSv1_2" {
		t.Fatal("the gateway did not restrict routing to the exact HTTPS portal")
	}
	workload := pairedFixtureGatewayDeployment(binding.Run, fixturePairedNamespace)
	pod := value(workload, "spec", "template", "spec").(object)
	volumes := pod["volumes"].([]any)
	if len(volumes) != 1 || str(volumes[0].(object), "secret", "secretName") != pairedFixtureGatewayServing ||
		pod["automountServiceAccountToken"] != false {
		t.Fatal("the gateway acquired credentials outside its own TLS material")
	}
}

func TestRestoredGatewayInstallsNoClientIngressDuringTheHold(t *testing.T) {
	run := fixturePairedRun
	edge := pairedFixtureGatewaySelector(run)
	portal := fixturePortalSelector(run)
	policies := pairedFixtureGatewayPolicies(run, fixturePairedNamespace)
	if !reflect.DeepEqual(value(policies[0], "spec", "endpointSelector", "matchLabels"), edge) ||
		value(policies[0], "spec", "ingress") != nil ||
		!reflect.DeepEqual(value(policies[1], "spec", "endpointSelector", "matchLabels"), portal) ||
		value(policies[1], "spec", "egress") != nil ||
		!reflect.DeepEqual(value(policies[1], "spec", "ingress"),
			[]any{object{"fromEndpoints": []any{object{"matchLabels": edge}}, "toPorts": pairedTCPPorts(fixturePortalPort)}}) {
		t.Fatal("gateway network rules admitted access outside its single restored backend")
	}
}
