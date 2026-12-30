package main

import (
	"os"
	"strings"
	"testing"
)

func TestStreamingRecoveryCopyMapAdmitsOnlyTheExactStandby(t *testing.T) {
	const entry = `{"ProxyPortNetwork":0,"Flags":192,"AuthRequirement":0,"Precedence":1,"Cookie":0,"Packets":0,"Bytes":0,"Key":{"Prefixlen":64,"Identity":12345,"TrafficDirection":1,"Nexthdr":6,"DestPortNetwork":14357}}`
	const ingressDeny = `{"ProxyPortNetwork":0,"Flags":1,"AuthRequirement":0,"Precedence":2,"Cookie":0,"Packets":0,"Bytes":0,"Key":{"Prefixlen":40,"Identity":0,"TrafficDirection":0,"Nexthdr":0,"DestPortNetwork":0}}`
	tests := []struct {
		name, raw string
		want      bool
	}{
		{name: "one permitted PostgreSQL connection", raw: "[" + entry + "," + ingressDeny + "]", want: true},
		{name: "no permitted connection", raw: "[" + ingressDeny + "]"},
		{name: "additional permitted endpoint", raw: "[" + entry + "," + strings.Replace(entry, "12345", "12346", 1) + "]"},
		{name: "all ports", raw: "[" + strings.NewReplacer("\"Flags\":192", "\"Flags\":64", "\"Prefixlen\":64", "\"Prefixlen\":48", "\"DestPortNetwork\":14357", "\"DestPortNetwork\":0").Replace(entry) + "]"},
		{name: "inbound allow", raw: "[" + strings.Replace(entry, "\"TrafficDirection\":1", "\"TrafficDirection\":0", 1) + "]"},
		{name: "wrong transport", raw: "[" + strings.Replace(entry, "\"Nexthdr\":6", "\"Nexthdr\":17", 1) + "]"},
		{name: "redirect", raw: "[" + strings.Replace(entry, "\"ProxyPortNetwork\":0", "\"ProxyPortNetwork\":81", 1) + "]"},
		{name: "missing flags", raw: "[" + strings.Replace(entry, "\"Flags\":192,", "", 1) + "]"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := verifyCNPGStreamingCopyMap([]byte(tt.raw), 12345); (err == nil) != tt.want {
				t.Fatalf("network acceptance = %t, want %t", err == nil, tt.want)
			}
		})
	}
}

// These two policies allow far more than one database member to every Pod they select.
// Cilium adds the permissions of all policies up, so they must leave the copy Pod out.
func TestNamespacePoliciesLeaveOutTheStreamingCopy(t *testing.T) {
	const selector = "\n  endpointSelector:\n    matchExpressions:\n      - key: k8s:" + cnpgStreamingRunLabel + "\n        operator: DoesNotExist\n"
	for _, path := range []string{"kagent/cilium-network-policy.yaml", "substrate/cilium-network-policy-namespace.yaml"} {
		policy, err := os.ReadFile("../../k8s/bases/infrastructure/" + path)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Count(string(policy), "endpointSelector:") != 1 || !strings.Contains(string(policy), selector) {
			t.Errorf("%s also gives its permissions to the database copy", path)
		}
	}
}
