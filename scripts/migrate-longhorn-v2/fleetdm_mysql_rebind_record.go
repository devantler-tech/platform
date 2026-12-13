package main

type fleetDMRebindCheckpoint struct {
	Policy, Binding, Claim benchmarkResource
	Pending                string
}

func (r fleetDMRebindCheckpoint) valid(record fleetDMCutoverRecord) bool {
	name := "lh-fleetdm-claim-" + record.Run
	zero := benchmarkResource{}
	policy, binding := r.Policy != zero, r.Binding != zero
	if policy && !stageResourceMatches(r.Policy, name, "") ||
		binding && (!policy || !stageResourceMatches(r.Binding, name, "") || r.Binding.UID == r.Policy.UID) {
		return false
	}
	switch record.Phase {
	case "rebind-requested":
		return r.Claim == zero && (r.Pending == "" || r.Pending == "policy" && !policy || r.Pending == "binding" && policy && !binding)
	case "release-claims-requested", "claims-released", "replacement-requested":
		return policy && binding && r.Pending == "" && r.Claim == zero
	case "replacement-created", "replacement-bind-requested", "replacement-bound", "writer-start-requested", "writer-started",
		"serving-v2", "helm-resume-requested", "cutover-completed":
		return policy && binding && r.Pending == "" && stageResourceMatches(r.Claim, fleetDMMySQLClaim, fleetDMNamespace) &&
			r.Claim.UID != record.Witness.Original.Volume.ClaimUID && r.Claim.UID != record.Witness.Stage.Claim.UID
	default:
		return r == (fleetDMRebindCheckpoint{})
	}
}

func (r fleetDMRebindCheckpoint) accepts(next fleetDMRebindCheckpoint) bool {
	expected := r
	switch r.Pending {
	case "":
		switch {
		case r.Policy == (benchmarkResource{}):
			expected.Pending = "policy"
		case r.Binding == (benchmarkResource{}):
			expected.Pending = "binding"
		default:
			return false
		}
	case "policy":
		expected.Policy, expected.Pending = next.Policy, ""
		if expected.Policy == (benchmarkResource{}) {
			return false
		}
	case "binding":
		expected.Binding, expected.Pending = next.Binding, ""
		if expected.Binding == (benchmarkResource{}) {
			return false
		}
	default:
		return false
	}
	return expected == next
}
