// Package renovatemailserver checks that Renovate offers no update of the mail
// server, or of its command line tool, to the next generation. The Dockerfile builds
// 0.16.27, which is the way back from the 1.2.1 that production runs. The publisher
// pins 1.2.1 and the next version, and no rule of Renovate reads that pin.
package renovatemailserver

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// bounds are the versions offered of each image that the setup image is built from.
var bounds = map[string]string{
	"ghcr.io/stalwartlabs/cli":      "<1.1.0",
	"ghcr.io/stalwartlabs/stalwart": "<1.0.0",
}

type rule map[string]any

func (r rule) names() []string {
	values, _ := r["matchPackageNames"].([]any)
	var names []string
	for _, value := range values {
		names = append(names, fmt.Sprint(value))
	}
	return names
}

// mayMatch is false only for a rule whose packages are all literally others.
func (r rule) mayMatch(image string) bool {
	return len(r.names()) == 0 || slices.ContainsFunc(r.names(), func(name string) bool {
		return strings.EqualFold(name, image) || strings.HasPrefix(name, "/") || strings.ContainsAny(name, "*?![{(")
	})
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate the test file")
	}
	data, err := os.ReadFile(filepath.Join(filepath.Dir(file), "..", "..", "..", path))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func readRules(t *testing.T) []rule {
	t.Helper()
	var config struct {
		PackageRules []rule `json:"packageRules"`
	}
	if err := json.Unmarshal(readFile(t, ".github/renovate.json"), &config); err != nil {
		t.Fatal(err)
	}
	return config.PackageRules
}

// problems lists every way the rules offer an image beyond its bound. A later
// rule wins, so none after the bound may set another.
func problems(rules []rule, image string) []string {
	index := slices.IndexFunc(rules, func(r rule) bool { return slices.Equal(r.names(), []string{image}) })
	if index < 0 {
		return []string{"no rule names only " + image}
	}
	var out []string
	if got := rules[index]["allowedVersions"]; got != bounds[image] {
		out = append(out, fmt.Sprintf("%s must be offered only %s, got %v", image, bounds[image], got))
	}
	for key := range rules[index] {
		if !slices.Contains([]string{"description", "matchPackageNames", "allowedVersions"}, key) {
			out = append(out, fmt.Sprintf("the bound of %s must not be narrowed by %s", image, key))
		}
	}
	for _, later := range rules[index+1:] {
		if later["allowedVersions"] != nil && later.mayMatch(image) {
			out = append(out, fmt.Sprintf("a later rule replaces the bound of %s: %v", image, later.names()))
		}
	}
	return out
}

func TestRenovateHoldsTheMailServerInItsGeneration(t *testing.T) {
	for image := range bounds {
		for _, problem := range problems(readRules(t), image) {
			t.Error(problem)
		}
	}
}

// A renamed or added image would be offered without a bound.
func TestEveryMailServerImageHasABound(t *testing.T) {
	built := regexp.MustCompile(`(?m)^FROM (ghcr\.io/stalwartlabs/[^:@ ]+)`).FindAllSubmatch(readFile(t, "scripts/private-mail-config/Dockerfile"), -1)
	var images []string
	for _, match := range built {
		images = append(images, string(match[1]))
	}
	slices.Sort(images)
	if want := slices.Sorted(maps.Keys(bounds)); !slices.Equal(images, want) {
		t.Fatalf("the setup image is built from %v, and the bounds cover %v", images, want)
	}
}

// Each unsafe variant of the committed rules must be caught for its own reason.
func TestCheckRejectsUnsafeRules(t *testing.T) {
	for image := range bounds {
		rules := readRules(t)
		index := slices.IndexFunc(rules, func(r rule) bool { return slices.Equal(r.names(), []string{image}) })
		if index < 0 {
			t.Fatalf("no rule names only %s", image)
		}
		edit := func(key string, value any) []rule {
			edited := slices.Clone(rules)
			edited[index] = maps.Clone(rules[index])
			edited[index][key] = value
			return edited
		}
		later := func(r rule) []rule { return append(slices.Clone(rules), r) }
		for name, tc := range map[string]struct {
			rules  []rule
			reason string
		}{
			"missing":                 {slices.Delete(slices.Clone(rules), index, index+1), "no rule names only"},
			"admits the next one":     {edit("allowedVersions", "<3.0.0"), "must be offered only"},
			"has no bound":            {edit("allowedVersions", nil), "must be offered only"},
			"major only":              {edit("matchUpdateTypes", []any{"major"}), "narrowed by matchUpdateTypes"},
			"one file only":           {edit("matchFileNames", []any{"Dockerfile"}), "narrowed by matchFileNames"},
			"replaced for everything": {later(rule{"allowedVersions": "<9.0.0"}), "a later rule replaces"},
			"replaced by a glob":      {later(rule{"matchPackageNames": []any{"ghcr.io/stalwartlabs/**"}, "allowedVersions": "<9.0.0"}), "a later rule replaces"},
			"replaced by a regex":     {later(rule{"matchPackageNames": []any{"/stalwart/"}, "allowedVersions": "<9.0.0"}), "a later rule replaces"},
			"replaced by exclusion":   {later(rule{"matchPackageNames": []any{"!other"}, "allowedVersions": "<9.0.0"}), "a later rule replaces"},
			"replaced in other case":  {later(rule{"matchPackageNames": []any{"other", strings.ToUpper(image)}, "allowedVersions": "<9.0.0"}), "a later rule replaces"},
		} {
			if got := strings.Join(problems(tc.rules, image), "\n"); !strings.Contains(got, tc.reason) {
				t.Errorf("%s, %s: want a problem containing %q, got %q", image, name, tc.reason, got)
			}
		}
		if got := problems(later(rule{"matchPackageNames": []any{"ghcr.io/other/image"}, "allowedVersions": "<9.0.0"}), image); len(got) != 0 {
			t.Errorf("%s: a bound of another package was refused: %v", image, got)
		}
	}
}

// The bounds are those of what the Dockerfile builds. When it builds another generation,
// they and this list are to be decided again.
func TestTheBoundsAreOfTheGenerationThatIsBuilt(t *testing.T) {
	built := map[string]string{}
	for _, match := range regexp.MustCompile(`(?m)^FROM (ghcr\.io/stalwartlabs/[^:@ ]+):v?([0-9.]+)@sha256:`).FindAllSubmatch(readFile(t, "scripts/private-mail-config/Dockerfile"), -1) {
		built[string(match[1])] = string(match[2])
	}
	if want := map[string]string{"ghcr.io/stalwartlabs/cli": "1.0.", "ghcr.io/stalwartlabs/stalwart": "0.16."}; len(built) != len(want) {
		t.Fatalf("the setup image is built from %v", built)
	} else {
		for image, generation := range want {
			if !strings.HasPrefix(built[image], generation) {
				t.Errorf("%s is built from %s, and its bound %s is for %s", image, built[image], bounds[image], generation)
			}
		}
	}
}

// The publisher's pins of 1.x are read by no manager: each belongs to a reviewed schema.
// A comment or a manager that reads them would offer a server that no setup accepts.
func TestRenovateDoesNotManageThePublishersPins(t *testing.T) {
	publisher := string(readFile(t, ".github/workflows/publish-private-mail-bootstrap.yaml"))
	for pin, times := range map[string]int{
		"server: v1.2.1@sha256:": 1, "cli: 2.0.1@sha256:": 1, "server: v1.3.2@sha256:": 1, "cli: 2.0.2@sha256:": 1,
		"migrate: 1.0.8@sha256:": 2, "spam_rules: 3.0.5@sha256:": 2,
	} {
		if strings.Count(publisher, pin) != times {
			t.Errorf("the publisher pins %q %d times", pin, strings.Count(publisher, pin))
		}
	}
	if strings.Contains(publisher, "renovate:") {
		t.Error("a comment hands a pin of the publisher to Renovate")
	}
	var config struct {
		CustomManagers []map[string]any
	}
	if err := json.Unmarshal(readFile(t, ".github/renovate.json"), &config); err != nil || len(config.CustomManagers) == 0 {
		t.Fatal("the managers cannot be read")
	}
	for _, manager := range config.CustomManagers {
		if problem := readsThePins(t, manager); problem != "" {
			t.Error(problem)
		}
	}
}

// readsThePins says how a custom manager reads the publisher's pins. The managers of
// marked comments read every workflow, and the publisher has no such comment.
func readsThePins(t *testing.T, manager map[string]any) string {
	t.Helper()
	notice := isMailReleaseNotice(manager)
	text, err := json.Marshal(manager)
	if err != nil {
		t.Fatal(err)
	}
	for _, word := range []string{"stalwart", "spam_rules", "spam-filter", "migrate:", "publish-private-mail-bootstrap", "private-mail-config"} {
		if !notice && strings.Contains(strings.ToLower(string(text)), word) {
			return "a manager reads the mail server's pins: " + word
		}
	}
	matches, _ := manager["matchStrings"].([]any)
	if len(matches) == 0 {
		return "a manager has no match that can be judged"
	}
	for _, key := range []string{"managerFilePatterns", "fileMatch"} {
		patterns, _ := manager[key].([]any)
		for _, pattern := range patterns {
			expression, slashed := strings.CutPrefix(fmt.Sprint(pattern), "/")
			expression, closed := strings.CutSuffix(expression, "/")
			if key == "managerFilePatterns" && (!slashed || !closed) {
				return "a manager selects files by a glob or a flag that is not judged here: " + expression
			}
			files, err := regexp.Compile(expression)
			if err != nil {
				return "a manager's files cannot be judged: " + expression
			}
			if !files.MatchString(".github/workflows/publish-private-mail-bootstrap.yaml") && !files.MatchString("scripts/private-mail-config/Dockerfile") {
				continue
			}
			for _, match := range matches {
				if !strings.HasPrefix(fmt.Sprint(match), "# renovate: datasource=") {
					return "a manager reads the publisher without a marked comment"
				}
			}
		}
	}
	return ""
}

// A manager can name the files, the image or neither of them.
func TestEveryManagerOfThePublishersPinsIsRefused(t *testing.T) {
	marked := []any{`# renovate: datasource=(?<datasource>\S+)`}
	open := []any{`server: v(?<currentValue>[0-9.]+)@(?<currentDigest>sha256:[0-9a-f]{64})`}
	for name, tc := range map[string]struct {
		manager map[string]any
		refused bool
	}{
		"the file by name":          {map[string]any{"managerFilePatterns": []any{`/^\.github/workflows/publish-private-mail-bootstrap\.yaml$/`}, "matchStrings": open, "depNameTemplate": "x"}, true},
		"every workflow":            {map[string]any{"managerFilePatterns": []any{`/^\.github/workflows/.+\.ya?ml$/`}, "matchStrings": open, "depNameTemplate": "x"}, true},
		"every file":                {map[string]any{"managerFilePatterns": []any{"/.*/"}, "matchStrings": open}, true},
		"the Dockerfile":            {map[string]any{"managerFilePatterns": []any{"/Dockerfile$/"}, "matchStrings": open}, true},
		"by the older key":          {map[string]any{"fileMatch": []any{`workflows/.+`}, "matchStrings": open}, true},
		"by a plain name":           {map[string]any{"managerFilePatterns": []any{"other/x.yaml"}, "matchStrings": open}, true},
		"with a flag":               {map[string]any{"managerFilePatterns": []any{"/PUBLISH-PRIVATE.*/i"}, "matchStrings": open}, true},
		"by a glob":                 {map[string]any{"managerFilePatterns": []any{"**/*.yaml"}, "matchStrings": open}, true},
		"by the image's template":   {map[string]any{"managerFilePatterns": []any{"/^other$/"}, "matchStrings": open, "depNameTemplate": "ghcr.io/StalwartLabs/Stalwart"}, true},
		"one open match of two":     {map[string]any{"managerFilePatterns": []any{`/workflows/`}, "matchStrings": append(append([]any{}, marked...), open...)}, true},
		"without a match":           {map[string]any{"managerFilePatterns": []any{`/workflows/`}}, true},
		"files that cannot be read": {map[string]any{"managerFilePatterns": []any{`/(?=x)/`}, "matchStrings": open}, true},
		"marked comments":           {map[string]any{"managerFilePatterns": []any{`/^\.github/workflows/.+\.ya?ml$/`}, "matchStrings": marked}, false},
		"another file":              {map[string]any{"managerFilePatterns": []any{`/^ksail\.prod\.ya?ml$/`}, "matchStrings": open}, false},
	} {
		if problem := readsThePins(t, tc.manager); (problem != "") != tc.refused {
			t.Errorf("%s: refused = %v: %s", name, problem != "", problem)
		}
	}
}
