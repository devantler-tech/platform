package main

// cspell:words ciliumnetworkpolicies networkpolicies

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
)

func TestPairedFixtureReplaySequenceRequiresTheOriginalHoldBeforeProjection(t *testing.T) {
	tests := []struct {
		name string
		want refusal
	}{
		{name: "foreign entry", want: refusal{"fixture-replay-sequence-binding"}},
		{name: "foreign guard", want: refusal{"fixture-replay-sequence-binding"}},
		{name: "reused probe UID", want: refusal{"fixture-replay-sequence-binding"}},
		{name: "replaced entry policy", want: refusal{"fixture-replay-sequence-hold"}},
		{name: "extra allow policy", want: refusal{"fixture-replay-sequence-hold"}},
		{name: "missing journal", want: refusal{"fixture-replay-journal-scope"}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := newPairedReplayEvidenceFixture(t)
			binding := f.proof.Binding
			input := pairedFixtureReplaySequenceInput{
				Entry: pairedFixtureHeldEntryInput{
					Import: pairedFixtureImportReceipt{
						Imported: true, Binding: binding,
						Source: pairedFixtureSourceReceipt{Run: binding.Run, Image: f.proof.Image},
					},
					Identity: pairedFixtureIdentityStart{Binding: binding},
					Broker:   pairedFixtureBrokerStart{Binding: binding},
					Gateway: pairedFixtureGatewayStart{
						pairedFixturePortalStart: pairedFixturePortalStart{Binding: binding},
					},
				},
				Guard:          pairedFixtureGuardStart{Binding: binding},
				ProbePolicyUID: brokerTestUID(55),
				JournalScope:   f.proof.JournalScope,
			}
			probe := pairedFixtureEntryProbePlan(binding.Run)[1]
			live := heldFixtureTestPolicyObjects(binding, probe)
			probe["metadata"].(object)["uid"] = input.ProbePolicyUID
			switch test.name {
			case "foreign entry":
				input.Entry.Gateway.Binding.NamespaceUID = brokerTestUID(80)
			case "foreign guard":
				input.Guard.Binding.NamespaceUID = brokerTestUID(80)
			case "reused probe UID":
				input.ProbePolicyUID = binding.Policy.UID
			case "replaced entry policy":
				probe["metadata"].(object)["uid"] = brokerTestUID(54)
			case "extra allow policy":
				extra := pairedFixtureEntryProbePlan(binding.Run)[1]
				meta := extra["metadata"].(object)
				meta["name"], meta["uid"], meta["generation"] = "unexpected-allow", brokerTestUID(54), 1
				live = append(live, extra)
			}
			generated := generatedFixtureTestPolicies(t, binding)
			live = append(live, generated[:3]...)
			observe := f.client.command
			f.client.command = func(ctx context.Context, args []string, payload []byte) ([]byte, error) {
				command := args[3:]
				switch {
				case slices.Equal(command, []string{"--namespace", fixturePairedNamespace, "get", "networkpolicies.networking.k8s.io", "-o", "json"}):
					return json.Marshal(object{"items": generated[3:]})
				case slices.Equal(command, []string{"--namespace", fixturePairedNamespace, "get", "ciliumnetworkpolicies.cilium.io", "-o", "json"}):
					return json.Marshal(object{"items": live})
				case len(command) > 0 && command[0] == "create":
					t.Fatal("an incomplete replay request created a cluster resource")
				}
				return observe(ctx, args, payload)
			}
			root, err := os.OpenRoot(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = root.Close() })

			result, err := f.client.replayPairedFixtureRemoval(fixturePairedRun, input, root, root)
			if err != test.want || result != (pairedFixturePostReplayEntryInput{}) {
				t.Fatalf("replay returned evidence without admission or gave the wrong refusal: %v", err)
			}
		})
	}
}

func TestPairedFixtureRehearsalCannotProduceEvidenceAfterReplayRefusal(t *testing.T) {
	k := refusedFixtureKubernetesClient(t)
	source := strings.Repeat("a", 40)
	result, err := k.rehearsePairedFixtureRemoval(fixturePairedRun, source, "amd64",
		pairedFixtureReplaySequenceInput{}, nil, nil, nil)
	if err != (refusal{"fixture-replay-sequence-binding"}) || result != (pairedFixtureSignInVerification{}) {
		t.Fatalf("the rehearsal reported evidence or hid the replay refusal: %v", err)
	}
}
