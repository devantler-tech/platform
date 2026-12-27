package main

import (
	"errors"
	"fmt"
	"maps"

	"gopkg.in/yaml.v3"
)

const newerDeployStepID = "newer-deploy"

// deployJobName is the name the newer-deploy step looks for. Only a job that
// really deploys carries it; one with nothing to deploy resolves to the other name.
const deployJobName = "${{ needs.changes.outputs.production == 'false' && '🚀 Nothing to deploy to Prod' || '🚀 Deploy to Prod' }}"

type newerDeployStep struct {
	Name    string            `yaml:"name"`
	ID      string            `yaml:"id"`
	Timeout int               `yaml:"timeout-minutes"`
	Shell   string            `yaml:"shell"`
	Env     map[string]string `yaml:"env"`
	Run     string            `yaml:"run"`
	// Any other key, such as if or continue-on-error, could let the heal pass the step.
	Other map[string]any `yaml:",inline"`
}

type newerDeployWorkflow struct {
	Jobs map[string]struct {
		Name        string            `yaml:"name"`
		Permissions map[string]string `yaml:"permissions"`
		Steps       []newerDeployStep `yaml:"steps"`
	} `yaml:"jobs"`
}

// validateNewerDeploy pins the heal's first step, which stops it before it restores
// main over a change that is deployed but not merged yet (#8678). The step only holds
// for the rest of the job because the job already has the production lock.
func validateNewerDeploy(workflow string) error {
	var parsed newerDeployWorkflow
	if err := yaml.Unmarshal([]byte(workflow), &parsed); err != nil {
		return fmt.Errorf("parse workflow: %w", err)
	}
	if parsed.Jobs["deploy-prod"].Name != deployJobName {
		return errors.New("deploy job must keep the name the heal's newer-deploy step looks for")
	}
	heal := parsed.Jobs["heal-prod-on-failure"]
	if len(heal.Steps) == 0 || heal.Steps[0].ID != newerDeployStepID {
		return errors.New("heal job must check for a newer deployed change before any other step")
	}
	step := heal.Steps[0]
	if len(step.Other) != 0 || step.Shell != "bash" || step.Timeout != 5 || step.Run == "" ||
		!maps.Equal(step.Env, map[string]string{"GH_TOKEN": "${{ github.token }}"}) {
		return errors.New("newer-deploy step must run unconditionally in Bash, within five minutes and with only the job token")
	}
	for _, scope := range []string{"actions", "pull-requests"} {
		if heal.Permissions[scope] != "read" {
			return fmt.Errorf("heal job needs %s: read to see a newer deployed change", scope)
		}
	}
	return nil
}
