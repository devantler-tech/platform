package preparation_test

import "testing"

// A StatefulSet never replaces a Pod that is not ready, also not after a revert. It does
// replace a failed one, and only an init container that may not restart fails its Pod.
// The server itself restarts in place.
func TestAFailedStartIsReplacedByTheDeployedTemplate(t *testing.T) {
	for _, path := range []string{"k8s/providers/hetzner/apps"} {
		spec := mapping(t, object(t, render(t, path), "StatefulSet", "private-mail")["spec"])
		if policy := spec["podManagementPolicy"]; policy != nil && policy != "OrderedReady" {
			t.Fatalf("%s: the policy cannot change on the live object", path)
		}
		if strategy, ok := spec["updateStrategy"].(map[string]any); ok && strategy["type"] != "RollingUpdate" {
			t.Fatalf("%s: a failed Pod must come back from the deployed template", path)
		}
		pod := mapping(t, mapping(t, spec["template"])["spec"])
		if policy := pod["restartPolicy"]; policy != nil && policy != "Always" {
			t.Fatalf("%s: the Pod's policy must leave the server to restart", path)
		}
		for _, item := range sequence(t, pod["initContainers"]) {
			if container := mapping(t, item); container["restartPolicy"] != "Never" || container["restartPolicyRules"] != nil {
				t.Errorf("%s: %v restarts in place", path, container["name"])
			} else if container["terminationMessagePolicy"] != "FallbackToLogsOnError" {
				t.Errorf("%s: the status does not say why %v failed", path, container["name"])
			}
		}
		for _, item := range sequence(t, pod["containers"]) {
			if container := mapping(t, item); container["restartPolicy"] != nil {
				t.Errorf("%s: %v must restart with the Pod", path, container["name"])
			}
		}
	}
}
