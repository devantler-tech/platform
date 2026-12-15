package main

import "testing"

func TestCorootApplicationCopyGateRequiresExactOwnedState(t *testing.T) {
	record := corootApplicationCutoverPlanFixture(t)
	record.CopyGate = benchmarkResource{Name: corootApplicationCopyGatePrefix + record.Run,
		Namespace: corootApplicationNamespace, UID: rustFSFixtureUID(132)}
	permit := record.Run + ":" + record.Source
	for _, trial := range []struct {
		name   string
		change func(object)
		want   bool
	}{
		{name: "own gate", change: func(object) {}, want: true},
		{name: "replaced gate", change: func(gate object) { valueObject(gate, "metadata")["uid"] = rustFSFixtureUID(133) }},
		{name: "foreign approval", change: func(gate object) { valueObject(gate, "data")["state"] = permit }},
		{name: "foreign owner", change: func(gate object) {
			valueObject(gate, "metadata", "annotations")[corootApplicationCopyOwner] = "unowned"
		}},
		{name: "extra state", change: func(gate object) { valueObject(gate, "data")["unexpected"] = "value" }},
	} {
		t.Run(trial.name, func(t *testing.T) {
			gate := corootApplicationCopyGate(record.Run, record.Source)
			metadata := valueObject(gate, "metadata")
			metadata["uid"], metadata["resourceVersion"] = record.CopyGate.UID, "10"
			trial.change(gate)
			if got := corootApplicationCopyGateMatches(gate, record, "hold"); got != trial.want {
				t.Fatalf("gate accepted=%v, want %v", got, trial.want)
			}
		})
	}
}

func TestCorootApplicationCopyRejectsAnotherMountOrAttachment(t *testing.T) {
	record := corootApplicationCutoverPlanFixture(t)
	member := record.Stage.Before.Members[0]
	id := benchmarkResource{Name: corootApplicationCopyPodPrefix + record.Run,
		Namespace: corootApplicationNamespace, UID: rustFSFixtureUID(137)}
	pod := func(id benchmarkResource, claims ...string) object {
		var volumes []any
		for _, name := range claims {
			volumes = append(volumes, object{"persistentVolumeClaim": object{"claimName": name}})
		}
		return object{"apiVersion": "v1", "kind": "Pod",
			"metadata": object{"name": id.Name, "namespace": id.Namespace, "uid": id.UID, "resourceVersion": "1"},
			"spec":     object{"volumes": volumes}}
	}
	source, destination := member.Source.Claim, record.Stage.Claim.Name
	copyPod := pod(id, source, destination)
	extra := benchmarkResource{Name: "other", Namespace: id.Namespace, UID: rustFSFixtureUID(138)}
	if !corootApplicationCopySoleConsumer([]object{copyPod}, id, source, destination) ||
		corootApplicationCopySoleConsumer([]object{copyPod, pod(extra, source)}, id, source, destination) ||
		corootApplicationCopySoleConsumer([]object{copyPod, pod(extra, destination)}, id, source, destination) {
		t.Fatal("the sole consumer check accepted an ambiguous claim mount")
	}
	attach := func(name, pv, driver, node, uid string) object {
		return object{"apiVersion": "storage.k8s.io/v1", "kind": "VolumeAttachment",
			"metadata": object{"name": name, "uid": uid, "resourceVersion": "1"},
			"spec":     object{"source": object{"persistentVolumeName": pv}, "attacher": driver, "nodeName": node},
			"status":   object{"attached": true}}
	}
	original := attach("original", member.Source.PV, hetznerCSIDriver, member.Node.Name, rustFSFixtureUID(139))
	target := attach("destination", record.Stage.PV.Name, "driver.longhorn.io", member.Node.Name, rustFSFixtureUID(140))
	unexpected := attach("duplicate", member.Source.PV, hetznerCSIDriver, "other-node", rustFSFixtureUID(141))
	if !corootApplicationCopyAttachments([]object{original, target}, member, record.Stage) ||
		corootApplicationCopyAttachments([]object{original, target, unexpected}, member, record.Stage) ||
		corootApplicationCopyAttachments([]object{target}, member, record.Stage) {
		t.Fatal("the native attachments do not identify the exact two volumes on one worker")
	}
}
