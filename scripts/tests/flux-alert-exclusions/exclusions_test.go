// Package fluxalertexclusions checks which Flux messages production does not
// raise as an alert.
package fluxalertexclusions

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"sigs.k8s.io/yaml"
)

func excluded(t *testing.T, message string) bool {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..",
		"k8s", "providers", "hetzner", "infrastructure", "flux-notifications", "alert.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var patterns []string
	for _, document := range bytes.Split(raw, []byte("\n---\n")) {
		var alert struct {
			Kind string `json:"kind"`
			Spec struct {
				ExclusionList []string `json:"exclusionList"`
			} `json:"spec"`
		}
		if err := yaml.Unmarshal(document, &alert); err != nil {
			t.Fatal(err)
		}
		if alert.Kind == "Alert" {
			patterns = append(patterns, alert.Spec.ExclusionList...)
		}
	}
	for _, pattern := range patterns {
		if regexp.MustCompile(pattern).MatchString(message) {
			return true
		}
	}
	return false
}

func TestOnlyInterruptedHealthChecksAreExcluded(t *testing.T) {
	for message, want := range map[string]bool{
		"health check failed after 57.827661133s: context canceled":                                                                   true,
		"health check failed after 1m0.5s: context canceled":                                                                          true,
		"health check failed after 30.1s: timeout waiting for: [Deployment/example/app status: 'InProgress']":                         false,
		"health check failed after 5.2s: failed early due to stalled resources: [HelmRelease/example/app status: 'Failed']":           false,
		"health check failed after 5.2s: failed early due to stalled resources: [Job/example/app status: 'Failed: context canceled']": false,
		"retry: health check failed after 5.2s: context canceled":                                                                     false,
		"health check failed after 5.2s: context canceled, Deployment/example/app not found":                                          false,
		"health check failed after 5.2s: Deployment/example/app: context canceled":                                                    false,
		"kustomize build failed: context canceled":                                                                                    false,
		"Deployment/example/app dry-run failed: Forbidden":                                                                            false,
	} {
		if got := excluded(t, message); got != want {
			t.Errorf("excluded(%q) = %t, want %t", message, got, want)
		}
	}
}
