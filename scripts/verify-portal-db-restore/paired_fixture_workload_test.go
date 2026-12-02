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
