package main

import (
	"strings"
	"testing"
)

func TestPostReplayEntryHoldBindsItsPolicyInventoryToTheReplay(t *testing.T) {
	for _, fault := range []string{"", "mismatched entry", "unbound probe policy", "different journal scope"} {
		t.Run(fault, func(t *testing.T) {
			f := newPairedReplayEvidenceFixture(t)
			binding := f.proof.Binding
			imported := pairedFixtureImportReceipt{
				Imported: true, Binding: binding, Source: pairedFixtureSourceReceipt{Run: binding.Run, Image: f.proof.Image},
			}
			input := pairedFixturePostReplayEntryInput{
				Entry: pairedFixtureHeldEntryInput{
					Import: imported, Identity: pairedFixtureIdentityStart{Binding: binding}, Broker: pairedFixtureBrokerStart{Binding: binding},
					Gateway: pairedFixtureGatewayStart{pairedFixturePortalStart: pairedFixturePortalStart{Binding: binding}},
				}, ProbePolicyUID: brokerTestUID(81),
				Removal: pairedFixtureRemovalInput{Import: imported, Replay: f.proof, Receipt: f.digest},
			}
			switch fault {
			case "mismatched entry":
				input.Entry.Import.Binding.PortalService.UID = brokerTestUID(80)
			case "unbound probe policy":
				input.ProbePolicyUID = binding.NamespaceUID
			case "different journal scope":
				input.Removal.Replay.JournalScope = strings.Repeat("c", 64)
			}
			policies, err := f.client.pairedFixturePostReplayPolicies(fixturePairedRun, input)
			if (err == nil) != (fault == "") {
				t.Fatalf("unexpected post-replay qualification: %v", err)
			}
			if fault == "" {
				want := []string{"fixture-entry-probe-egress", "removal-replay-egress", "removal-replay-portal", "removal-replay-identity"}
				if len(policies) != len(want) {
					t.Fatal("post-replay observation admitted unplanned policies")
				}
				for index, policy := range policies {
					if str(policy, "metadata", "name") != want[index] {
						t.Fatal("post-replay observation changed its expected policy inventory")
					}
				}
			}
		})
	}
}
