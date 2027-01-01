package main

import (
	"reflect"
	"testing"
)

// The rehearsals of 24 and 25 December 2026 stopped because the provider's
// probe started a second copy of the provider every five seconds and could not
// finish in three. The probe has to ask the copy that is already running.
func TestProviderProbeAsksTheRunningProvider(t *testing.T) {
	deployment := pairedFixtureIdentityDeployment(fixturePairedRun, fixturePairedNamespace,
		"accounts.example.test", "identity-restore-server", "", object{})
	container := value(deployment, "spec", "template", "spec", "containers").([]any)[0].(object)
	if command := value(container, "readinessProbe", "exec"); command != nil {
		t.Fatalf("the probe starts a program in the provider's container: %v", command)
	}
	want := object{"path": "/debug/ready", "port": "https", "scheme": "HTTPS"}
	if got := value(container, "readinessProbe", "httpGet"); !reflect.DeepEqual(got, want) {
		t.Fatalf("got probe %v, want %v", got, want)
	}
	port := container["ports"].([]any)[0].(object)
	if port["name"] != "https" || port["containerPort"] != pairedProviderPort {
		t.Fatalf("the probe's port is not the provider's listener: %v", port)
	}
}
