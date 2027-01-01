package ocichartsources

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// undatedGHCRDependencies get no release date from Renovate, like the
// flux-operator chart, so the repository-wide minimumReleaseAge never lets an
// update of them through (#5008, #7374). One rule covers every registry but
// Docker Hub; the rows are samples of it from each manager. Each row says how Renovate extracts the
// dependency, so the policy check judges the rules that really apply to it.
var undatedGHCRDependencies = []renovateDependency{
	{"ghcr.io/m0nsterrr/helm-charts/homepage", "flux", "docker", "k8s/bases/apps/homepage/oci-repository.yaml"},
	{"ghcr.io/cloudnative-pg/postgresql", "custom.regex", "docker", "k8s/providers/hetzner/infrastructure/coroot/cluster.yaml"},
	{"ghcr.io/cloudnative-pg/postgresql", "custom.regex", "docker", "k8s/bases/infrastructure/umami/cluster.yaml"},
	{"ghcr.io/coroot/coroot", "dockerfile", "docker", "k8s/bases/infrastructure/coroot/CorootCheckpoint.Dockerfile"},
	{"ghcr.io/coroot/coroot-cluster-agent", "dockerfile", "docker", "k8s/bases/infrastructure/coroot/CorootClusterAgentCheckpoint.Dockerfile"},
	{"ghcr.io/umami-software/umami", "kubernetes", "docker", "k8s/bases/infrastructure/umami/cron-job.yaml"},
	{"ghcr.io/kagent-dev/substrate/helm/substrate", "flux", "docker", "k8s/bases/infrastructure/substrate/oci-repository-control-plane.yaml"},
	{"registry.k8s.io/coredns/coredns", "kubernetes", "docker", "k8s/providers/docker/infrastructure/controllers/coredns/deployment.yaml"},
	// Pinned by digest with no version tag, so no release exists to age a
	// digest update against (#5982).
	{"docker.io/badouralix/curl-jq", "kubernetes", "docker", "k8s/providers/hetzner/infrastructure/coroot/cron-job-crossplane-sync-alerter.yaml"},
}

// Every ordinary update is proposed (no release-age wait) and none merges
// unreviewed. Vulnerability-fix PRs keep the repository-wide vulnerabilityAlerts
// fast path, which Renovate applies after package rules and checkUpdatePolicy
// deliberately does not model.
func undatedUpdatePolicy(dep renovateDependency) map[string]any {
	if strings.HasPrefix(dep.packageName, "docker.io/") {
		return map[string]any{"automerge": false, "minimumReleaseAge": "0 days"}
	}
	return map[string]any{"automerge": false, "minimumReleaseAgeBehaviour": "timestamp-optional"}
}

func TestUndatedGHCRDependenciesAreProposedAndReviewed(t *testing.T) {
	root := repositoryRoot(t)
	config := readRenovateConfig(t)
	for _, dep := range undatedGHCRDependencies {
		t.Run(dep.packageName+" in "+dep.packageFile, func(t *testing.T) {
			text, err := os.ReadFile(filepath.Join(root, dep.packageFile))
			if err != nil {
				t.Fatal(err)
			}
			if err := extractedAs(config, dep, string(text)); err != nil {
				t.Fatal(err)
			}
			if err := checkUpdatePolicy(config.PackageRules, dep, undatedUpdatePolicy(dep)); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Docker Hub images have a release date, so they must keep the wait.
func TestDockerHubImagesKeepTheReleaseAgeWait(t *testing.T) {
	config := readRenovateConfig(t)
	for _, name := range []string{"docker.io/library/traefik", "docker.io/library/mysql", "caddy"} {
		dep := renovateDependency{name, "kubernetes", "docker", "k8s/bases/any.yaml"}
		for _, updateType := range []string{"major", "minor", "patch"} {
			for _, setting := range []string{"minimumReleaseAge", "minimumReleaseAgeBehaviour"} {
				if got := effectiveValues(config.PackageRules, dep, updateType, setting); !slices.Equal(got, []string{notSetHere}) {
					t.Fatalf("%s updates of %s: %s may resolve to %v, want the repository-wide wait", updateType, name, setting, got)
				}
			}
		}
	}
}

// The Umami chart's repository redates every version on each publish (#7370).
func TestUmamiChartIsProposedAndReviewed(t *testing.T) {
	const file = "k8s/bases/infrastructure/umami/helm-release.yaml"
	release := readDocument(t, filepath.Join(repositoryRoot(t), file))
	if chart := object(object(object(release, "spec"), "chart"), "spec")["chart"]; chart != "umami" {
		t.Fatalf("the Umami release names chart %v", chart)
	}
	dep := renovateDependency{"umami", "flux", "helm", file}
	want := map[string]any{"automerge": false, "minimumReleaseAge": "0 days"}
	if err := checkUpdatePolicy(readRenovateConfig(t).PackageRules, dep, want); err != nil {
		t.Fatal(err)
	}
}

// ZITADEL is read from its Helm values, which extractedAs does not model. Its
// security releases waited forever (#7374), so its policy is checked by name.
func TestZitadelIsProposedAndReviewed(t *testing.T) {
	const file = "k8s/bases/apps/customer-identity/helm-release-zitadel.yaml"
	text, err := os.ReadFile(filepath.Join(repositoryRoot(t), file))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(text), "repository: ghcr.io/zitadel/zitadel\n") {
		t.Fatal("the ZITADEL release no longer names its image here")
	}
	dep := renovateDependency{"ghcr.io/zitadel/zitadel", "flux", "docker", file}
	if err := checkUpdatePolicy(readRenovateConfig(t).PackageRules, dep, undatedUpdatePolicy(dep)); err != nil {
		t.Fatal(err)
	}
}

// Kyverno 1.20 removes APIs the platform still uses (#4994). The images have no
// release date, so nothing but this cap holds them once the wait is gone.
func TestKyvernoImagesStayBelow120(t *testing.T) {
	rules := readRenovateConfig(t).PackageRules
	for _, name := range []string{"background-controller", "kyverno-cli", "reports-controller"} {
		dep := renovateDependency{"reg.kyverno.io/kyverno/" + name, "dockerfile", "docker", "k8s/bases/infrastructure/controllers/kyverno/any.Dockerfile"}
		if err := checkUpdatePolicy(rules, dep, map[string]any{"allowedVersions": "<1.20.0"}); err != nil {
			t.Fatal(err)
		}
	}
}

// Without the exemption the wait applies again, and an extraction the row does
// not describe is not accepted as evidence for it.
func TestUndatedGHCRGuardRejectsMissingExemptionAndWrongManager(t *testing.T) {
	root := repositoryRoot(t)
	config := readRenovateConfig(t)
	exemptions := 0
	withoutExemption := slices.DeleteFunc(slices.Clone(config.PackageRules), func(rule map[string]any) bool {
		names, _ := rule["matchPackageNames"].([]any)
		exempts := slices.Contains(names, any("!docker.io/**")) || slices.Contains(names, any("docker.io/badouralix/curl-jq"))
		if exempts {
			exemptions++
		}
		return exempts
	})
	if exemptions != 2 {
		t.Fatalf("found %d undated exemption rules, want 2", exemptions)
	}
	for _, dep := range undatedGHCRDependencies {
		for setting, want := range undatedUpdatePolicy(dep) {
			err := checkUpdatePolicy(withoutExemption, dep, map[string]any{setting: want})
			if err == nil || !strings.Contains(err.Error(), setting) {
				t.Fatalf("%s: removing the exemption was not caught by the %s check: %v", dep.packageName, setting, err)
			}
		}
	}
	for _, tc := range []struct {
		name string
		dep  renovateDependency
	}{
		{"chart read by the kubernetes manager",
			renovateDependency{"ghcr.io/m0nsterrr/helm-charts/homepage", "kubernetes", "docker", "k8s/bases/apps/homepage/oci-repository.yaml"}},
		{"image read by the flux manager",
			renovateDependency{"ghcr.io/umami-software/umami", "flux", "docker", "k8s/bases/infrastructure/umami/cron-job.yaml"}},
		{"name that is only a prefix of the pinned image",
			renovateDependency{"ghcr.io/coroot/coroot-cluster", "dockerfile", "docker", "k8s/bases/infrastructure/coroot/CorootClusterAgentCheckpoint.Dockerfile"}},
		{"custom manager that does not read the file",
			renovateDependency{"ghcr.io/cloudnative-pg/postgresql", "custom.regex", "docker", "k8s/bases/infrastructure/umami/cron-job.yaml"}},
		{"wrong datasource",
			renovateDependency{"ghcr.io/coroot/coroot", "dockerfile", "github-releases", "k8s/bases/infrastructure/coroot/CorootCheckpoint.Dockerfile"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text, err := os.ReadFile(filepath.Join(root, tc.dep.packageFile))
			if err != nil {
				t.Fatal(err)
			}
			if err := extractedAs(config, tc.dep, string(text)); err == nil {
				t.Fatal("an extraction the committed config does not perform was accepted")
			}
		})
	}
}

// extractedAs fails unless the committed config makes dep.manager read
// dep.packageFile and extract dep.packageName from it with dep.datasource.
func extractedAs(config renovateConfig, dep renovateDependency, text string) error {
	readsFile := func(patterns []string) bool {
		return slices.ContainsFunc(patterns, func(pattern string) bool {
			return patternMatch(pattern, dep.packageFile) == matches
		})
	}
	switch dep.manager {
	case "dockerfile":
		// Renovate's documented defaults include prefix.Dockerfile. Model the
		// fixed, tagged FROM references used by these rows, not ARG expansion.
		// https://docs.renovatebot.com/modules/manager/dockerfile/
		patterns := []string{
			`/(^|/|\.)([Dd]ocker|[Cc]ontainer)file$/`,
			`/(^|/)([Dd]ocker|[Cc]ontainer)file[^/]*$/`,
		}
		patterns = append(patterns, config.Dockerfile.ManagerFilePatterns...)
		if (config.Dockerfile.Enabled != nil && !*config.Dockerfile.Enabled) ||
			(len(config.EnabledManagers) > 0 && !slices.Contains(config.EnabledManagers, dep.manager)) ||
			!readsFile(patterns) || (len(config.IncludePaths) > 0 && !readsFile(config.IncludePaths)) {
			return fmt.Errorf("the dockerfile manager does not read %s", dep.packageFile)
		}
		for _, pattern := range config.IgnorePaths {
			if patternMatch(pattern, dep.packageFile) != noMatch {
				return fmt.Errorf("the dockerfile source is ignored or undecidable: %s", dep.packageFile)
			}
		}
		image := regexp.MustCompile(`(?im)^\s*FROM\s+(?:--platform=\S+\s+)?` + regexp.QuoteMeta(dep.packageName) +
			`:[0-9]+\.[0-9]+\.[0-9]+(?:[-+][A-Za-z0-9.-]+)?(?:@sha256:[0-9a-f]{64})?(?:\s+AS\s+[A-Za-z0-9_-]+)?\s*$`)
		if !image.MatchString(text) || dep.datasource != "docker" {
			return fmt.Errorf("the dockerfile manager does not extract a fixed tagged FROM for %s from %s", dep.packageName, dep.packageFile)
		}
		return nil
	case "flux":
		if !readsFile(config.Flux.ManagerFilePatterns) {
			return fmt.Errorf("the flux manager does not read %s", dep.packageFile)
		}
		var source map[string]any
		if err := yaml.Unmarshal([]byte(text), &source); err != nil {
			return err
		}
		tag, _ := object(object(source, "spec"), "ref")["tag"].(string)
		if source["kind"] != "OCIRepository" || object(source, "spec")["url"] != "oci://"+dep.packageName || tag == "" ||
			dep.datasource != "docker" {
			return fmt.Errorf("%s is not a tagged OCIRepository for %s", dep.packageFile, dep.packageName)
		}
		return nil
	case "kubernetes":
		image := regexp.MustCompile(`(?m)^\s*-?\s*image:\s*['"]?` + regexp.QuoteMeta(dep.packageName) + `[:@]\S`)
		if !readsFile(config.Kubernetes.ManagerFilePatterns) || !image.MatchString(text) || dep.datasource != "docker" {
			return fmt.Errorf("the kubernetes manager does not extract %s from %s", dep.packageName, dep.packageFile)
		}
		return nil
	case "custom.regex":
		count := 0
		for _, manager := range config.CustomManagers {
			if manager.CustomType != "regex" || !readsFile(manager.ManagerFilePatterns) {
				continue
			}
			for _, raw := range manager.MatchStrings {
				matcher, err := regexp.Compile(raw)
				if err != nil {
					return fmt.Errorf("cannot judge matchString %q: %w", raw, err)
				}
				for _, match := range matcher.FindAllStringSubmatch(text, -1) {
					field := func(group, template string) string {
						if index := matcher.SubexpIndex(group); index > 0 {
							return match[index]
						}
						return template
					}
					if field("depName", manager.DepNameTemplate) == dep.packageName &&
						field("datasource", manager.DatasourceTemplate) == dep.datasource &&
						field("currentValue", "") != "" && manager.PackageNameTemplate == "" {
						count++
					}
				}
			}
		}
		if count == 0 {
			return fmt.Errorf("no regex manager extracts %s from %s with the %s datasource",
				dep.packageName, dep.packageFile, dep.datasource)
		}
		return nil
	}
	return fmt.Errorf("manager %q is not modelled", dep.manager)
}

// A base-image dependency must not disappear when its manager or file is
// excluded, or when its real FROM is replaced by an inert textual mention.
func TestUndatedGHCRDockerfileGuardRejectsLostDiscovery(t *testing.T) {
	dep := undatedGHCRDependencies[4]
	body, err := os.ReadFile(filepath.Join(repositoryRoot(t), dep.packageFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, mutation := range []string{"disabled", "other-managers-only", "ignored", "excluded", "wrong-filename", "commented-from", "unresolved-version"} {
		t.Run(mutation, func(t *testing.T) {
			config, candidate, text := readRenovateConfig(t), dep, string(body)
			if err := extractedAs(config, candidate, text); err != nil {
				t.Fatalf("positive control: %v", err)
			}
			switch mutation {
			case "disabled":
				enabled := false
				config.Dockerfile.Enabled = &enabled
			case "other-managers-only":
				config.EnabledManagers = []string{"custom.regex"}
			case "ignored":
				config.IgnorePaths = []string{dep.packageFile}
			case "excluded":
				config.IncludePaths = []string{"unrelated/**"}
			case "wrong-filename":
				candidate.packageFile += ".txt"
			case "commented-from":
				text = strings.Replace(text, "FROM "+dep.packageName+":", "# FROM "+dep.packageName+":", 1)
			case "unresolved-version":
				reference := regexp.MustCompile(regexp.QuoteMeta(dep.packageName) + `:[^\s@]+`)
				text = reference.ReplaceAllLiteralString(text, dep.packageName+":${UNRESOLVED_VERSION}")
			}
			if err := extractedAs(config, candidate, text); err == nil {
				t.Fatal("accepted lost dependency discovery")
			}
		})
	}
}
