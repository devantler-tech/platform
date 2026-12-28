package renovatemailserver

import (
	"encoding/json"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const (
	releaseGuide   = "docs/operations/email-server-upgrade.md"
	releasePattern = `/^docs/operations/email-server-upgrade\.md$/`
	releaseProject = "stalwartlabs/stalwart"
)

// The release notice is a documentation dependency. Only this exact file
// selector qualifies, so the existing pin guard still covers the publisher.
func isMailReleaseNotice(manager map[string]any) bool {
	return manager["customType"] == "regex" &&
		manager["datasourceTemplate"] == "github-releases" &&
		manager["depNameTemplate"] == releaseProject &&
		manager["fileMatch"] == nil && manager["packageNameTemplate"] == nil &&
		reflect.DeepEqual(manager["managerFilePatterns"], []any{releasePattern})
}

func TestMailReleaseNoticeMatchesOnlyTheReviewTag(t *testing.T) {
	var config struct {
		CustomManagers []map[string]any
	}
	if err := json.Unmarshal(readFile(t, ".github/renovate.json"), &config); err != nil {
		t.Fatal(err)
	}

	var matches []string
	for _, manager := range config.CustomManagers {
		if !isMailReleaseNotice(manager) {
			continue
		}
		if manager["versioningTemplate"] != "semver" || manager["extractVersionTemplate"] != "^v(?<version>.+)$" {
			t.Fatal("the release notice must use semantic versions from v-prefixed tags")
		}
		matchStrings, _ := manager["matchStrings"].([]any)
		if len(matchStrings) != 1 {
			t.Fatal("the release notice must match a single line")
		}
		expression, ok := matchStrings[0].(string)
		if !ok {
			t.Fatal("the release notice pattern must be a string")
		}
		pattern, err := regexp.Compile(expression)
		if err != nil {
			t.Fatal(err)
		}
		if pattern.SubexpIndex("currentValue") != 1 {
			t.Fatal("the notice pattern must capture the current version")
		}
		for _, match := range pattern.FindAllStringSubmatch(string(readFile(t, releaseGuide)), -1) {
			matches = append(matches, match[1])
		}
		if next := pattern.FindStringSubmatch("Stalwart release to review: `v1.4.0`"); len(next) != 2 || next[1] != "1.4.0" {
			t.Fatal("the documentation marker must accept the next stable minor release")
		}
		if pattern.MatchString("Stalwart release to review: `v1.4.0-rc.1`") ||
			pattern.MatchString("Stalwart release to review: `v2.0.0`") {
			t.Fatal("the documentation marker accepts releases outside stable 1.x")
		}
	}
	if len(matches) != 1 || !strings.HasPrefix(matches[0], "1.") {
		t.Fatalf("want exactly one stable 1.x notice in the operations guide, got %v", matches)
	}
}

func TestMailReleaseNoticeIsPromptAndManual(t *testing.T) {
	rules := readRules(t)
	index := slices.IndexFunc(rules, func(r rule) bool {
		return slices.Equal(r.names(), []string{releaseProject})
	})
	if index < 0 {
		t.Fatal("the release notice has no package rule")
	}
	want := rule{
		"matchManagers":               []any{"custom.regex"},
		"matchDatasources":            []any{"github-releases"},
		"matchPackageNames":           []any{releaseProject},
		"matchFileNames":              []any{releaseGuide},
		"allowedVersions":             `/^v?1\.[0-9]+\.[0-9]+$/`,
		"minimumReleaseAge":           "0 days",
		"dependencyDashboardApproval": false,
		"automerge":                   false,
	}
	for key, expected := range want {
		if got := rules[index][key]; !reflect.DeepEqual(got, expected) {
			t.Errorf("release notice %s = %v, want %v", key, got, expected)
		}
	}
}
