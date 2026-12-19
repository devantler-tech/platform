package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const validConfig = `data:
  bookmarks.yaml: |
    - Links:
      - Docs:
        - icon: mdi-book
          href: https://example.com
  settings.yaml: |
    layout:
      Links: {}
  services.yaml: |
    - Apps: []
  custom.css: ""
  custom.js: ""
  docker.yaml: ""
  kubernetes.yaml: |
    mode: cluster
  proxmox.yaml: ""
  widgets.yaml: |
    - search: {}
`

func newHomepageFixture(t *testing.T, config string) string {
	t.Helper()
	root := t.TempDir()
	writeHomepageFixture(t, root, "config.yaml", config)
	return root
}

func writeHomepageFixture(t *testing.T, root, name, contents string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, name), []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
}

func runHomepageFixture(root string) (int, string) {
	var out bytes.Buffer
	status := run([]string{filepath.Join(root, "config.yaml"), root}, &out)
	return status, out.String()
}

func TestEveryHomepageConfigFileIsRequired(t *testing.T) {
	for _, tc := range []struct {
		name, config, diagnostic string
		status                   int
	}{
		{"missing empty file", strings.Replace(validConfig, "  proxmox.yaml: \"\"\n", "", 1), "proxmox.yaml missing", 1},
		{"missing stylesheet", strings.Replace(validConfig, "  custom.css: \"\"\n", "", 1), "custom.css missing", 1},
		{"malformed widgets", strings.Replace(validConfig, "    - search: {}", "    - search: [", 1), "cannot parse widgets.yaml", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, out := runHomepageFixture(newHomepageFixture(t, tc.config))
			if status != tc.status || !strings.Contains(out, tc.diagnostic) {
				t.Fatalf("status=%d output=%s", status, out)
			}
		})
	}
}

func TestPartialAnnotationReadNeverPasses(t *testing.T) {
	root := newHomepageFixture(t, validConfig)
	writeHomepageFixture(t, root, "a.yaml", "gethomepage.dev/group: Other\n")
	if err := os.Symlink(filepath.Join(root, "missing"), filepath.Join(root, "z.yaml")); err != nil {
		t.Fatal(err)
	}
	status, out := runHomepageFixture(root)
	if status != 2 || strings.Contains(out, " valid.") {
		t.Fatalf("partial observation must be unknown: status=%d output=%s", status, out)
	}
}

func TestAmbiguousYAMLIsUnknown(t *testing.T) {
	for _, suffix := range []string{"---\ndata: {}\n", "  bookmarks.yaml: '[]'\n"} {
		t.Run(suffix, func(t *testing.T) {
			status, out := runHomepageFixture(newHomepageFixture(t, validConfig+suffix))
			if status != 2 || strings.Contains(out, " valid.") {
				t.Fatalf("ambiguous input must be unknown: status=%d output=%s", status, out)
			}
		})
	}
}

func TestAnnotationCollisionIsIndependentOfServicesYAML(t *testing.T) {
	root := newHomepageFixture(t, validConfig)
	writeHomepageFixture(t, root, "service.yaml", "metadata:\n  annotations:\n    gethomepage.dev/group: \"Links\"\n")
	status, out := runHomepageFixture(root)
	if status != 1 || !strings.Contains(out, "Links: bookmark group reuses a service group name") {
		t.Fatalf("annotation must independently constrain groups: status=%d output=%s", status, out)
	}
}

func TestMalformedManifestShapeIsUnknown(t *testing.T) {
	for _, input := range []string{"null\n", "{}\n", "data: []\n", "data: false\n"} {
		t.Run(input, func(t *testing.T) {
			if status, out := runHomepageFixture(newHomepageFixture(t, input)); status != 2 {
				t.Fatalf("malformed manifest must be unknown: status=%d output=%s", status, out)
			}
		})
	}
}

type failedWriter struct{}

func (failedWriter) Write([]byte) (int, error) { return 0, os.ErrClosed }

func TestFailedOutputIsUnknown(t *testing.T) {
	root := newHomepageFixture(t, validConfig)
	if status := run([]string{filepath.Join(root, "config.yaml"), root}, failedWriter{}); status != 2 {
		t.Fatalf("unpublished verdict must be unknown: status=%d", status)
	}
}

func TestDiscoveryCannotMissSupportedGroups(t *testing.T) {
	cases := []struct {
		name, config, annotation string
		status                   int
		diagnostic               string
	}{
		{"inline-comment", validConfig, "gethomepage.dev/group: \"Links\" # annotation comment\n", 1, "reuses a service group"},
		{"all-service-keys", strings.Replace(validConfig, "    - Apps: []", "    - Apps: []\n      Links: []", 1), "", 1, "reuses a service group"},
		{"partial-services", strings.Replace(validConfig, "    - Apps: []", "    - Apps: []\n    - malformed", 1), "", 2, "unsupported service"},
		{"wrong-service-list", strings.Replace(validConfig, "    - Apps: []", "    - Apps: invalid", 1), "", 2, "unsupported service"},
		{"invalid-annotation", validConfig, "gethomepage.dev/group: []\n", 2, "unsupported service"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := newHomepageFixture(t, tc.config)
			writeHomepageFixture(t, root, "annotation.yaml", tc.annotation)
			status, out := runHomepageFixture(root)
			if status != tc.status || !strings.Contains(out, tc.diagnostic) {
				t.Fatalf("status=%d output=%s", status, out)
			}
		})
	}
}

func TestDuplicateBookmarkGroupsAreRejected(t *testing.T) {
	config := strings.Replace(validConfig, "  settings.yaml:", "    - Links:\n      - Docs:\n        - icon: mdi-book\n          href: https://example.com\n  settings.yaml:", 1)
	status, out := runHomepageFixture(newHomepageFixture(t, config))
	if status != 1 || !strings.Contains(out, "duplicate bookmark group") {
		t.Fatalf("status=%d output=%s", status, out)
	}
}

func TestScalarMappingKeysPreserveAcceptedYAML(t *testing.T) {
	config := strings.ReplaceAll(validConfig, "Links:", "2026:")
	config = strings.Replace(config, "      - Docs:", "      - 123:", 1)
	if status, out := runHomepageFixture(newHomepageFixture(t, config)); status != 0 {
		t.Fatalf("scalar mapping keys must remain accepted: status=%d output=%s", status, out)
	}
}

func TestScalarKeysKeepTheirTextAndRejectDuplicates(t *testing.T) {
	var value any
	if err := decode([]byte("2026: {1.0: value, true: yes, 2026-10-05: date}\n"), &value); err != nil {
		t.Fatal(err)
	}
	object, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("mapping keys were not strings: %#v", value)
	}
	nested, ok := object["2026"].(map[string]any)
	if !ok || nested["1.0"] != "value" || nested["true"] != "yes" || nested["2026-10-05"] != "date" {
		t.Fatalf("scalar key text changed: %#v", value)
	}
	for _, input := range []string{"2026: one\n\"2026\": two\n", "? [complex, key]\n: value\n", "self: &self {child: *self}\n"} {
		if err := decode([]byte(input), &value); err == nil {
			t.Fatalf("ambiguous or unsupported YAML accepted: %s", input)
		}
	}
}

func TestYAMLAliasesAndMergeKeysRemainSupported(t *testing.T) {
	var value map[string]any
	input := "name: &name 2026\ndefaults: &defaults {icon: mdi-book}\n*name: {<<: *defaults, href: https://example.com}\n"
	if err := decode([]byte(input), &value); err != nil {
		t.Fatal(err)
	}
	merged, ok := value["2026"].(map[string]any)
	if !ok || merged["icon"] != "mdi-book" || merged["href"] != "https://example.com" || value["name"] != 2026 {
		t.Fatalf("alias or merge semantics changed: %#v", value)
	}
}
