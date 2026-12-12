package main

import (
	"strings"
	"testing"
	"time"
)

func TestRustFSCopyShutdownFencePinsOneNativeDeletion(t *testing.T) {
	run := "12345678907"
	pod := benchmarkResource{Name: "rustfs-6d55dbc5dc-8sntt", Namespace: rustFSNamespace, UID: rustFSFixtureUID(6)}
	policy, err := rustFSCopyShutdownFence(pod, run)
	if err != nil {
		t.Fatal(err)
	}
	spec := valueObject(policy, "spec")
	rule := valueObject(spec, "matchConstraints")["resourceRules"].([]any)[0].(object)
	operations := value(rule, "operations").([]any)
	condition := value(spec, "matchConditions").([]any)[0].(object)
	check := value(spec, "validations").([]any)[0].(object)
	if len(operations) != 1 || operations[0] != "DELETE" || !strings.Contains(text(condition, "expression"), pod.Name) ||
		!strings.Contains(text(condition, "expression"), pod.UID) ||
		!strings.Contains(text(check, "expression"), "request.options.gracePeriodSeconds == 120") {
		t.Fatal("only a deletion of the exact source Pod with its reviewed grace may be fenced")
	}
	pod.Namespace = "fleetdm"
	if _, err := rustFSCopyShutdownFence(pod, run); err == nil {
		t.Fatal("a different application must not be fenced")
	}
}

func TestRustFSCopyWitnessUsesOnlyTheOriginalClaim(t *testing.T) {
	r := rustFSDetachedCopyFixture()
	serving := rustFSSource{Node: "autoscale-longhorn-v1-1234567890abcdef", Claim: r.Original, PV: r.OriginalPV,
		Volume: r.OriginalVolume, Container: "containerd://" + strings.Repeat("a", 64)}
	pod, err := rustFSMutationMarkerPod(r, serving, "12345678907", strings.Repeat("c", 40))
	if err != nil {
		t.Fatal(err)
	}
	volumes := value(pod, "spec", "volumes").([]any)
	volume := volumes[0].(object)
	if len(volumes) != 1 || text(volume, "persistentVolumeClaim", "claimName") != r.Original.Name ||
		value(volume, "persistentVolumeClaim", "readOnly") != true ||
		text(pod, "spec", "nodeSelector", "kubernetes.io/hostname") != serving.Node {
		t.Fatal("the marker reader must use only the exact original on its serving node")
	}
	foreign := serving
	foreign.Claim = r.Claim
	if _, err := rustFSMutationMarkerPod(r, foreign, "12345678907", strings.Repeat("c", 40)); err == nil {
		t.Fatal("a different claim must not qualify as the native shutdown witness")
	}
	foreign = serving
	foreign.Node = "autoscale-cx43-1234567890abcdef"
	if _, err := rustFSMutationMarkerPod(r, foreign, "12345678907", strings.Repeat("c", 40)); err == nil {
		t.Fatal("an unrelated autoscaler worker must not qualify as a source")
	}
}

func TestRustFSCopyShutdownMarkerMustComeFromTheCurrentEpoch(t *testing.T) {
	started := time.Unix(1796428800, 0).UTC()
	observed := started.Add(time.Minute)
	if stamp, err := rustFSCurrentShutdownMarker("RUSTFS_SHUTDOWN_MARKER=1796428802\n",
		started.Format(time.RFC3339), observed); err != nil || stamp != 1796428802 {
		t.Fatalf("the marker written in the current epoch should qualify: %d %v", stamp, err)
	}
	for _, invalid := range []string{"", "RUSTFS_SHUTDOWN_MARKER=1796428799", "RUSTFS_SHUTDOWN_MARKER=1796428861",
		"RUSTFS_SHUTDOWN_MARKER=1796428802\nextra", "RUSTFS_SHUTDOWN_MARKER=01796428802",
	} {
		if _, err := rustFSCurrentShutdownMarker(invalid, started.Format(time.RFC3339), observed); err == nil {
			t.Fatalf("the unreliable shutdown marker was accepted: %q", invalid)
		}
	}
}
