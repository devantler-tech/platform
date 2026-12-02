package main

import (
	"regexp"
	"strconv"
)

const (
	pairedPortalPort          = 5432
	pairedProviderServicePort = 443
	pairedProviderPort        = 8443
)

var pairedJournalAccount = regexp.MustCompile(`^[a-f0-9]{32}$`)

// These grants apply only within the paired run. Its independent hold policy
// continues to deny public ingress and traffic to either production namespace.
func pairedReplayNetworkPlan(run, journalAccount string) (object, error) {
	if !digits.MatchString(run) || !pairedJournalAccount.MatchString(journalAccount) {
		return nil, errRefused
	}
	ns := pairedRestoreNamespace + run
	replay := pairedReplayLabels(run)
	replay["io.cilium.k8s.policy.serviceaccount"] = pairedRestoreReader
	portal := pairedPortalSelector()
	portal[ownerKey] = run
	identity := pairedIdentitySelector(run)
	journalHost := journalAccount + ".eu.r2.cloudflarestorage.com"
	zone := "." + ns + ".svc.cluster.local"
	egress := []any{
		object{"toEntities": []any{"kube-apiserver"}},
		object{"toEndpoints": []any{object{"matchLabels": portal}}, "toPorts": pairedTCPPorts(pairedPortalPort)},
		object{"toEndpoints": []any{object{"matchLabels": identity}}, "toPorts": pairedTCPPorts(pairedProviderPort)},
		object{"toFQDNs": []any{object{"matchName": journalHost}}, "toPorts": pairedTCPPorts(443)},
		pairedDNSRule("portal-restore-rw"+zone, "accounts-restore"+zone, journalHost),
	}
	items := []object{
		pairedNetworkPolicy("removal-replay-egress", ns, run, replay, "egress", egress),
		pairedReplayIngress("removal-replay-portal", ns, run, replay, portal, pairedPortalPort),
		pairedReplayIngress("removal-replay-identity", ns, run, replay, identity, pairedProviderPort),
	}
	return object{"apiVersion": "v1", "kind": "List", "items": items}, nil
}

func pairedReplayLabels(run string) object {
	return object{ownerKey: run, "app.kubernetes.io/component": "customer-removal-replay"}
}

func pairedPortalSelector() object {
	return object{"cnpg.io/cluster": "portal-restore", "cnpg.io/instanceRole": "primary"}
}

func pairedIdentitySelector(run string) object {
	return object{ownerKey: run, "app.kubernetes.io/component": "customer-identity"}
}

func pairedReplayIngress(name, ns, run string, replay, service object, port int) object {
	rules := []any{object{"fromEndpoints": []any{object{"matchLabels": replay}}, "toPorts": pairedTCPPorts(port)}}
	return pairedNetworkPolicy(name, ns, run, service, "ingress", rules)
}

func pairedNetworkPolicy(name, ns, run string, selector object, direction string, rules []any) object {
	return object{
		"apiVersion": "cilium.io/v2", "kind": "CiliumNetworkPolicy", "metadata": metadata(name, ns, run),
		"spec": object{"endpointSelector": object{"matchLabels": selector}, direction: rules},
	}
}

func pairedTCPPorts(port int) []any {
	return []any{object{"ports": []any{object{"port": strconv.Itoa(port), "protocol": "TCP"}}}}
}

func pairedDNSRule(names ...string) object {
	rules := make([]any, 0, len(names))
	for _, name := range names {
		rules = append(rules, object{"matchName": name})
	}
	return object{
		"toEndpoints": []any{object{"matchLabels": object{
			"k8s:io.kubernetes.pod.namespace": "kube-system", "k8s-app": "kube-dns",
		}}},
		"toPorts": []any{object{
			"ports": []any{object{"port": "53", "protocol": "UDP"}, object{"port": "53", "protocol": "TCP"}},
			"rules": object{"dns": rules},
		}},
	}
}
