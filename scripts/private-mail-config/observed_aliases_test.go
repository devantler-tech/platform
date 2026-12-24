package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"text/template"

	"sigs.k8s.io/yaml"
)

// renderedAliases returns what the ExternalSecret makes of the list OpenBao
// holds. The functions do what External Secrets' own of that name do.
func renderedAliases(t *testing.T, maintainer, list string) (string, error) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(observedSettingsDir, "external-secret-maintainer-aliases.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Spec struct {
			Target struct {
				Template struct {
					Data map[string]string `json:"data"`
				} `json:"template"`
			} `json:"target"`
		} `json:"spec"`
	}
	// Flux fills this in on the cluster.
	raw = []byte(strings.ReplaceAll(string(raw), "${private_mail_maintainer}", maintainer))
	if err := yaml.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	functions := template.FuncMap{
		"lower":        strings.ToLower,
		"trimSuffix":   func(suffix, s string) string { return strings.TrimSuffix(s, suffix) },
		"toString":     func(v any) string { return fmt.Sprint(v) },
		"fail":         func(message string) (string, error) { return "", errors.New(message) },
		"regexFindAll": func(expr, s string, n int) []string { return regexp.MustCompile(expr).FindAllString(s, n) },
		"dict": func(pairs ...any) map[string]any {
			d := map[string]any{}
			for i := 0; i < len(pairs); i += 2 {
				d[pairs[i].(string)] = pairs[i+1]
			}
			return d
		},
		"set": func(d map[string]any, key string, v any) map[string]any { d[key] = v; return d },
		"toJson": func(v any) (string, error) {
			b, err := json.Marshal(v)
			return string(b), err
		},
	}
	parsed, err := template.New("aliases").Funcs(functions).Option("missingkey=error").Parse(manifest.Spec.Target.Template.Data["aliases"])
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	err = parsed.Execute(&out, map[string]string{"list": list})
	return out.String(), err
}

// Every form of the list the startup setup accepts gives the provider the same
// aliases, and one it refuses gives none.
func TestTheProviderReadsTheListAsTheStartupSetupDoes(t *testing.T) {
	const domain, maintainer = "devantler.tech", "owner"
	for name, list := range map[string]string{
		"comma-separated":       "former-a@devantler.tech, Former-B@devantler.tech\n",
		"lines":                 "former-a@devantler.tech\nformer-b@devantler.tech",
		"JSON":                  `["former-a@devantler.tech", "former-b@devantler.tech"]`,
		"with the main address": "owner@devantler.tech,former-a@devantler.tech",
		"empty":                 "\n",
		"empty JSON":            "[]",
		"another domain":        "former-a@example.test",
		"no domain":             "former-a",
	} {
		dir := t.TempDir()
		writeCheckInput(t, dir, "maintainer-aliases", list)
		names, _, wantErr := maintainerAliasesInput(dir, domain, maintainer)
		text, err := renderedAliases(t, maintainer, list)
		if (err != nil) != (wantErr != nil) {
			t.Errorf("%s: rendering = %v, but the startup setup says %v", name, err, wantErr)
		}
		if err != nil {
			continue
		}
		var got map[string]any
		if err := json.Unmarshal([]byte(text), &got); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if want := receivingAliasesFor(names, "MAIL_DOMAIN", "enable"); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: aliases = %v, want %v", name, got, want)
		}
	}
}
