package main

import (
	"strings"
	"testing"
)

func TestRustFSCopyReleasePausePreservesExistingCustody(t *testing.T) {
	run, source := "12345678907", strings.Repeat("c", 40)
	release := rustFSServingFixture().release
	id := benchmarkIdentity(release)
	valueObject(release, "metadata")["annotations"] = object{"unrelated.example.test/marker": "retained"}
	changes, err := rustFSReleasePauseChanges(release, id, run, source)
	if err != nil || len(changes) != 2 {
		t.Fatalf("the exact ready release should admit the scoped pause: %v", err)
	}
	annotations := valueObject(changes[0], "value")
	if text(annotations, "unrelated.example.test/marker") != "retained" ||
		text(annotations, rustFSCopyOwner) != run+":"+source || text(annotations, fluxReconcileAnnotation) != "disabled" {
		t.Fatal("the pause must preserve the release's unrelated annotations")
	}
	valueObject(release, "metadata")["annotations"] = annotations
	valueObject(release, "spec")["suspend"] = true
	if _, err := rustFSReleaseResumeChanges(release, id, "12345678908", source, false); err == nil {
		t.Fatal("a different recovery run must not clear the owned pause")
	}
	for _, explicit := range []bool{false, true} {
		restore, err := rustFSReleaseResumeChanges(release, id, run, source, explicit)
		if err != nil || len(restore) != 4 ||
			text(valueObject(restore[2], "value"), "unrelated.example.test/marker") != "retained" ||
			value(restore[2], "value", rustFSCopyOwner) != nil ||
			value(restore[2], "value", fluxReconcileAnnotation) != nil ||
			(explicit && (text(restore[3], "op") != "replace" || value(restore[3], "value") != false)) ||
			(!explicit && text(restore[3], "op") != "remove") {
			t.Fatalf("the exact pause was not restored to its recorded setting: %v", err)
		}
	}
}

func TestRustFSCopyReleaseCustodyAllowsOnlyTheOwnedSuspendChange(t *testing.T) {
	_, record := rustFSActivationFixture(t)
	release := rustFSServingFixture().release
	digest, err := rustFSReleaseSpecDigest(release)
	if err != nil {
		t.Fatal(err)
	}
	record.ReleaseSpec = digest
	annotations := rustFSCopyAnnotations(release, record.Run, record.Source)
	annotations[fluxReconcileAnnotation] = "disabled"
	valueObject(release, "metadata")["annotations"] = annotations
	valueObject(release, "spec")["suspend"] = true
	if !rustFSOwnsRecordedPause(release, record) {
		t.Fatal("the recorded desired release must survive its owned suspend flag")
	}
	valueObject(release, "spec")["postRenderers"] = []any{object{"changed": true}}
	if rustFSOwnsRecordedPause(release, record) {
		t.Fatal("the owned flags cannot make a different desired release eligible")
	}
}

func TestRustFSCopyWaitsForTheOwnedWriterToQuiesce(t *testing.T) {
	run, source := "12345678907", strings.Repeat("c", 40)
	fixture := rustFSServingFixture()
	serving, err := rustFSSourceIdentity(fixture)
	if err != nil {
		t.Fatal(err)
	}
	deployment := fixture.deployment
	if changes, err := rustFSStopDeploymentChanges(deployment, serving, run, source); err != nil || len(changes) != 3 {
		t.Fatalf("the exact original writer could not be bound for scale-down: %v", err)
	}
	valueObject(deployment, "metadata")["annotations"] = rustFSCopyAnnotations(deployment, run, source)
	generation := float64(serving.Generation + 1)
	valueObject(deployment, "metadata")["generation"] = generation
	valueObject(deployment, "spec")["replicas"] = float64(0)
	if rustFSQuietDeployment(deployment, serving, run, source) {
		t.Fatal("quiescence cannot precede the controller's stop observation")
	}
	deployment["status"] = object{"observedGeneration": generation, "terminatingReplicas": float64(1)}
	if rustFSQuietDeployment(deployment, serving, run, source) {
		t.Fatal("a still terminating replica must block the copy")
	}
	deployment["status"] = object{"observedGeneration": generation}
	if !rustFSQuietDeployment(deployment, serving, run, source) {
		t.Fatal("the owned zero-replica writer should qualify after complete quiescence")
	}
}
