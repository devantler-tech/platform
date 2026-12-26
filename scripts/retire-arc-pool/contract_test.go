package main

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestProductionRendersTheFailClosedFence(t *testing.T) {
	root := filepath.Join("..", "..")
	command := exec.Command("kubectl", "kustomize", "k8s/providers/hetzner/infrastructure")
	command.Dir = root
	data, err := command.Output()
	if err != nil {
		t.Fatal("cannot render production", err)
	}
	d := yaml.NewDecoder(strings.NewReader(string(data)))
	found := map[string]bool{}
	for {
		var doc map[string]any
		if err := d.Decode(&doc); err != nil {
			if err == io.EOF {
				break
			}
			t.Fatal(err)
		}
		metadata, _ := doc["metadata"].(map[string]any)
		name, _ := metadata["name"].(string)
		if !strings.HasPrefix(name, "restrict-arc-retirement") {
			continue
		}
		if doc["kind"] != "ValidatingPolicy" || found[name] {
			t.Fatal("unexpected or duplicate fence policy", name)
		}
		found[name] = true
		spec := doc["spec"].(map[string]any)
		if spec["failurePolicy"] != "Fail" || !reflect.DeepEqual(spec["validationActions"], []any{"Deny"}) ||
			!reflect.DeepEqual(spec["evaluation"], map[string]any{"background": map[string]any{"enabled": false}}) {
			t.Fatal("rendered fence fails open", name)
		}
		if len(spec["validations"].([]any)) == 0 {
			t.Fatal("fence without a rule", name)
		}
	}
	for _, rule := range []string{"fence-pool-retirement", "fence-scale-set-retirement", "fence-listener-retirement", "fence-retired-listener-pod",
		"fence-credential-recreation", "fence-retired-secret", "preserve-retirement-journal", "preserve-retiring-namespace"} {
		if !found["restrict-arc-retirement-"+rule] {
			t.Fatal("missing fence rule", rule)
		}
	}
	if len(found) != 8 {
		t.Fatal("production must render exactly the eight fence policies", found)
	}
}
func TestNativeRetirementPrecedesUnchangedAbsenceAndPublicationGuards(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", ".github", "actions", "deploy-prod", "action.yml"))
	if err != nil {
		t.Fatal(err)
	}
	body := string(data)
	for _, stage := range []string{"before-publish", "after-reconcile"} {
		retire := strings.Index(body, "bash scripts/retire-arc-pool.sh "+stage)
		guard := strings.Index(body, "go run ./scripts/guard-arc-recovery "+stage)
		if retire < 0 || guard <= retire {
			t.Fatal("retirement must precede the complete absence guard", stage)
		}
	}
	if strings.Count(body, "bash scripts/retire-arc-pool.sh") != 2 {
		t.Fatal("unexpected retirement invocation")
	}
}
