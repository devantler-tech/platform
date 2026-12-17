package main

import "testing"

// The autoscaler names a node "<pool>-%x" of a random 63-bit number, which is not
// zero-padded, so about one node in eight has fewer than 16 hex digits.
func TestTemporaryNodeNamesAcceptAnUnpaddedAutoscalerSuffix(t *testing.T) {
	for _, name := range []string{"autoscale-longhorn-v1-593d9e9b9f04c557", "autoscale-longhorn-v1-fe83f9b4f6e73d6", "autoscale-longhorn-v2-7"} {
		if !inventoryTemporaryNode.MatchString(name) {
			t.Errorf("%s was refused", name)
		}
	}
	for _, name := range []string{"autoscale-longhorn-v1-", "autoscale-longhorn-v1-0123456789abcdef0", "autoscale-longhorn-v3-593d9e9b9f04c557"} {
		if inventoryTemporaryNode.MatchString(name) {
			t.Errorf("%s was accepted", name)
		}
	}
}
