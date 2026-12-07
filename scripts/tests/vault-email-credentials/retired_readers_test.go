package emailcredentials_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Four infrastructure readers that nothing read were retired (monorepo#5328).
// The Job deletes each one and writes none of them, no role names them in the
// Job or as a Crossplane resource, and the seed policy no longer reaches the
// monitoring or TLS values that only they read.
func TestUnusedInfrastructureReadersStayRetired(t *testing.T) {
	root := repositoryRoot()
	data, err := os.ReadFile(filepath.Join(root, "k8s/bases/infrastructure/openbao/config/job.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	job := string(data)

	crossplaneDir := filepath.Join(root, "k8s/providers/hetzner/apps/openbao")
	entries, err := os.ReadDir(crossplaneDir)
	if err != nil {
		t.Fatal(err)
	}
	var crossplane strings.Builder
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".yaml") {
			continue
		}
		content, err := os.ReadFile(filepath.Join(crossplaneDir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		crossplane.Write(content)
	}
	if crossplane.Len() == 0 {
		t.Fatal("no Crossplane OpenBao resources were read")
	}

	for _, policy := range []string{
		"infra-monitoring-readonly",
		"infra-hcloud-readonly",
		"infra-tls-readonly",
		"infra-ghcr-readonly",
	} {
		t.Run(policy, func(t *testing.T) {
			deletion := regexp.MustCompile(`(?m)^ +bao policy delete ` + regexp.QuoteMeta(policy) + `$`)
			if !deletion.MatchString(job) {
				t.Fatal("the Job must delete the retired policy")
			}
			if got := strings.Count(job, policy); got != 1 {
				t.Fatalf("only the deletion may name the retired policy in the Job, found %d mentions", got)
			}
			if strings.Contains(crossplane.String(), policy) {
				t.Fatal("no Crossplane resource may name the retired policy")
			}
		})
	}

	if paths := regexp.MustCompile(`secret/(data|metadata)/infrastructure/(monitoring|tls)/`).FindAllString(job, -1); len(paths) != 0 {
		t.Fatalf("no policy may reach the retired monitoring or TLS values, found %q", paths)
	}
	if !strings.Contains(job, `path "secret/data/infrastructure/hcloud/*"`) {
		t.Fatal("the seed policy must keep writing the Hetzner Cloud token")
	}
}
