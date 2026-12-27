package tenanthealth_test

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestFluxStagesWaitForEarlierPhases(t *testing.T) {
	for _, cluster := range []string{"local", "prod"} {
		t.Run(cluster, func(t *testing.T) {
			dependencies, phases := renderedFluxStages(t, cluster)
			for _, name := range []string{"bootstrap", "infrastructure-controllers", "infrastructure", "apps"} {
				if _, exists := dependencies["flux-system/"+name]; !exists {
					t.Errorf("missing required Flux stage flux-system/%s", name)
				}
			}
			const operations = "flux-system/infrastructure-operations"
			if direct, exists := dependencies[operations]; exists {
				if fluxPrerequisites(dependencies, "flux-system/apps")[operations] {
					t.Errorf("apps must reconcile while %s is unavailable", operations)
				}
				if len(direct) != 1 || direct[0] != "flux-system/infrastructure-services" {
					t.Errorf("%s must wait for infrastructure-services", operations)
				}
			}

			for stage, direct := range dependencies {
				for _, dependency := range direct {
					if _, exists := dependencies[dependency]; !exists {
						t.Errorf("Flux stage %s depends on missing stage %s", stage, dependency)
					}
				}
				if fluxPrerequisites(dependencies, stage)[stage] {
					t.Errorf("Flux stage %s participates in a dependency cycle", stage)
				}
			}
			var earlier []string
			for _, phase := range phases {
				for _, stage := range phase {
					prerequisites := fluxPrerequisites(dependencies, stage)
					for _, required := range earlier {
						if !prerequisites[required] {
							t.Errorf("Flux stage %s must wait for %s", stage, required)
						}
					}
				}
				earlier = append(earlier, phase...)
			}
		})
	}
}

func TestBootstrapWaitsForCurrentFluxInstance(t *testing.T) {
	spec := tenantStage(t, "bootstrap")
	if spec["wait"] != true {
		t.Fatal("bootstrap must wait for the FluxInstance")
	}
	for _, check := range []struct {
		name       string
		conditions []any
		want       string
	}{
		{"missing status", nil, "InProgress"},
		{"previous generation", []any{map[string]any{"type": "Ready", "status": "True", "observedGeneration": 1}}, "InProgress"},
		{"stalled current generation", []any{map[string]any{"type": "Stalled", "status": "True", "observedGeneration": 2}}, "Failed"},
		{"current generation", []any{map[string]any{"type": "Ready", "status": "True", "observedGeneration": 2}}, "Current"},
	} {
		t.Run(check.name, func(t *testing.T) {
			status := map[string]any{}
			if check.conditions != nil {
				status["conditions"] = check.conditions
			}
			instance := map[string]any{"metadata": map[string]any{"generation": 2}, "status": status}
			if got := healthOf(t, spec, "fluxcd.controlplane.io", "FluxInstance", instance); got != check.want {
				t.Errorf("bootstrap health is %s, want %s", got, check.want)
			}
		})
	}
}

func renderedFluxStages(t *testing.T, cluster string) (map[string][]string, [4][]string) {
	t.Helper()
	dependencies := make(map[string][]string)
	var phases [4][]string
	for _, object := range render(t, filepath.Join("k8s/clusters", cluster)) {
		if object["kind"] != "Kustomization" || group(object["apiVersion"]) != "kustomize.toolkit.fluxcd.io" {
			continue
		}
		metadata, _ := object["metadata"].(map[string]any)
		name, _ := metadata["name"].(string)
		namespace, _ := metadata["namespace"].(string)
		stage := namespace + "/" + name

		switch {
		case name == "bootstrap-tests", name == "infrastructure-controllers-tests",
			name == "infrastructure-tests", name == "apps-tests", name == "infrastructure-operations":
			// These stages depend on serving layers without gating later phases.
		case name == "khoist":
			// KHoist releases itself, so nothing may wait for it.
		case name == "bootstrap" || strings.HasPrefix(name, "bootstrap-"):
			phases[0] = append(phases[0], stage)
		case name == "infrastructure-controllers":
			phases[1] = append(phases[1], stage)
		case name == "infrastructure" || strings.HasPrefix(name, "infrastructure-"):
			phases[2] = append(phases[2], stage)
		case name == "apps" || strings.HasPrefix(name, "apps-"):
			phases[3] = append(phases[3], stage)
		default:
			t.Errorf("Flux stage %s must use a bootstrap, infrastructure, or apps phase name", stage)
			continue
		}

		if _, exists := dependencies[stage]; exists {
			t.Fatalf("duplicate Flux stage %s", stage)
		}
		dependencies[stage] = nil
		spec, _ := object["spec"].(map[string]any)
		refs, _ := spec["dependsOn"].([]any)
		for _, raw := range refs {
			ref, _ := raw.(map[string]any)
			name, _ := ref["name"].(string)
			depNamespace, _ := ref["namespace"].(string)
			if depNamespace == "" {
				depNamespace = namespace
			}
			dependencies[stage] = append(dependencies[stage], depNamespace+"/"+name)
		}
	}
	return dependencies, phases
}

func fluxPrerequisites(dependencies map[string][]string, stage string) map[string]bool {
	seen := make(map[string]bool)
	pending := append([]string(nil), dependencies[stage]...)
	for len(pending) > 0 {
		dependency := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if seen[dependency] {
			continue
		}
		seen[dependency] = true
		pending = append(pending, dependencies[dependency]...)
	}
	return seen
}
