package main

import "encoding/json"

const (
	pairedFixtureGatewayImage   = "docker.io/envoyproxy/envoy:distroless-v1.40.2@sha256:09ca6f2140a61ad8df11779a4a30d52b48433d444466328494f9188c9c35eded"
	pairedFixtureGatewayPort    = 8443
	pairedFixtureGatewayDir     = "/run/fixture-edge"
	pairedFixtureGatewayServing = "paired-fixture-gateway-serving"
	pairedFixtureGatewayTrust   = "paired-fixture-gateway-trust"
	pairedEnvoyType             = "type.googleapis.com/envoy.extensions."
)

func pairedFixtureGatewaySecrets(binding pairedRestoreBinding) ([2]object, error) {
	host := pairedFixtureHost(pairedFixturePortalAppName, binding.Run)
	ca, cert, key, err := generateFixtureServingTLS(host, "Portal recovery gateway CA")
	if err != nil {
		return [2]object{}, refusal{"fixture-gateway-tls"}
	}
	config, err := json.Marshal(pairedFixtureGatewayConfig(binding.Run, host))
	if err != nil {
		return [2]object{}, refusal{"fixture-gateway-config"}
	}
	namespace := pairedRestoreNamespace + binding.Run
	return [2]object{
		pairedFixtureSecret(binding, namespace, pairedFixtureGatewayServing, "Opaque", map[string]string{
			"envoy.json": string(config), "tls.crt": cert, "tls.key": key,
		}),
		pairedFixtureSecret(binding, namespace, pairedFixtureGatewayTrust, "Opaque", map[string]string{
			"ca.crt": ca,
		}),
	}, nil
}

func pairedFixtureGatewayConfig(run, host string) object {
	return pairedFixtureEdgeConfig(host, pairedFixtureHost(fixturePortalRuntime, run), pairedFixtureGatewayPort, fixturePortalPort,
		object{"prefix": "/"})
}

func pairedFixtureSourceGuardEdgeConfig(run string) object {
	return pairedFixtureGuardEdgeConfig(run, pairedFixtureHost("signed-guard", run), 443)
}

func pairedFixtureGuardEdgeConfig(run, backend string, port int) object {
	return pairedFixtureEdgeConfig(pairedFixtureHost(pairedFixtureGuardService, run), backend, port, pairedFixtureGuardPort,
		object{"path": "/check", "headers": []any{object{
			"name": ":method", "string_match": object{"exact": "POST"},
		}}})
}

func pairedFixtureEdgeConfig(host, backendHost string, port, upstreamPort int, match object) object {
	http := object{
		"@type":       pairedEnvoyType + "filters.network.http_connection_manager.v3.HttpConnectionManager",
		"stat_prefix": "private_portal", "use_remote_address": true, "xff_num_trusted_hops": 0,
		"request_headers_timeout": "5s", "stream_idle_timeout": "30s", "max_request_headers_kb": 32,
		"route_config": object{"name": "held_portal", "virtual_hosts": []any{object{
			"name": "fictional_portal", "domains": []string{host},
			"routes": []any{object{
				"match": match, "route": object{"cluster": "restored_portal", "timeout": "20s"},
			}},
		}}},
		"http_filters": []any{object{"name": "envoy.filters.http.router",
			"typed_config": object{"@type": pairedEnvoyType + "filters.http.router.v3.Router"}}},
	}
	tls := object{
		"@type": pairedEnvoyType + "transport_sockets.tls.v3.DownstreamTlsContext",
		"common_tls_context": object{
			"tls_params": object{"tls_minimum_protocol_version": "TLSv1_2"},
			"tls_certificates": []any{object{
				"certificate_chain": object{"filename": pairedFixtureGatewayDir + "/tls.crt"},
				"private_key":       object{"filename": pairedFixtureGatewayDir + "/tls.key"},
			}},
		},
	}
	listener := object{
		"name": "private_portal", "address": object{"socket_address": object{"address": "0.0.0.0", "port_value": port}},
		"filter_chains": []any{object{
			"transport_socket": object{"name": "envoy.transport_sockets.tls", "typed_config": tls},
			"filters": []any{object{
				"name": "envoy.filters.network.http_connection_manager", "typed_config": http,
			}},
		}},
	}
	backend := object{"socket_address": object{"address": backendHost, "port_value": upstreamPort}}
	upstream := object{
		"name": "restored_portal", "connect_timeout": "2s",
		"cluster_type": object{
			"name": "envoy.clusters.dns",
			"typed_config": object{
				"@type": pairedEnvoyType + "clusters.dns.v3.DnsCluster", "respect_dns_ttl": true,
			},
		},
		"load_assignment": object{
			"cluster_name": "restored_portal",
			"endpoints": []any{object{
				"lb_endpoints": []any{object{"endpoint": object{"address": backend}}},
			}},
		},
	}
	if backendHost == "127.0.0.1" {
		delete(upstream, "cluster_type")
		upstream["type"] = "STATIC"
	}
	return object{"static_resources": object{"listeners": []any{listener}, "clusters": []any{upstream}}}
}
