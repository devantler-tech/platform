package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func TestFluxAppRoutesCoverEveryTenant(t *testing.T) {
	const manifest = "../../k8s/bases/apps/tenants/kustomization.yaml"
	data, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	var tenants struct {
		Resources []string `yaml:"resources"`
	}
	if err := yaml.Unmarshal(data, &tenants); err != nil {
		t.Fatalf("read tenant resources: %v", err)
	}
	if len(tenants.Resources) == 0 {
		t.Fatal("tenant kustomization has no resources to check")
	}
	for _, entry := range tenants.Resources {
		route := "flux-" + filepath.Base(entry)
		if routes[route] == "" {
			t.Errorf("tenant %q needs a fixed publisher title for %q", entry, route)
		}
	}
	if routes["flux-reconciliation"] == "" {
		t.Error("Flux observations outside the tenant routes need the reconciliation fallback")
	}
	if len(routes) > ordinaryDailyAttempts {
		t.Errorf("%d routes cannot each reserve a first write within %d ordinary daily attempts", len(routes), ordinaryDailyAttempts)
	}
}

func TestFluxAppRoutesPublishSeparateIssues(t *testing.T) {
	root := t.TempDir()
	observations := filepath.Join(root, "ready")
	if err := os.Mkdir(observations, 0700); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	want := map[string]string{
		"flux-business-site": "Devantler Tech website reconciliation requires investigation",
		"flux-world-at-ruin": "World at Ruin reconciliation requires investigation",
	}
	for route := range want {
		writeObservationFile(t, observations, route+".json", observation{Route: route, State: "firing", ObservedAt: now, Complete: true})
	}
	api := &fakeGitHub{}
	if code, output, called := directoryCommand(t, root, observations, api); code != 0 || !called {
		t.Fatalf("code=%d called=%v output=%q", code, called, output)
	}
	if len(api.issues) != len(want) || len(api.comments) != 0 {
		t.Fatalf("want one issue per app, got %d issues and %d comments", len(api.issues), len(api.comments))
	}
	journal, err := readJournal(filepath.Join(root, "state"))
	if err != nil {
		t.Fatal(err)
	}
	seen := map[int]string{}
	for route, title := range want {
		if routes[route] != title {
			t.Errorf("%s title = %q, want %q", route, routes[route], title)
		}
		number := journal.Routes[route].Issue
		if previous, ok := seen[number]; ok {
			t.Errorf("%s and %s share issue %d", previous, route, number)
		}
		seen[number] = route
		if !slices.ContainsFunc(api.issues, func(issue remoteIssue) bool {
			return issue.Number == number && strings.Contains(issue.Body, "\n\n"+title+".\n\n") &&
				strings.Contains(issue.Body, "\n\n@devantler\n\n")
		}) {
			t.Errorf("%s did not publish issue %d with fixed title %q and a maintainer mention", route, number, title)
		}
	}
}
