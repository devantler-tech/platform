package main

import (
	"bytes"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/siderolabs/talos/pkg/machinery/config/generate"
	"github.com/siderolabs/talos/pkg/machinery/config/machine"
)

const (
	syntheticUser   = "synthetic-user"
	syntheticSecret = "synthetic-secret-value"

	signIn = `  registries:
    config:
      ghcr.io:
        auth:
          username: ` + syntheticUser + `
          password: ` + syntheticSecret + "\n"

	authDocument = `---
apiVersion: v1alpha1
kind: RegistryAuthConfig
name: ghcr.io
username: ` + syntheticUser + `
password: ` + syntheticSecret + "\n"

	otherDocument = `---
apiVersion: v1alpha1
kind: NetworkDefaultActionConfig
ingress: block
`
)

var leading = regexp.MustCompile(`(?m)^( +)`)

// generated is one worker configuration as Talos writes it. Making its keys is
// slow, so the tests share it.
var generated = sync.OnceValues(func() ([]byte, error) {
	input, err := generate.NewInput("synthetic", "https://192.0.2.1:6443", "1.36.4")
	if err != nil {
		return nil, err
	}
	provider, err := input.Config(machine.TypeWorker)
	if err != nil {
		return nil, err
	}
	return provider.Bytes()
})

// workerConfig adds block under machine and documents after the generated one.
func workerConfig(t *testing.T, block string, documents ...string) []byte {
	t.Helper()
	raw, err := generated()
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if strings.Count(text, "\nmachine:\n") != 1 || strings.Contains(text, "\n    registries:") {
		t.Fatal("the generated configuration has another layout")
	}
	text = strings.Replace(text, "\nmachine:\n", "\nmachine:\n"+indented(block), 1)
	return []byte(text + strings.Join(documents, ""))
}

// indented widens the two-space blocks in these tests to the four spaces Talos
// writes.
func indented(block string) string {
	return leading.ReplaceAllString(block, "$1$1")
}

func TestInspectTellsTheTwoFormsApart(t *testing.T) {
	mirror := "  registries:\n    mirrors:\n      ghcr.io:\n        endpoints: [https://mirror.example]\n"
	otherHost := strings.Replace(signIn, "ghcr.io", "registry.example", 1)
	for _, tc := range []struct {
		name      string
		block     string
		documents []string
		want      finding
	}{
		{"neither", "", []string{otherDocument}, finding{}},
		{"old block", signIn, []string{otherDocument}, finding{machine: true}},
		{"document", "", []string{otherDocument, authDocument}, finding{document: true}},
		{"both", signIn, []string{authDocument}, finding{machine: true, document: true}},
		{"mirror only", mirror, nil, finding{mirror: true}},
		{"another registry", otherHost, nil, finding{other: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := inspectText(workerConfig(t, tc.block, tc.documents...))
			if err != nil || got != tc.want {
				t.Fatalf("got %+v, %v", got, err)
			}
		})
	}
	for name, raw := range map[string]string{
		"empty": "", "not yaml": "password: [" + syntheticSecret,
		"unknown field":   "version: v1alpha1\nmachine:\n  " + syntheticSecret + ": 1\n",
		"no machine part": otherDocument,
	} {
		if _, err := inspectText([]byte(raw)); err != errConfig {
			t.Errorf("%s: want the fixed error, got %v", name, err)
		}
	}
}

// The result must be the input with only the sign-in's own lines missing.
func TestRemovalCutsOnlyTheSignIn(t *testing.T) {
	mirrors := "    mirrors:\n      docker.io:\n        endpoints:\n          - https://mirror.example\n"
	otherHost := "      registry.example:\n        auth:\n          username: other\n          password: other-value\n"
	tls := "        tls:\n          insecureSkipVerify: true\n"
	auth := "        auth:\n          username: " + syntheticUser + "\n          password: " + syntheticSecret + "\n"
	for _, tc := range []struct{ name, before, after, path string }{
		{"alone", signIn, "", "machine.registries"},
		{"with mirrors", strings.Replace(signIn, "registries:\n", "registries:\n"+mirrors, 1), "  registries:\n" + mirrors, "machine.registries.config"},
		{"with another registry", signIn + otherHost, "  registries:\n    config:\n" + otherHost, "machine.registries.config.ghcr.io"},
		{"before other registry settings", "  registries:\n    config:\n      ghcr.io:\n" + auth + tls, "  registries:\n    config:\n      ghcr.io:\n" + tls, "machine.registries.config.ghcr.io.auth"},
		{"after other registry settings", "  registries:\n    config:\n      ghcr.io:\n" + tls + auth, "  registries:\n    config:\n      ghcr.io:\n" + tls, "machine.registries.config.ghcr.io.auth"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := workerConfig(t, tc.before, otherDocument, authDocument)
			want := bytes.Replace(raw, []byte("\nmachine:\n"+indented(tc.before)), []byte("\nmachine:\n"+indented(tc.after)), 1)
			got, path, err := withoutSignIn(raw)
			if err != nil || path != tc.path || !bytes.Equal(got, want) {
				t.Fatalf("path %q, error %v, exact cut %t", path, err, bytes.Equal(got, want))
			}
			left := finding{document: true, other: strings.Contains(tc.after, "registry.example")}
			if found, err := inspectText(got); err != nil || found != left {
				t.Fatalf("after the cut: %+v, %v", found, err)
			}
		})
	}
}

func TestRemovalRefusesWhatItCannotProve(t *testing.T) {
	for name, block := range map[string]string{
		"nothing to remove": "",
		"one-line form":     "  registries: {config: {ghcr.io: {auth: {username: a, password: b}}}}\n",
		"one-line sign-in":  "  registries:\n    config:\n      ghcr.io: {auth: {username: a, password: b}}\n",
		"value over lines":  "  registries:\n    config:\n      ghcr.io:\n        auth:\n          password: |-\n            one\n            two\n",
		"comment-like rest": "  registries:\n    config:\n      ghcr.io:\n        auth:\n          password: |-\n            # looks like a comment\n",
		"quoted over lines": "  registries:\n    config:\n      ghcr.io:\n        auth:\n          password: \"one\n            # two\"\n",
	} {
		t.Run(name, func(t *testing.T) {
			if out, path, err := withoutSignIn(workerConfig(t, block)); err != errScope || out != nil || path != "" {
				t.Fatalf("not refused: %q, %v", path, err)
			}
		})
	}
}

func TestSameSettingsIgnoresLayoutOnly(t *testing.T) {
	a := []byte("a: 1\nb:\n  - x\n---\nkind: K\n")
	for text, want := range map[string]bool{
		"b: [x]\na: 1\n---\nkind: K\n": true,
		"a: 2\nb: [x]\n---\nkind: K\n": false,
		"a: 1\nb: [x]\n":               false,
		"":                             false,
		"a: [":                         false,
	} {
		if sameSettings(a, []byte(text)) != want {
			t.Errorf("%q: want %t", text, want)
		}
	}
	if sameSettings(nil, nil) {
		t.Error("two empty settings prove nothing")
	}
}
