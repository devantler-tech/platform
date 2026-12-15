package main

import (
	"os"
	"reflect"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestHostedProofCallsSharedProductionWorkflow(t *testing.T) {
	data, err := os.ReadFile("../../.github/workflows/prove-longhorn-ui-readonly.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Uses string         `yaml:"uses"`
			With map[string]any `yaml:"with"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	job := workflow.Jobs["prove"]
	wantInputs := map[string]any{
		"operation":       "prove-longhorn-ui-readonly",
		"confirm":         "${{ inputs.confirm }}",
		"program":         "scripts/prove-longhorn-ui-readonly",
		"timeout-minutes": 10,
	}
	if job.Uses != "./.github/workflows/prod-operation.yaml" || !reflect.DeepEqual(job.With, wantInputs) {
		t.Fatalf("dashboard proof must call the shared workflow with its fixed parameters, got %+v", job)
	}
}
