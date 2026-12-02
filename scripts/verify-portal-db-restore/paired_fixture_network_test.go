package main

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
)

func TestPairedFixtureNetworkInventoryRefusesUnplannedIngress(t *testing.T) {
	for _, fault := range []string{"", "extra Cilium policy", "extra standard policy", "changed policy",
		"missing policy", "duplicated policy", "secondary specification", "replaced hold", "partial inventory"} {
		t.Run(fault, func(t *testing.T) {
			f := newPairedReplayEvidenceFixture(t)
			binding := f.proof.Binding
			wanted := pairedFixtureHeldPolicyPlan(binding.Run, fixturePairedNamespace)
			admitted := make([]object, 0, len(wanted)+1)
			for index, item := range wanted {
				resource := normalizePairedFixture(t, item)
				meta := resource["metadata"].(object)
				meta["uid"], meta["generation"] = brokerTestUID(60+index), float64(1)
				if str(meta, "name") == isolationPolicy {
					meta["uid"] = binding.Policy.UID
					meta["generation"] = float64(binding.Policy.Generation)
				}
				admitted = append(admitted, resource)
			}
			kubePolicies := []object{}
			switch fault {
			case "extra Cilium policy":
				admitted = append(admitted, object{"metadata": object{"name": "unplanned"}})
			case "extra standard policy":
				kubePolicies = append(kubePolicies, object{"metadata": object{"name": "unplanned"}})
			case "changed policy":
				admitted[len(admitted)-1]["spec"].(object)["ingress"] = []any{object{}}
			case "missing policy":
				admitted = admitted[1:]
			case "duplicated policy":
				admitted[1] = admitted[0]
			case "secondary specification":
				admitted[len(admitted)-1]["specs"] = []any{object{"ingress": []any{object{}}}}
			case "replaced hold":
				admitted[0]["metadata"].(object)["uid"] = brokerTestUID(90)
			}
			slices.Reverse(admitted)
			observe := f.client.command
			f.client.command = func(ctx context.Context, args []string, payload []byte) ([]byte, error) {
				if slices.Equal(args[3:], []string{"--namespace", fixturePairedNamespace, "get", "ciliumnetworkpolicies.cilium.io", "-o", "json"}) {
					if fault == "partial inventory" {
						return []byte("{"), nil
					}
					return json.Marshal(object{"items": admitted})
				}
				if slices.Equal(args[3:], []string{"--namespace", fixturePairedNamespace, "get", "networkpolicies.networking.k8s.io", "-o", "json"}) {
					return json.Marshal(object{"items": kubePolicies})
				}
				return observe(ctx, args, payload)
			}
			if accepted := f.client.matchesPairedFixtureHeldNetwork(binding); accepted != (fault == "") {
				t.Fatalf("unexpected held network qualification: %v", accepted)
			}
		})
	}
}
