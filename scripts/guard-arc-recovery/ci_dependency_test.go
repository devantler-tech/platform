package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

type nativeCIStep struct {
	Env map[string]string `yaml:"env"`
}

// The real proxy test must exercise the same verified binary as production
// authorization, after its installation and client-only startup check.
func nativeKubectlDependency(script string, authorization []nativeCIStep) error {
	var approved map[string]string
	for _, step := range authorization {
		if step.Env["KUBECTL_VERSION"] != "" && step.Env["KUBECTL_SHA256"] != "" {
			approved = step.Env
			break
		}
	}
	if approved == nil {
		return errors.New("production authorization declares no verified kubectl")
	}
	order := []string{
		"\nkubectl_version=" + approved["KUBECTL_VERSION"] + "\n",
		"\nkubectl_checksum=" + approved["KUBECTL_SHA256"] + "\n",
		"https://dl.k8s.io/release/$kubectl_version/bin/linux/amd64/kubectl",
		"| sha256sum --check\n",
		"\ninstall \"$tools_dir/kubectl\" /usr/local/bin/kubectl\n",
		"\nexport PATH=\"/usr/local/bin:$PATH\"\n",
		"\nkubectl version --client\n",
		"go test -count=1 -json -parallel 8 -timeout 20m ./...",
	}
	start := 0
	for _, line := range order {
		index := strings.Index(script, line)
		if index < start {
			return errors.New("native suite needs the verified kubectl and client startup check first")
		}
		start = index + 1
	}
	return nil
}

func TestNativeSuiteInstallsTheApprovedKubectlFirst(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "ci.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct{ Steps []nativeCIStep } `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &workflow); err != nil {
		t.Fatal(err)
	}
	authorization := workflow.Jobs["validate-eks-authorization"].Steps
	script, err := os.ReadFile(filepath.Join("..", "..", "tests", "testkube", "run-go-regressions.sh"))
	if err != nil {
		t.Fatal(err)
	}
	source := string(script)
	if err := nativeKubectlDependency(source, authorization); err != nil {
		t.Fatal(err)
	}
	for _, mutation := range []string{"remove", "late", "checksum", "no startup", "no path"} {
		t.Run(mutation, func(t *testing.T) {
			changed := source
			switch mutation {
			case "remove":
				changed = strings.ReplaceAll(source, "| sha256sum --check", "")
			case "late":
				changed = "go test -count=1 -json -parallel 8 -timeout 20m ./...\n" + source
			case "checksum":
				changed = strings.ReplaceAll(source, "kubectl_checksum=", "kubectl_checksum=unapproved")
			case "no startup":
				changed = strings.ReplaceAll(source, "kubectl version --client", "echo untested")
			case "no path":
				changed = strings.ReplaceAll(source, `export PATH="/usr/local/bin:$PATH"`, "")
			}
			if err := nativeKubectlDependency(changed, authorization); err == nil {
				t.Fatal("accepted an absent, late, unverified or uninitialized native dependency")
			}
		})
	}
}
