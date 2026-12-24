package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"text/template"

	sprig "github.com/go-task/slim-sprig/v3"
	"sigs.k8s.io/yaml"
)

// renderedAliases returns what the ExternalSecret makes of the list OpenBao
// holds. slim-sprig is a subset of Sprig, the function library External Secrets
// gives its templates.
func renderedAliases(t *testing.T, maintainer, list string) string {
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
	parsed, err := template.New("aliases").Funcs(sprig.TxtFuncMap()).Option("missingkey=error").Parse(manifest.Spec.Target.Template.Data["aliases"])
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := parsed.Execute(&out, map[string]string{"list": list}); err != nil {
		t.Fatalf("a failed template stops Flux for everything that waits for it: %v", err)
	}
	return out.String()
}

// Every list the startup setup accepts gives the provider the same aliases, and
// one it refuses gives a value the server cannot hold, which is not the value of
// an empty list.
func TestTheProviderReadsTheListAsTheStartupSetupDoes(t *testing.T) {
	const domain, maintainer = "devantler.tech", "owner"
	for name, test := range map[string]struct {
		list  string
		valid bool
	}{
		"comma-separated":        {"former-a@devantler.tech, Former-B@devantler.tech\n", true},
		"lines":                  {"former-a@devantler.tech\nformer-b@devantler.tech", true},
		"JSON":                   {`["former-a@devantler.tech", " Former-B@devantler.tech"]`, true},
		"JSON with escapes":      {`["former-a\u0040devantler.tech"]`, true},
		"with the main address":  {"owner@devantler.tech,former-a@devantler.tech", true},
		"only the main address":  {"owner@devantler.tech", true},
		"empty":                  {"\n", true},
		"empty JSON":             {"[]", true},
		"another domain":         {"former-a@example.test", false},
		"a domain below":         {"former-a@devantler.tech.example.test", false},
		"no domain":              {"former-a", false},
		"no name":                {"@devantler.tech", false},
		"two at signs":           {"former-a@b@devantler.tech", false},
		"a name twice":           {"former-a@devantler.tech,FORMER-A@devantler.tech", false},
		"the main address twice": {"owner@devantler.tech,owner@devantler.tech", false},
		"unfinished JSON":        {`["former-a@devantler.tech"`, false},
		"a number in JSON":       {`["former-a@devantler.tech", 7]`, false},
	} {
		dir := t.TempDir()
		writeCheckInput(t, dir, "maintainer-aliases", test.list)
		names, _, err := maintainerAliasesInput(dir, domain, maintainer)
		if (err == nil) != test.valid {
			t.Errorf("%s: the startup setup says %v, want valid = %t", name, err, test.valid)
		}
		var want any = map[string]any{"invalid": "MAIL_DOMAIN"}
		if test.valid {
			want = receivingAliasesFor(names, "MAIL_DOMAIN", "enable")
		}
		var got any
		if err := json.Unmarshal([]byte(renderedAliases(t, maintainer, test.list)), &got); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: aliases = %v, want %v", name, got, want)
		}
	}
}
