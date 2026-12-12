package main

import (
	"testing"

	machine "github.com/siderolabs/talos/pkg/machinery/api/machine"
)

func TestCorootApplicationSourceUsageUsesVerifiedProviderCapacity(t *testing.T) {
	record := corootApplicationCutoverPlanFixture(t)
	member := record.Stage.Before.Members[0]
	pod := object{"metadata": object{"name": member.Pod.Name, "namespace": member.Pod.Namespace, "uid": member.Pod.UID},
		"spec": object{"nodeName": member.Node.Name, "volumes": []any{
			object{"name": "data", "persistentVolumeClaim": object{"claimName": member.Source.Claim}},
		}, "containers": []any{object{"volumeMounts": []any{object{"name": "data", "mountPath": "/data"}}}}},
		"status": object{"phase": "Running"}}
	mount, err := corootApplicationSourceMount(member, []object{pod})
	if err != nil || mount.Claim.RequestedBytes != 10*recoveryGiB || member.Source.RequestedBytes != 2*recoveryGiB {
		t.Fatalf("the observed mount did not retain the verified provider/PVC sizes: %v", err)
	}
	devices := map[string]string{member.Source.Handle: "/dev/sdb"}
	stat := &machine.MountStat{MountedOn: "/var/lib/kubelet/pods/" + member.Pod.UID + "/volumes/kubernetes.io~csi/" + member.Source.PV + "/mount",
		Filesystem: "/dev/sdb", Size: 9 * recoveryGiB, Available: 5 * recoveryGiB}
	used, err := matchProviderMounts([]*machine.MountStat{stat}, []providerPodMount{mount}, devices)
	if err != nil || used[member.Source.ClaimUID] != 4*recoveryGiB {
		t.Fatalf("an exact source above the original request was refused: %v", err)
	}
	stat.Size = 11 * recoveryGiB
	if _, err := matchProviderMounts([]*machine.MountStat{stat}, []providerPodMount{mount}, devices); err == nil {
		t.Fatal("a filesystem above the verified provider capacity was accepted")
	}
	valueObject(pod, "metadata")["uid"] = rustFSFixtureUID(132)
	if _, err := corootApplicationSourceMount(member, []object{pod}); err == nil {
		t.Fatal("a different Pod was accepted as the original mount")
	}
}
