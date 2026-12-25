package main

import (
	"maps"
	"testing"
)

func TestRustFSReconcilesOnlyOwnedFenceCreation(t *testing.T) {
	tests := []struct {
		name        string
		hasPolicy   bool
		hasBinding  bool
		afterIntent bool
		change      func(policy, binding object)
		refused     bool
	}{
		{name: "lost policy response", afterIntent: true},
		{name: "lost binding response", hasPolicy: true, hasBinding: true},
		{name: "policy before the intent", refused: true},
		{name: "binding before policy receipt", hasBinding: true, afterIntent: true, refused: true},
		{name: "binding for another policy UID", hasPolicy: true, hasBinding: true, refused: true,
			change: func(_ object, binding object) {
				value(binding, "metadata", "ownerReferences").([]any)[0].(object)["uid"] = rustFSFixtureUID(28)
			}},
		{name: "foreign installation owner", afterIntent: true, refused: true,
			change: func(policy, _ object) {
				valueObject(policy, "metadata")["annotations"] = object{rustFSCopyOwner: "foreign"}
			}},
		{name: "different live policy", afterIntent: true, refused: true,
			change: func(policy, _ object) {
				valueObject(policy, "spec")["failurePolicy"] = "Ignore"
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, r := rustFSActivationFixture(t)
			policies, err := rustFSCopyPolicies(r)
			if err != nil {
				t.Fatal(err)
			}
			desired := policies[1]
			existing := maps.Clone(desired)
			existing["metadata"] = maps.Clone(valueObject(desired, "metadata"))
			existing["spec"] = maps.Clone(valueObject(desired, "spec"))
			meta := valueObject(existing, "metadata")
			meta["uid"], meta["resourceVersion"] = r.ConsumerFence.PolicyUID, "37"
			var receipt, wanted benchmarkFenceReceipt
			wanted.PolicyUID = r.ConsumerFence.PolicyUID
			if tt.hasPolicy {
				receipt.PolicyUID = r.ConsumerFence.PolicyUID
			}
			var binding object
			if tt.hasBinding {
				binding = benchmarkDenyBinding(text(desired, "metadata", "name"), r.ConsumerFence.PolicyUID)
				meta := valueObject(binding, "metadata")
				meta["uid"], meta["resourceVersion"] = r.ConsumerFence.BindingUID, "38"
				meta["annotations"] = object{rustFSCopyOwner: r.Run + ":" + r.Source}
				wanted.BindingUID = r.ConsumerFence.BindingUID
			}
			if tt.change != nil {
				tt.change(existing, binding)
			}
			observed, err := rustFSObservedFence(r, desired, receipt, existing, binding, tt.afterIntent)
			if tt.refused {
				if err == nil || observed != (benchmarkFenceReceipt{}) {
					t.Fatal("foreign, changed or premature fence was accepted")
				}
			} else if err != nil || observed != wanted {
				t.Fatalf("the exact fence must recover its identity: %v, %v", observed, err)
			}
		})
	}
}
