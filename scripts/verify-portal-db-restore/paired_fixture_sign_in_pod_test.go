package main

// cspell:words automount

import (
	"reflect"
	"strings"
	"testing"
)

func TestRestoredSignInWorkloadUsesOnlyItsBoundMountAndNoToken(t *testing.T) {
	run, source := "5678", strings.Repeat("a", 40)
	pod, err := restoredSignInPod(run, source, "amd64")
	if err != nil {
		t.Fatal(err)
	}
	spec, _ := pod["spec"].(object)
	if !matchesPairedResource(pod, "v1", "Pod", run, "portal-recovery-5678", pairedFixtureSignInProbe) ||
		str(pod, "metadata", "labels", "app.kubernetes.io/component") != pairedFixtureSignInProbe ||
		spec["automountServiceAccountToken"] != false || spec["enableServiceLinks"] != false ||
		spec["serviceAccountName"] != pairedFixtureSignInProbe || spec["restartPolicy"] != "Never" ||
		str(spec, "nodeSelector", "kubernetes.io/arch") != "amd64" ||
		str(spec, "nodeSelector", "kubernetes.io/os") != "linux" {
		t.Fatal("the sign-in probe escaped its run, Linux runtime, or identity without a token")
	}
	expectedFiles := []string{"run-id", "customer-password", "gateway.address", "gateway-ca.crt",
		"broker.address", "broker-ca.crt", "identity.address", "identity-ca.crt"}
	volumes := spec["volumes"].([]any)
	secret := value(volumes[0].(object), "secret").(object)
	files := secret["items"].([]any)
	if len(volumes) != 2 || len(files) != len(expectedFiles) ||
		secret["secretName"] != pairedFixtureSignInProbe ||
		!reflect.DeepEqual(volumes[1], object{"name": "program", "emptyDir": object{"sizeLimit": "16Mi"}}) {
		t.Fatal("the pod projected unexpected material or storage")
	}
	for i, filename := range expectedFiles {
		if !reflect.DeepEqual(files[i], object{"key": filename, "path": filename}) {
			t.Fatalf("unexpected file projection at index %d", i)
		}
	}
	container := spec["containers"].([]any)[0].(object)
	if container["image"] != pairedEntryProbeImage || value(container, "securityContext", "readOnlyRootFilesystem") != true ||
		container["ports"] != nil || spec["initContainers"] != nil ||
		!reflect.DeepEqual(container["volumeMounts"], []any{
			object{"name": "inputs", "mountPath": "/run/fixture-sign-in", "readOnly": true},
			object{"name": "program", "mountPath": "/run/fixture-probe"},
		}) {
		t.Fatal("the probe received a writable root, extra executable, or additional mounts")
	}
	environment := container["env"].([]any)
	if len(environment) != 8 || str(environment[0].(object), "name") != "FIXTURE_POD_UID" ||
		str(environment[0].(object), "valueFrom", "fieldRef", "fieldPath") != "metadata.uid" ||
		str(environment[1].(object), "value") != run || str(environment[2].(object), "value") != source {
		t.Fatal("the executable lost its run, source, or admitted pod binding")
	}
}

func TestRestoredSignInWorkloadRefusesAnUnboundInvocation(t *testing.T) {
	for _, tt := range []struct{ run, source, arch string }{
		{"production", strings.Repeat("a", 40), "amd64"},
		{"5678", "main", "amd64"},
		{"5678", strings.Repeat("a", 40), "darwin-amd64"},
	} {
		if pod, err := restoredSignInPod(tt.run, tt.source, tt.arch); err == nil || pod != nil {
			t.Fatal("unbound source, run, or architecture produced a pod")
		}
	}
}
