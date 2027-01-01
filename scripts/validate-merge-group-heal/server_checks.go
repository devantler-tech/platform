package main

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	serverCheckBefore = "./scripts/check-production-servers.sh before-production"
	serverCheckUpdate = "./scripts/check-production-servers.sh before-cluster-update"
	// Only a server check that comes before the first change may say production was untouched.
	serversStoppedOutput    = "${{ steps.servers_ready.outputs.stopped || steps.servers_still_ready.outputs.stopped }}"
	fluxRevisionReadyOutput = "${{ steps.reconcile.outcome == 'success' && steps.wait_flux_revision.outcome == 'success' }}"
)

type actionStep struct {
	Name string            `yaml:"name"`
	ID   string            `yaml:"id"`
	If   string            `yaml:"if"`
	Uses string            `yaml:"uses"`
	Env  map[string]string `yaml:"env"`
	Run  string            `yaml:"run"`
	Any  map[string]any    `yaml:",inline"`
}

type deployAction struct {
	Inputs map[string]struct {
		Default string `yaml:"default"`
	} `yaml:"inputs"`
	Outputs map[string]struct {
		Value string `yaml:"value"`
	} `yaml:"outputs"`
	Runs struct {
		Steps []actionStep `yaml:"steps"`
	} `yaml:"runs"`
}

// A step with one of these can run after a failed one.
var runsAfterFailure = regexp.MustCompile(`always\(\)|cancelled\(\)|failure\(\)`)

// Something a step can have done only after the first change to production.
var needsLaterResult = regexp.MustCompile(`steps\.(publish_platform_manifest|reconcile|wait_flux_revision|gateway_receiver)\.outcome == '(success|failure)'|steps\.cluster_update\.outcome != 'skipped'|steps\.cilium_rollout_gate\.outputs\.active == 'true'`)

// A bare status function as one side of an "or" lets a step run whatever the other side says.
var runsAnyway = regexp.MustCompile(`(always|cancelled|failure)\(\)\s*\|\||\|\|\s*!?\s*(always|cancelled|failure)\(\)`)

// validateServerChecks pins where the shared deploy action looks at the permanent
// servers (#8689): once as early as it can, once directly before the first step that
// can change production, and once directly before the cluster update.
func validateServerChecks(action string) error {
	var parsed deployAction
	if err := yaml.Unmarshal([]byte(action), &parsed); err != nil {
		return fmt.Errorf("parse deploy action: %w", err)
	}
	if parsed.Inputs["server-check-mode"].Default != "deploy" {
		return errors.New("a caller that says nothing must stop for an unavailable server")
	}
	if parsed.Outputs["stopped_before_production"].Value != serversStoppedOutput {
		return errors.New("only the two checks before the first change may report production untouched")
	}
	if len(parsed.Outputs) != 2 || parsed.Outputs["flux_revision_ready"].Value != fluxRevisionReadyOutput {
		return errors.New("the deploy action may only export the server stop and the confirmed Flux revision")
	}

	steps := parsed.Runs.Steps
	index := func(id string) int {
		return slices.IndexFunc(steps, func(step actionStep) bool { return step.ID == id })
	}
	first, second, third := index("servers_ready"), index("servers_still_ready"), index("servers_ready_for_update")
	update := index("cluster_update")
	// The pool retirement may write, so it is the first step that can change production.
	change := slices.IndexFunc(steps, func(step actionStep) bool {
		return strings.Contains(step.Run, "retire-arc-pool.sh before-publish")
	})
	reachable := slices.IndexFunc(steps, func(step actionStep) bool {
		return strings.HasSuffix(step.Name, "Verify prod cluster is reachable")
	})
	if first < 0 || first != reachable+1 {
		return errors.New("the first server check must directly follow the reachability check")
	}
	if second < first || second+2 != change || steps[second+1].ID != "verify_recovery_before_handoff" {
		return errors.New("only the recovery source recheck may stand between the second server check and the first change to production")
	}
	if third < change || third+1 != update {
		return errors.New("the last server check must directly precede the cluster update")
	}
	for i, command := range map[int]string{first: serverCheckBefore, second: serverCheckBefore, third: serverCheckUpdate} {
		step := steps[i]
		if step.Run != command || !maps.Equal(step.Env, map[string]string{"SERVER_CHECK_MODE": "${{ inputs.server-check-mode }}"}) ||
			len(step.Any) != 1 || step.Any["shell"] != "bash" {
			return fmt.Errorf("server check %q must run exactly its command and be able to fail", step.ID)
		}
	}
	if steps[first].If != "" || steps[second].If != "" || steps[third].If != steps[update].If {
		return errors.New("a server check must run whenever the change it guards can run")
	}
	for _, step := range steps[second+1:] {
		if runsAnyway.MatchString(step.If) || runsAfterFailure.MatchString(step.If) && !needsLaterResult.MatchString(step.If) {
			return fmt.Errorf("step %q could change production after a server check stopped the deploy", step.Name)
		}
	}
	return nil
}

// validateServerCheckModes allows only the merge-queue heal to restore main while a
// permanent server is unavailable.
func validateServerCheckModes(workflow string) error {
	var parsed struct {
		Jobs map[string]struct {
			Steps []struct {
				Uses string            `yaml:"uses"`
				With map[string]string `yaml:"with"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(workflow), &parsed); err != nil {
		return fmt.Errorf("parse workflow: %w", err)
	}
	for name, job := range parsed.Jobs {
		for _, step := range job.Steps {
			if step.Uses != deployCompositePath {
				continue
			}
			mode, set := step.With["server-check-mode"]
			if name == "heal-prod-on-failure" {
				if mode != "restore" {
					return errors.New("the heal must restore main also while a server is unavailable")
				}
			} else if set {
				return fmt.Errorf("job %s may not choose how it treats an unavailable server", name)
			}
		}
	}
	return nil
}

// validateServerCheckFilter makes a change that only allows itself to pass, or only
// changes the check, start the deploy job, which runs for the k8s path filter alone.
func validateServerCheckFilter(workflow string) error {
	var parsed struct {
		Jobs map[string]struct {
			Steps []struct {
				ID   string            `yaml:"id"`
				With map[string]string `yaml:"with"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(workflow), &parsed); err != nil {
		return fmt.Errorf("parse workflow: %w", err)
	}
	var filters map[string][]string
	for _, step := range parsed.Jobs["changes"].Steps {
		if step.ID == "filter" {
			if err := yaml.Unmarshal([]byte(step.With["filters"]), &filters); err != nil {
				return fmt.Errorf("parse path filters: %w", err)
			}
		}
	}
	for _, path := range []string{"docs/deploys-during-server-maintenance.md", "scripts/check-production-servers.sh"} {
		if !slices.Contains(filters["k8s"], path) {
			return fmt.Errorf("a change to %s alone must start the deploy job", path)
		}
	}
	return nil
}
