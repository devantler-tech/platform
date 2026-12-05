package main

type fleetDMCopyCheckpoint struct {
	Executor, Pending                     string
	Policy, Binding, Isolation, Gate, Pod benchmarkResource
}

func (r fleetDMCopyCheckpoint) resources() []benchmarkResource {
	return []benchmarkResource{r.Policy, r.Binding, r.Isolation, r.Gate, r.Pod}
}

func (r fleetDMCopyCheckpoint) nextAsset() string {
	for i, resource := range r.resources() {
		if resource == (benchmarkResource{}) {
			return fleetDMCopyAssetKeys[i]
		}
	}
	return ""
}

var fleetDMCopyAssetKeys = [...]string{"policy", "binding", "isolation", "gate", "pod"}

func (r fleetDMCopyCheckpoint) valid(run string) bool {
	if !validCorootKeeperFenceUser(r.Executor) || r.Pending != "" && r.Pending != r.nextAsset() {
		return false
	}
	names := [...]string{
		"lh-fleetdm-copy-" + run, "lh-fleetdm-copy-" + run, fleetDMCopyIsolation.Prefix + run,
		fleetDMCopyGate + run, fleetDMCopyPodStem + run,
	}
	namespaces := [...]string{"", "", fleetDMNamespace, fleetDMNamespace, fleetDMNamespace}
	remaining := false
	seen := map[string]bool{}
	for i, resource := range r.resources() {
		if resource == (benchmarkResource{}) {
			remaining = true
			continue
		}
		if remaining || !stageResourceMatches(resource, names[i], namespaces[i]) || seen[resource.UID] {
			return false
		}
		seen[resource.UID] = true
	}
	return true
}

func (r fleetDMCopyCheckpoint) accepts(next fleetDMCopyCheckpoint) bool {
	expected := r
	if r.Pending == "" {
		expected.Pending = r.nextAsset()
		return expected.Pending != "" && expected == next
	}
	switch r.Pending {
	case "policy":
		expected.Policy = next.Policy
	case "binding":
		expected.Binding = next.Binding
	case "isolation":
		expected.Isolation = next.Isolation
	case "gate":
		expected.Gate = next.Gate
	case "pod":
		expected.Pod = next.Pod
	default:
		return false
	}
	expected.Pending = ""
	return expected == next && next.nextAsset() != r.Pending
}
