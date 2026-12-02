package main

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"
)

func TestHeldEntryProbeOnlyPermitsEgressToTheRestoredEntryListeners(t *testing.T) {
	run := fixturePairedRun
	resources := pairedFixtureEntryProbePlan(run)
	probe, policy := resources[0], resources[1]
	pod, _ := probe["spec"].(object)
	egress, _ := value(policy, "spec", "egress").([]any)
	labels := value(policy, "spec", "endpointSelector", "matchLabels").(object)
	if len(egress) != 3 || value(policy, "spec", "ingress") != nil || len(labels) != 2 || labels[ownerKey] != run ||
		pod["automountServiceAccountToken"] != false || pod["volumes"] != nil {
		t.Fatal("the fixture probe gained unrelated access or credentials")
	}
	for i, entry := range egress {
		rule := entry.(object)
		targets := rule["toEndpoints"].([]any)
		selector := targets[0].(object)["matchLabels"].(object)
		if len(rule) != 2 || len(targets) != 1 || selector[ownerKey] != run ||
			selector["app.kubernetes.io/component"] != pairedEntryListeners[i].workload.component {
			t.Fatal("the held probe reaches something other than the exact fixture listener")
		}
	}
}

func TestHeldEntryProbeBindsTheAdmittedPortlessPod(t *testing.T) {
	run := fixturePairedRun
	uid := brokerTestUID(92)
	plan := pairedFixtureEntryProbePlan(run)[0]
	for _, withListener := range []bool{false, true} {
		live := normalizePairedFixture(t, plan)
		live["metadata"].(object)["uid"] = uid
		spec := live["spec"].(object)
		spec["nodeName"] = "fixture-test-node"
		if withListener {
			spec["containers"].([]any)[0].(object)["ports"] = []any{object{"containerPort": 8443}}
		}
		live["status"] = object{
			"phase": "Running", "podIP": "10.1.1.10",
			"conditions":        []any{object{"type": "Ready", "status": "True"}},
			"containerStatuses": []any{object{"name": "probe", "ready": true, "imageID": pairedEntryProbeImage}},
		}
		response, err := json.Marshal(live)
		if err != nil {
			t.Fatal(err)
		}
		k := client{ctx: t.Context(), command: func(_ context.Context, args []string, input []byte) ([]byte, error) {
			if len(input) != 0 || !slices.Contains(args, "get") || !slices.Contains(args, pairedEntryProbeName) {
				t.Fatal("expected a read of the held entry probe")
			}
			return response, nil
		}}
		got, err := k.boundFixtureEntryProbe(run, uid, plan)
		if withListener {
			if err == nil {
				t.Fatal("accepted a probe with an unplanned listener")
			}
		} else if err != nil || got.uid != uid || got.node != "fixture-test-node" {
			t.Fatalf("rejected the admitted credential-free probe: %v", err)
		}
	}
}

func TestHeldEntryDenialRequiresTheExactDestinationEvent(t *testing.T) {
	started := time.Date(2026, 12, 2, 20, 1, 0, 0, time.UTC)
	from := pairedEntryProbePod{name: "fixture-held-entry-probe", address: "10.1.1.10", node: "source-node"}
	target := pairedEntryProbePod{name: "portal-restore-fixture", address: "10.1.1.20", node: "destination-node"}
	for _, fault := range []string{"", "successful connection", "no flow", "source egress", "wrong destination", "missing events"} {
		t.Run(fault, func(t *testing.T) {
			k := client{ctx: t.Context(), command: func(_ context.Context, args []string, input []byte) ([]byte, error) {
				if len(input) != 0 || !slices.Contains(args, "exec") {
					t.Fatal("observer attempted an unrelated action")
				}
				if slices.Contains(args, "curl") || slices.Contains(args, from.name) {
					if !slices.Contains(args, "https://10.1.1.20:8443/healthz") {
						t.Fatal("probe did not use the fixed private endpoint")
					}
					if fault == "successful connection" {
						return []byte("FIXTURE_ENTRY_CURL=0\n"), nil
					}
					return []byte("FIXTURE_ENTRY_CURL=28\n"), nil
				}
				if !slices.Contains(args, "hubble") || !slices.Contains(args, "cilium-receiving") {
					t.Fatal("observer did not read the receiving agent")
				}
				if fault == "no flow" {
					return nil, nil
				}
				direction, address := "INGRESS", target.address
				if fault == "source egress" {
					direction = "EGRESS"
				}
				if fault == "wrong destination" {
					address = "10.1.1.70"
				}
				result, err := json.Marshal(object{"flow": object{
					"verdict": "DROPPED", "drop_reason_desc": "POLICY_DENIED", "traffic_direction": direction,
					"time": started.Add(time.Second).Format(time.RFC3339Nano), "node_name": target.node,
					"source":      object{"namespace": fixturePairedNamespace, "pod_name": from.name},
					"destination": object{"namespace": fixturePairedNamespace, "pod_name": target.name},
					"IP":          object{"source": from.address, "destination": address},
					"l4":          object{"TCP": object{"destination_port": 8443, "flags": object{"SYN": true}}},
				}})
				if fault == "missing events" {
					result = append(result, []byte(`{"lost_events":{}}`)...)
				}
				return result, err
			}}
			count := 0
			now := func() time.Time {
				count++
				return started.Add(time.Duration(count-1) * 2 * time.Second)
			}
			err := k.observePairedFixtureEntryDenial(fixturePairedNamespace, from, target, pairedFixtureGatewayPort,
				"cilium-receiving", target.node, now)
			if (err == nil) != (fault == "") {
				t.Fatalf("unexpected denied connection result for %q: %v", fault, err)
			}
		})
	}
}

func TestEntryHoldRefusesARouteFromAnotherRestoreBeforeAnyCommand(t *testing.T) {
	binding := newPairedReplayEvidenceFixture(t).proof.Binding
	foreign := binding
	foreign.IdentityService.UID = brokerTestUID(92)
	input := pairedFixtureHeldEntryInput{
		Import:   pairedFixtureImportReceipt{Imported: true, Binding: binding, Source: pairedFixtureSourceReceipt{Run: binding.Run}},
		Identity: pairedFixtureIdentityStart{Binding: binding}, Broker: pairedFixtureBrokerStart{Binding: foreign},
		Gateway: pairedFixtureGatewayStart{pairedFixturePortalStart: pairedFixturePortalStart{Binding: binding}},
	}
	k := client{ctx: t.Context(), command: func(_ context.Context, args []string, input []byte) ([]byte, error) {
		t.Fatal("foreign fixture entered the cluster command path")
		return nil, nil
	}}
	if err := k.verifyPairedFixtureEntryHold(binding.Run, input); err == nil {
		t.Fatal("unexpected proof for an unbound broker")
	}
}
