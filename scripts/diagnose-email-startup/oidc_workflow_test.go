package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

type workflowStep struct {
	Name, Run, Uses, Shell string
	Env                    map[string]string
	With                   map[string]any
}
type observationWorkflow struct {
	On          map[string]any
	Permissions map[string]string
	Concurrency struct {
		Group  string
		Cancel bool `yaml:"cancel-in-progress"`
		Queue  string
	}
	Jobs map[string]struct {
		Environment string
		Timeout     int `yaml:"timeout-minutes"`
		Permissions map[string]string
		Env         map[string]string
		Steps       []workflowStep
	}
}

// readObservationWorkflow loads the shipped workflow rather than a copied script.
func readObservationWorkflow(t *testing.T) observationWorkflow {
	t.Helper()
	b, e := os.ReadFile("../../.github/workflows/read-email-probe-state.yaml")
	if e != nil {
		t.Fatal(e)
	}
	var w observationWorkflow
	if e = yaml.Unmarshal(b, &w); e != nil {
		t.Fatal(e)
	}
	return w
}

func TestOIDCWorkflowRequiresASeparateMainOnlyOptIn(t *testing.T) {
	w := readObservationWorkflow(t)
	if len(w.On) != 1 || w.On["workflow_dispatch"] == nil || w.Concurrency.Group != "prod-deploy" || w.Concurrency.Cancel || w.Concurrency.Queue != "max" || w.Permissions == nil || len(w.Permissions) != 0 || len(w.Jobs) != 1 {
		t.Fatal("unsafe dispatch/serialization contract")
	}
	j := w.Jobs["observe"]
	if j.Environment != "prod" || j.Timeout != 10 || len(j.Permissions) != 1 || j.Permissions["contents"] != "read" || j.Env["MAIL_ACCESS_CONFIRM"] != "$"+"{{ inputs.confirm }}" || len(j.Steps) != 6 {
		t.Fatal("unsafe job contract")
	}
	guard := j.Steps[0].Run
	for _, needle := range []string{"GITHUB_REPOSITORY", "devantler-tech/platform", "GITHUB_EVENT_NAME", "workflow_dispatch", "GITHUB_REF", "refs/heads/main", "GITHUB_RUN_ATTEMPT", "MAIL_ACCESS_CONFIRM", mailOIDCConfirm, mailOIDCEgressConfirm} {
		if !strings.Contains(guard, needle) {
			t.Fatalf("missing dispatch guard %s", needle)
		}
	}
	if j.Steps[1].With["ref"] != "$"+"{{ github.sha }}" || j.Steps[1].With["persist-credentials"] != false || !strings.Contains(j.Steps[3].Run, "./scripts/diagnose-email-startup") {
		t.Fatal("source/build binding lost")
	}
	for i, s := range j.Steps {
		if i < 5 {
			for _, v := range s.Env {
				if strings.Contains(v, "secrets.") {
					t.Fatal("credentials before build")
				}
			}
		}
		if strings.Contains(s.Run, "upload-artifact") {
			t.Fatal("private evidence must not be uploaded")
		}
	}
	if j.Steps[1].Uses != "actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1" || j.Steps[2].With["cache"] != false {
		t.Fatal("checkout/toolchain pin changed")
	}
	credentials := j.Steps[5].Env
	if len(credentials) != 2 || credentials["KUBE_CONFIG"] != "$"+"{{ secrets.KUBE_CONFIG }}" || credentials["HCLOUD_TOKEN"] != "$"+"{{ secrets.HCLOUD_TOKEN }}" {
		t.Fatal("unexpected credential surface")
	}
	for _, key := range []string{"GITHUB_REPOSITORY", "GITHUB_EVENT_NAME", "GITHUB_REF", "GITHUB_RUN_ATTEMPT", "MAIL_ACCESS_CONFIRM", "old-probe", "provider", "egress"} {
		env := map[string]string{"GITHUB_REPOSITORY": "devantler-tech/platform", "GITHUB_EVENT_NAME": "workflow_dispatch", "GITHUB_REF": "refs/heads/main", "GITHUB_RUN_ATTEMPT": "1", "MAIL_ACCESS_CONFIRM": mailOIDCConfirm}
		valid := key == "provider" || key == "egress"
		switch key {
		case "egress":
			env["MAIL_ACCESS_CONFIRM"] = mailOIDCEgressConfirm
		case "old-probe":
			env["MAIL_ACCESS_CONFIRM"] = "read-email-probe-state"
		case "provider":
		default:
			env[key] = "unapproved"
		}
		cmd := exec.Command("/bin/bash", "--noprofile", "--norc", "-c", guard)
		cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + t.TempDir()}
		for name, value := range env {
			cmd.Env = append(cmd.Env, name+"="+value)
		}
		out, e := cmd.CombinedOutput()
		if len(out) != 0 || (e == nil) != valid {
			t.Fatalf("dispatch guard %s: %v", key, e)
		}
	}
}

// TestWorkflowKeepsCredentialValuesAndHelperErrorsPrivate executes both success and error shell paths.
func TestWorkflowKeepsCredentialValuesAndHelperErrorsPrivate(t *testing.T) {
	step := readObservationWorkflow(t).Jobs["observe"].Steps[5]
	for _, scenario := range []string{"healthy", "endpoint-fails", "empty-config", "oversized-config"} {
		t.Run(scenario, func(t *testing.T) {
			base := t.TempDir()
			runner := filepath.Join(base, "runner with spaces")
			scripts := filepath.Join(base, "scripts")
			for _, p := range []string{runner, scripts} {
				if e := os.Mkdir(p, 0700); e != nil {
					t.Fatal(e)
				}
			}
			helper := "#!/bin/bash\nset -euo pipefail\n[[ -z ${KUBE_CONFIG+x} && -n ${HCLOUD_TOKEN} && -s $KUBECONFIG ]]\n"
			if scenario == "endpoint-fails" {
				helper += "printf 'PRIVATE_HELPER_SENTINEL\\n'; printf 'PRIVATE_HELPER_SENTINEL\\n' >&2; exit 1\n"
			}
			if e := os.WriteFile(filepath.Join(scripts, "use-prod-stable-api-endpoint.sh"), []byte(helper), 0700); e != nil {
				t.Fatal(e)
			}
			observer := "#!/bin/bash\nset -euo pipefail\n[[ -z ${KUBE_CONFIG+x} && -z ${HCLOUD_TOKEN+x} && -s $KUBECONFIG ]]\nprintf 'MAIL_OIDC_PROVIDER=REACHABLE\\n'\n"
			if e := os.WriteFile(filepath.Join(runner, "observe-email-startup"), []byte(observer), 0700); e != nil {
				t.Fatal(e)
			}
			config := "PRIVATE_CONFIG_SENTINEL"
			if scenario == "empty-config" {
				config = ""
			}
			if scenario == "oversized-config" {
				config = strings.Repeat("x", 1048577)
			}
			// Avoid an oversized environment exceeding the host's exec limit:
			// assign its synthetic value in the isolated shell instead.
			prefix := ""
			if scenario == "oversized-config" {
				config = ""
				prefix = "printf -v KUBE_CONFIG '%1048577s' x\nexport KUBE_CONFIG\n"
			}
			cmd := exec.Command("/bin/bash", "--noprofile", "--norc", "-c", prefix+step.Run)
			cmd.Dir = base
			cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + base, "RUNNER_TEMP=" + runner, "KUBE_CONFIG=" + config, "HCLOUD_TOKEN=PRIVATE_TOKEN_SENTINEL"}
			b, e := cmd.CombinedOutput()
			want := "MAIL_PROBE_STATE=INCONCLUSIVE\n"
			if scenario == "healthy" {
				want = "MAIL_OIDC_PROVIDER=REACHABLE\n"
			}
			if string(b) != want || (e == nil) != (scenario == "healthy") {
				t.Fatalf("public result %v/%q", e, b)
			}
			matches, e := filepath.Glob(filepath.Join(runner, "email-startup-context.*"))
			if e != nil || len(matches) != 0 {
				t.Fatal("private credential directory survived")
			}
		})
	}
}
