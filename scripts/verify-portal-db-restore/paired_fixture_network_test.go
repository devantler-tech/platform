package main

// cspell:words ciliumnetworkpolicies networkpolicies

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

func TestPairedFixtureNetworkInventoryRefusesUnplannedIngress(t *testing.T) {
	for _, fault := range []string{"", "extra Cilium policy", "extra standard policy", "changed policy",
		"missing policy", "duplicated policy", "secondary specification", "replaced hold", "partial inventory",
		"changed default deny", "foreign baseline", "missing baseline"} {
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
			baseline := generatedFixtureTestPolicies(t, binding)
			admitted = append(admitted, baseline[:3]...)
			kubePolicies := []object{baseline[3]}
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
			case "changed default deny":
				kubePolicies[0]["spec"].(object)["ingress"] = []any{object{}}
			case "foreign baseline":
				baseline[1]["metadata"].(object)["labels"].(object)["generate.kyverno.io/trigger-uid"] = brokerTestUID(90)
			case "missing baseline":
				admitted = admitted[:len(admitted)-1]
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
			if fault == "partial inventory" || fault == "changed policy" {
				want := "network-policy-changed"
				if fault == "partial inventory" {
					want = "network-policy-read"
				}
				if err := f.client.checkPairedFixtureHeldNetwork(binding); err != (refusal{want}) {
					t.Fatal("expected a separate reason for unreadable and changed policies")
				}
			}
		})
	}
}

func heldFixtureTestPolicyObjects(binding pairedRestoreBinding, extra ...object) []object {
	live := append(pairedFixtureHeldPolicyPlan(binding.Run, fixturePairedNamespace), extra...)
	for index, policy := range live {
		meta := policy["metadata"].(object)
		meta["uid"], meta["generation"] = brokerTestUID(60+index), 1
		if str(policy, "metadata", "name") == isolationPolicy {
			meta["uid"], meta["generation"] = binding.Policy.UID, binding.Policy.Generation
		}
	}
	return live
}

func generatedFixtureTestPolicies(t *testing.T, binding pairedRestoreBinding) []object {
	t.Helper()
	// The pinned output of add-default-deny; test-namespace-defaults.sh proves that
	// the policy generates exactly these objects.
	raw, err := os.ReadFile("../tests/namespace-defaults/expected.yaml")
	if err != nil {
		t.Fatal(err)
	}
	resources := []object{}
	for _, document := range strings.Split(string(raw), "\n---\n") {
		var generated struct {
			APIVersion string
			Kind       string
			Metadata   struct {
				Name   string
				Labels map[string]string
			}
			Spec object
		}
		if err := yaml.Unmarshal([]byte(document), &generated); err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(generated.Kind, "NetworkPolicy") {
			continue
		}
		resources = append(resources, object{
			"apiVersion": generated.APIVersion, "kind": generated.Kind, "spec": generated.Spec,
			"metadata": object{
				"name": generated.Metadata.Name, "namespace": fixturePairedNamespace, "uid": brokerTestUID(80 + len(resources)), "generation": 1,
				"labels": object{
					"app.kubernetes.io/managed-by":     "kyverno",
					"generate.kyverno.io/policy-name":  "add-default-deny",
					"generate.kyverno.io/rule-name":    generated.Metadata.Labels["generate.kyverno.io/rule-name"],
					"generate.kyverno.io/trigger-kind": "Namespace",
					"generate.kyverno.io/trigger-uid":  binding.NamespaceUID,
				},
			},
		})
	}
	if len(resources) != 4 {
		t.Fatal("expected the four generated platform network policies")
	}
	return resources
}
