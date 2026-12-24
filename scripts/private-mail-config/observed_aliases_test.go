package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"text/template"

	sprig "github.com/go-task/slim-sprig/v3"
	"sigs.k8s.io/yaml"
)

// renderedAliases returns the Secret the ExternalSecret creates, as name/key,
// and what it makes of the list OpenBao holds. slim-sprig is a subset of Sprig, the function library External Secrets
// gives its templates.
func renderedAliases(t *testing.T, maintainer, list string) (secret, aliases string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(observedSettingsDir, "external-secret-maintainer-aliases.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Spec struct {
			Target struct {
				Name     string `json:"name"`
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
	return manifest.Spec.Target.Name + "/aliases", out.String()
}

// Every list the startup setup accepts gives the provider the same aliases, and
// one it refuses gives a value the server cannot hold, which is not the value of
// an empty list.
func TestTheProviderReadsTheListAsTheStartupSetupDoes(t *testing.T) {
	deployment, _ := observedDeployment(t)
	domain, maintainer := deployment.Domain, deployment.Maintainer
	main := maintainer + "@" + domain
	numbered := func(count int) string {
		var list strings.Builder
		for i := range count {
			fmt.Fprintf(&list, "former-%d@%s ", i, domain)
		}
		return list.String()
	}
	for name, test := range map[string]struct {
		list  string
		valid bool
	}{
		"comma-separated":        {"former-a@devantler.tech, Former-B@devantler.tech\n", true},
		"lines":                  {"former-a@devantler.tech\nformer-b@devantler.tech", true},
		"JSON":                   {`["former-a@devantler.tech", " Former-B@devantler.tech"]`, true},
		"JSON with escapes":      {`["former-a\u0040devantler.tech"]`, true},
		"other whitespace":       {"former-a@devantler.tech\vformer-b@devantler.tech\u0085former-c@devantler.tech\u00a0former-d@devantler.tech", true},
		"with the main address":  {main + ",former-a@devantler.tech", true},
		"only the main address":  {main, true},
		"16 aliases":             {main + " " + numbered(16), true},
		"empty":                  {"\n", true},
		"empty JSON":             {"[]", true},
		"another domain":         {"former-a@example.test", false},
		"a domain below":         {"former-a@devantler.tech.example.test", false},
		"no domain":              {"former-a", false},
		"no name":                {"@devantler.tech", false},
		"two at signs":           {"former-a@b@devantler.tech", false},
		"a name twice":           {"former-a@devantler.tech,FORMER-A@devantler.tech", false},
		"two dots":               {"former..a@devantler.tech", false},
		"a dot at the end":       {"former-a.@devantler.tech", false},
		"17 aliases":             {numbered(17), false},
		"too long":               {"former-a@devantler.tech" + strings.Repeat(" ", 4096), false},
		"the main address twice": {main + "," + main, false},
		"unfinished JSON":        {`["former-a@devantler.tech"`, false},
		"a number in JSON":       {`["former-a@devantler.tech", 7]`, false},
	} {
		dir := t.TempDir()
		writeCheckInput(t, dir, "maintainer-aliases", test.list)
		names, _, err := maintainerAliasesInput(dir, domain, maintainer)
		if err == nil {
			deployment.MaintainerAliases = names
			_, err = render(deployment)
		}
		if (err == nil) != test.valid {
			t.Errorf("%s: the startup setup says %v, want valid = %t", name, err, test.valid)
		}
		var want any = map[string]any{"invalid": "MAIL_DOMAIN"}
		if test.valid {
			want = receivingAliasesFor(names, "MAIL_DOMAIN", "enable")
		}
		var got any
		_, aliases := renderedAliases(t, maintainer, test.list)
		if err := json.Unmarshal([]byte(aliases), &got); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: aliases = %v, want %v", name, got, want)
		}
	}
}
