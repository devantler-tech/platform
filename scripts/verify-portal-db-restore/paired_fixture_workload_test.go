package main

import "testing"

func TestFixtureDeclaresTheProductionAdmissionSecurityContext(t *testing.T) {
	pod := restrictedFixturePod(65532)
	container := restrictedFixtureContainer()
	if str(pod, "securityContext", "fsGroupChangePolicy") != "OnRootMismatch" ||
		container["runAsNonRoot"] != true ||
		str(container, "seccompProfile", "type") != "RuntimeDefault" ||
		container["seLinuxOptions"] == nil {
		t.Fatal("the fixture must declare its restricted security context before admission")
	}
}

func TestFixtureDeploymentMatchesTheRecommendedLabelAddedByAdmission(t *testing.T) {
	binding := newPairedReplayEvidenceFixture(t).proof.Binding
	selector := object{ownerKey: binding.Run, "app.kubernetes.io/component": pairedIdentityWorkload.component}
	planned := pairedFixtureIdentityDeployment(binding.Run, fixturePairedNamespace,
		"accounts-restore."+fixturePairedNamespace+".svc.cluster.local", "fixture-ca", "127.0.0.1", selector)
	revision := pairedRestoreRevision{UID: brokerTestUID(55), Generation: 1}
	for _, test := range []struct {
		name         string
		label        string
		replaceOwner bool
		extraLabel   bool
		want         bool
	}{
		{name: "original template", want: true},
		{name: "admission adds the workload name", label: pairedIdentityServiceName, want: true},
		{name: "different workload name", label: "unrelated"},
		{name: "unplanned label", label: pairedIdentityServiceName, extraLabel: true},
		{name: "different ownership", label: pairedIdentityServiceName, replaceOwner: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			live := normalizePairedFixture(t, planned)
			live["metadata"].(object)["uid"] = revision.UID
			live["metadata"].(object)["generation"] = float64(revision.Generation)
			labels := value(live, "spec", "template", "metadata", "labels").(object)
			if test.label != "" {
				labels["app.kubernetes.io/name"] = test.label
			}
			if test.replaceOwner {
				labels[ownerKey] = "999999"
			}
			if test.extraLabel {
				labels["unexpected"] = "true"
			}
			if got := pairedFixtureDeploymentMatches(live, planned, binding, revision); got != test.want {
				t.Fatalf("deployment match = %v, want %v", got, test.want)
			}
		})
	}
}
