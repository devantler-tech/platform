package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const healthy = `{"metadata":{"name":"imap","generation":2},"spec":{"forProvider":{"object":"Imap","value":{"n":9007199254740993,"off":null}},"managementPolicies":["Observe"],"providerConfigRef":{"kind":"ClusterProviderConfig","name":"default"}},"status":{"conditions":[` +
	`{"type":"Synced","status":"True","observedGeneration":2},{"type":"Ready","status":"True"}],"atProvider":{}}}`

func check(t *testing.T, status int, body string, want ...string) (string, error) {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Method + " " + r.URL.Path; got != "GET "+settingsPath {
			t.Errorf("unexpected request %q", got)
		}

		w.WriteHeader(status)

		if _, err := io.WriteString(w, body); err != nil {
			t.Errorf("write fixture response: %v", err)
		}
	}))
	defer server.Close()

	live, err := read(t.Context(), server.Client(), server.URL)
	if err != nil {
		return "", err
	}

	var output strings.Builder

	settings := map[string]map[string]any{}
	for _, name := range want {
		settings[name] = specDefaults()
		settings[name]["managementPolicies"] = []any{"Observe"}
		settings[name]["forProvider"] = map[string]any{
			"object": "Imap", "value": map[string]any{"n": json.Number("9007199254740993"), "off": nil},
		}
	}

	err = verify(settings, live, &output)

	return output.String(), err
}

func list(items ...string) string {
	return `{"kind":"SettingList","metadata":{},"items":[` + strings.Join(items, ",") + `]}`
}

func TestMatchingSettingsPass(t *testing.T) {
	output, err := check(t, http.StatusOK, list(healthy), "imap")
	if err != nil || output != "All 1 Settings matched the mail server when last observed.\n" {
		t.Fatalf("got %q, %v", output, err)
	}
}

func TestDifferenceIsReported(t *testing.T) {
	for name, observed := range map[string]string{
		"imap: differs in maxAuthFailures\n": `"atProvider":{"differs":["maxAuthFailures"]}`,
		"imap: waits for a reload\n":         `"atProvider":{"reloadPending":true}`,
	} {
		output, err := check(t, http.StatusOK, list(strings.Replace(healthy, `"atProvider":{}`, observed, 1)), "imap")
		if !errors.Is(err, errDiffers) || output != name {
			t.Errorf("got %q, %v, want %q", output, err, name)
		}
	}
}

// Each of these must fail, and never as a plain difference: the check could not
// see the whole answer.
func TestUnknownIsNeverAResult(t *testing.T) {
	differs := strings.Replace(healthy, `"atProvider":{}`, `"atProvider":{"differs":["x"]}`, 1)

	for name, test := range map[string]struct {
		status int
		body   string
		want   []string
	}{
		"forbidden":            {http.StatusForbidden, `{}`, []string{"imap"}},
		"not a list":           {http.StatusOK, `{"kind":"Status"}`, []string{"imap"}},
		"another page":         {http.StatusOK, `{"kind":"SettingList","metadata":{"continue":"x"},"items":[` + healthy + `]}`, []string{"imap"}},
		"nothing declared":     {http.StatusOK, list(), nil},
		"missing":              {http.StatusOK, list(), []string{"imap"}},
		"missing beside drift": {http.StatusOK, list(differs), []string{"http", "imap"}},
		"not in Git":           {http.StatusOK, list(healthy), []string{}},
		"never observed":       {http.StatusOK, list(healthy[:strings.Index(healthy, `,"status"`)] + `}`), []string{"imap"}},
		"another value live":   {http.StatusOK, list(strings.Replace(healthy, "740993", "740992", 1)), []string{"imap"}},
		"older spec and drift": {http.StatusOK, list(strings.Replace(differs, "740993", "740992", 1)), []string{"imap"}},
		"other policies live":  {http.StatusOK, list(strings.Replace(healthy, `["Observe"]`, `["*"]`, 1)), []string{"imap"}},
		"other server live":    {http.StatusOK, list(strings.Replace(healthy, `"name":"default"`, `"name":"other"`, 1)), []string{"imap"}},
		"value lost live":      {http.StatusOK, list(strings.Replace(healthy, `,"off":null`, ``, 1)), []string{"imap"}},
		"observation failed":   {http.StatusOK, list(strings.Replace(healthy, `"Synced","status":"True"`, `"Synced","status":"False"`, 1)), []string{"imap"}},
		"older spec observed":  {http.StatusOK, list(strings.Replace(healthy, `"generation":2`, `"generation":3`, 1)), []string{"imap"}},
	} {
		if _, err := check(t, test.status, test.body, test.want...); err == nil || errors.Is(err, errDiffers) {
			t.Errorf("%s: got %v, want an unknown result", name, err)
		}
	}
}

func TestAccountNamesAreReadOrRefused(t *testing.T) {
	const secret = `{"kind":"Secret","data":{"private_mail_administrator":"Y2hpZWY=","private_mail_agent":"YWdlbnQ=","private_mail_maintainer":"b3duZXI="}}`

	for name, test := range map[string]struct {
		status int
		body   string
		valid  bool
	}{
		"all names": {http.StatusOK, secret, true},
		"forbidden": {http.StatusForbidden, secret, false},
		"not a Secret": {
			http.StatusOK, strings.Replace(secret, `"Secret"`, `"Status"`, 1), false,
		},
		"a name missing": {
			http.StatusOK, strings.Replace(secret, "private_mail_agent", "other", 1), false,
		},
		"an invalid name": {
			http.StatusOK, strings.Replace(secret, "YWdlbnQ=", "QmFkIE5hbWU=", 1), false,
		},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if got := r.Method + " " + r.URL.Path; got != "GET "+namesPath {
				t.Errorf("unexpected request %q", got)
			}

			w.WriteHeader(test.status)

			if _, err := io.WriteString(w, test.body); err != nil {
				t.Errorf("write fixture response: %v", err)
			}
		}))
		names, err := readNames(t.Context(), server.Client(), server.URL)
		server.Close()

		if (err == nil) != test.valid {
			t.Errorf("%s: got %v", name, err)
		}

		if test.valid && (names["private_mail_administrator"] != "chief" || names["private_mail_agent"] != "agent" || names["private_mail_maintainer"] != "owner") {
			t.Errorf("%s: got %v", name, names)
		}

		if err != nil && strings.Contains(err.Error(), "Bad Name") {
			t.Errorf("%s: the error shows a private value", name)
		}
	}
}

func TestDeclaredReadsEverySettingInGit(t *testing.T) {
	names := map[string]string{"private_mail_administrator": "chief", "private_mail_agent": "agent", "private_mail_maintainer": "owner"}

	settings, err := declared("../../"+settingsDirectory, "../../"+variablesFile, names)
	if err != nil || len(settings) < 51 {
		t.Fatalf("got %d Settings, %v", len(settings), err)
	}

	raw, err := json.Marshal(settings)
	if err != nil || strings.Contains(string(raw), "${domain}") || strings.Contains(string(raw), "${private_") {
		t.Fatalf("a variable is not filled in: %v", err)
	}

	if !strings.Contains(string(raw), "'agent@devantler.tech'") || !strings.Contains(string(raw), "'owner@devantler.tech'") {
		t.Fatal("the account names are not filled in")
	}

	if _, err := declared(t.TempDir(), "../../"+variablesFile, names); err == nil {
		t.Fatal("an empty directory passed")
	}

	variables := filepath.Join(t.TempDir(), "variables.yaml")
	if err := os.WriteFile(variables, []byte("data: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := declared("../../"+settingsDirectory, variables, names); err == nil {
		t.Fatal("variables without a domain passed")
	}
}

// The exit status is all an engineer without the key sees, so it must name the
// first Setting that differs, and never show an unknown result as a difference.
func TestExitStatusNamesTheFirstDifference(t *testing.T) {
	item := func(name, observed string) string {
		named := strings.Replace(healthy, `"name":"imap"`, `"name":"`+name+`"`, 1)

		return strings.Replace(named, `"atProvider":{}`, `"atProvider":{`+observed+`}`, 1)
	}

	const differs, reload = `"differs":["x"]`, `"reloadPending":true`

	for name, test := range map[string]struct {
		items []string
		want  int
	}{
		"all match":                       {[]string{item("a", ""), item("b", ""), item("c", "")}, 0},
		"one is missing":                  {[]string{item("a", differs), item("b", "")}, 2},
		"one waits for a reload":          {[]string{item("a", ""), item("b", reload), item("c", "")}, 3},
		"the first differs":               {[]string{item("a", differs), item("b", ""), item("c", "")}, 11},
		"two differ, listed in any order": {[]string{item("c", differs), item("b", differs), item("a", "")}, 12},
		"a reload comes before":           {[]string{item("a", reload), item("b", ""), item("c", differs)}, 13},
	} {
		_, err := check(t, http.StatusOK, list(test.items...), "c", "a", "b")
		if got := exitStatus(err); got != test.want {
			t.Errorf("%s: status %d, want %d (%v)", name, got, test.want, err)
		}
	}

	if got := exitStatus(differences{first: maxExit}); got != 1 {
		t.Errorf("a place beyond the range gave %d", got)
	}
}

// The place in the exit status is looked up among the file names.
func TestFilesSortLikeTheirSettings(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "..", settingsDirectory, "setting-*.yaml"))
	if err != nil || len(files) == 0 || exitDiffers+len(files) > maxExit {
		t.Fatalf("got %d manifests, %v", len(files), err)
	}

	var names []string

	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}

		name := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(file), "setting-"), ".yaml")
		if !strings.Contains(string(raw), "\n  name: "+name+"\n") {
			t.Errorf("%s holds a Setting with another name", filepath.Base(file))
		}

		names = append(names, name)
	}

	if !slices.IsSorted(names) {
		t.Error("the file names sort in another order than the Settings")
	}
}
