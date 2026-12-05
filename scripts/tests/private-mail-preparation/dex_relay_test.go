package preparation_test

import (
	"reflect"
	"slices"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestMailDexRelayHasOnePrivateDestination(t *testing.T) {
	const name = "private-mail-dex-relay"
	const hostname = "dex.${domain}"
	objects := render(t, "k8s/providers/hetzner/apps/mail")
	service := mapping(t, object(t, objects, "Service", name)["spec"])
	deployment := mapping(t, object(t, objects, "Deployment", name)["spec"])
	template := mapping(t, deployment["template"])
	labels := mapping(t, mapping(t, template["metadata"])["labels"])
	pod := mapping(t, template["spec"])
	policy := mapping(t, object(t, objects, "CiliumNetworkPolicy", name)["spec"])
	if labels["app.kubernetes.io/name"] != name || service["type"] != "ClusterIP" ||
		service["clusterIP"] != "10.96.0.41" || service["externalIPs"] != nil ||
		deployment["replicas"] != 2 || pod["automountServiceAccountToken"] != false ||
		!reflect.DeepEqual(service["selector"], labels) ||
		!reflect.DeepEqual(mapping(t, policy["endpointSelector"])["matchLabels"], labels) {
		t.Fatal("relay must be a private, credential-free service with matching pod and policy selectors")
	}
	ports := sequence(t, service["ports"])
	if !reflect.DeepEqual(ports, []any{map[string]any{"name": "tls", "port": 443, "targetPort": "tls", "protocol": "TCP"}}) {
		t.Fatal("relay service must publish only its TLS listener")
	}
	ingress := sequence(t, policy["ingress"])
	mailSelector := []any{map[string]any{"matchLabels": map[string]any{
		"k8s:io.kubernetes.pod.namespace": "private-mail", "app": "private-mail",
	}}}
	relayTLS := []any{map[string]any{"ports": []any{map[string]any{"port": "8443", "protocol": "TCP"}}}}
	if !reflect.DeepEqual(ingress, []any{map[string]any{"fromEndpoints": mailSelector, "toPorts": relayTLS}}) {
		t.Fatal("only the mail server may reach the relay listener")
	}
	egress := sequence(t, policy["egress"])
	if len(egress) != 2 {
		t.Fatal("relay must have only the Dex and DNS egress rules")
	}
	hostRule := []any{map[string]any{"matchName": hostname}}
	dial := mapping(t, egress[0])
	if !reflect.DeepEqual(dial, map[string]any{"toFQDNs": hostRule, "toPorts": []any{map[string]any{
		"ports": []any{map[string]any{"port": "443", "protocol": "TCP"}},
	}}}) {
		t.Fatal("relay may connect only to Dex over TLS")
	}
	dns := map[string]any{
		"toEndpoints": []any{map[string]any{"matchLabels": map[string]any{
			"k8s:io.kubernetes.pod.namespace": "kube-system", "k8s-app": "kube-dns",
		}}},
		"toPorts": []any{map[string]any{
			"ports": []any{map[string]any{"port": "53", "protocol": "UDP"}, map[string]any{"port": "53", "protocol": "TCP"}},
			"rules": map[string]any{"dns": hostRule},
		}},
	}
	if !reflect.DeepEqual(egress[1], dns) {
		t.Fatal("relay may resolve only the Dex name through cluster DNS")
	}
	var envoy map[string]any
	config := mapping(t, object(t, objects, "ConfigMap", name)["data"])
	if err := yaml.Unmarshal([]byte(stringField(t, config, "envoy.yaml")), &envoy); err != nil {
		t.Fatal(err)
	}
	resources := mapping(t, envoy["static_resources"])
	listeners := sequence(t, resources["listeners"])
	cluster := sequence(t, resources["clusters"])
	listener := mapping(t, listeners[0])
	chains := sequence(t, listener["filter_chains"])
	chain := mapping(t, chains[0])
	match := mapping(t, chain["filter_chain_match"])
	if envoy["admin"] != nil || len(listeners) != 1 || len(cluster) != 1 || len(chains) != 1 ||
		listener["default_filter_chain"] != nil || !reflect.DeepEqual(match, map[string]any{
		"transport_protocol": "tls", "server_names": []any{hostname},
	}) {
		t.Fatal("relay may accept only the exact TLS server name")
	}
	upstream := mapping(t, cluster[0])
	filters := sequence(t, chain["filters"])
	proxy := mapping(t, filters[0])
	if chain["transport_socket"] != nil || upstream["transport_socket"] != nil || len(filters) != 1 ||
		proxy["name"] != "envoy.filters.network.tcp_proxy" ||
		mapping(t, proxy["typed_config"])["cluster"] != upstream["name"] {
		t.Fatal("relay must pass through the TLS handshake to the pinned origin")
	}
	backend := mapping(t, upstream["load_assignment"])
	endpoints := sequence(t, backend["endpoints"])
	upstreams := sequence(t, mapping(t, endpoints[0])["lb_endpoints"])
	socket := mapping(t, mapping(t, mapping(t, upstreams[0])["endpoint"])["address"])
	if len(endpoints) != 1 || len(upstreams) != 1 ||
		!reflect.DeepEqual(socket["socket_address"], map[string]any{"address": hostname, "port_value": 443}) {
		t.Fatal("relay must forward TLS unchanged to the single Dex origin")
	}
}

func TestMailUsesPrivateRelayForThePublicIssuer(t *testing.T) {
	const hostname = "dex.${domain}"
	objects := render(t, "k8s/providers/hetzner/apps/mail")
	service := mapping(t, object(t, objects, "Service", "private-mail-dex-relay")["spec"])
	sts := object(t, objects, "StatefulSet", "private-mail")
	pod := mapping(t, mapping(t, mapping(t, sts["spec"])["template"])["spec"])
	want := []any{map[string]any{"ip": service["clusterIP"], "hostnames": []any{hostname}}}
	if !reflect.DeepEqual(pod["hostAliases"], want) {
		t.Fatal("only the mail pod must resolve the public issuer to the private relay")
	}
	for _, initializer := range sequence(t, pod["initContainers"]) {
		container := mapping(t, initializer)
		if container["name"] == "configure" &&
			slices.Contains(sequence(t, container["args"]), any("--oidc-issuer=https://"+hostname)) {
			return
		}
	}
	t.Fatal("mail must continue to configure the original public issuer for TLS and token validation")
}
