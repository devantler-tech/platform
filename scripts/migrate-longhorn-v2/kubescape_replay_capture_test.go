package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestKubescapeReplayCaptureRequiresTheCompleteExactManifest(t *testing.T) {
	const raw = `{
		"apiVersion":"spdx.softwarecomposition.kubescape.io/v1beta1",
		"kind":"VulnerabilityManifest",
		"metadata":{"name":"observed-scan","namespace":"kubescape","uid":"22000000-0000-0000-0000-000000000022",
			"resourceVersion":"93","creationTimestamp":"2026-12-15T13:00:00Z"},
		"spec":{"payload":{"source":{"z":9007199254740993,"a":"native"}}}
	}`
	started := time.Date(2026, 12, 15, 14, 0, 0, 0, time.UTC)
	want, err := keeperTemplateSHA(object{"payload": object{"source": object{"a": "native", "z": json.Number("9007199254740993")}}})
	if err != nil {
		t.Fatal(err)
	}
	record, err := qualifyKubescapeScanRecord([]byte(raw), "observed-scan", started)
	if err != nil || record.Expected.SpecHash != want || record.ResourceVersion != "93" {
		t.Fatalf("the exact numeric payload did not round-trip: %v", err)
	}
	invalid := map[string]string{
		"duplicate payload":                 strings.Replace(raw, `"z":9007199254740993`, `"z":1,"z":2`, 1),
		"metadata-only spec":                strings.Replace(raw, `{"z":9007199254740993,"a":"native"}`, "{}", 1),
		"another object":                    strings.Replace(raw, "observed-scan", "other-scan", 1),
		"another namespace":                 strings.Replace(raw, `"namespace":"kubescape"`, `"namespace":"elsewhere"`, 1),
		"observation joined a newer object": strings.Replace(raw, "13:00:00Z", "14:00:00Z", 1),
	}
	for name, input := range invalid {
		t.Run(name, func(t *testing.T) {
			if _, err := qualifyKubescapeScanRecord([]byte(input), "observed-scan", started); err == nil {
				t.Fatal("incomplete or conflicting witness entered the capture")
			}
		})
	}
}

func TestKubescapeWitnessCommandScope(t *testing.T) {
	for _, trial := range []struct {
		name string
		args []string
		want bool
	}{
		{"one manifest", []string{"get", kubescapeManifestResource, "requested-scan", "--output=json", "--namespace=kubescape"}, true},
		{"archive inventory", []string{"get", "backups.velero.io", "--output=json", "--namespace=velero"}, true},
		{"wrong namespace", []string{"get", kubescapeManifestResource, "requested-scan", "--output=json", "--namespace=default"}, false},
		{"scoped manifest inventory", []string{"get", kubescapeManifestResource, "--output=json", "--namespace=kubescape"}, true},
		{"all manifest namespaces", []string{"get", kubescapeManifestResource, "--output=json", "--all-namespaces"}, false},
		{"pod exec", []string{"exec", "storage-pod", "--namespace=kubescape", "--", "true"}, false},
		{"write", []string{"delete", "pods", "storage-pod", "--namespace=kubescape"}, false},
		{"secrets", []string{"get", "secrets", "--output=json", "--namespace=kubescape"}, false},
		{"internal flag", []string{"get", kubescapeManifestResource, "--token", "--output=json", "--namespace=kubescape"}, false},
	} {
		t.Run(trial.name, func(t *testing.T) {
			args := append([]string{"--context=admin@prod", "--request-timeout=20s"}, trial.args...)
			if got := kubescapeWitnessReadAllowed("admin@prod", "kubectl", args...); got != trial.want {
				t.Fatalf("request allowed=%t want=%t", got, trial.want)
			}
		})
	}
}
