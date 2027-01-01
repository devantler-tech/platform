package portaldirectory

import (
	"encoding/base64"
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const (
	runtimeSecret    = "k8s/bases/apps/tenants/business-site/external-secret-runtime.yaml"
	githubAppSetting = "PORTAL_GITHUB_APP_PROJECTION_FILE=/run/webapp-inputs/portal-github-app\n"
	publishedSignIn  = `{"token":"synthetic-token","org-id":"123456789","github-sign-in":"399000000000000001"}`
)

// githubAppValues are the five values as they are stored by hand, made up.
func githubAppValues() map[string]any {
	key := "-----BEGIN RSA PRIVATE KEY-----\n" + strings.Repeat("Zm9v", 16) + "\nZm9vYg==\n-----END RSA PRIVATE KEY-----\n"
	return map[string]any{"app-id": "7654321", "client-id": "Iv23liFixture", "client-secret": "fixture-client-secret",
		"webhook-secret": strings.Repeat("0a", 32) + "\n", "private-key": key}
}

// githubAppRecord is the stored record, with some values changed or, with nil, left out.
func githubAppRecord(changes map[string]any) string {
	values := githubAppValues()
	for name, value := range changes {
		if value == nil {
			delete(values, name)
			continue
		}
		values[name] = value
	}
	record, err := json.Marshal(values)
	if err != nil {
		panic(err)
	}
	return string(record)
}

// renderGitHubApp returns the portal's settings and the App's file.
func renderGitHubApp(t *testing.T, app, directory string) (settings, file string) {
	t.Helper()
	templates := field(t, manifest(t, runtimeSecret), "spec", "target", "template", "data").(map[string]any)
	inputs := map[string]string{"github_app_record": app, "portal_zitadel_record": directory}
	settings = renderWithInputs(t, templates["portal-settings"].(string), inputs)
	file, err := execute(templates["portal-github-app"].(string), inputs)
	if err != nil {
		t.Fatal(err)
	}
	return settings, file
}

func TestGitHubAppFileHoldsEverythingThePortalReads(t *testing.T) {
	settings, file := renderGitHubApp(t, githubAppRecord(nil), publishedSignIn)
	if strings.Count(settings, githubAppSetting) != 1 {
		t.Error("the settings do not name the App's file once")
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(file), &got); err != nil {
		t.Fatalf("the App's file is not JSON: %v", err)
	}
	values := githubAppValues()
	want := map[string]any{"appId": float64(7654321), "clientId": values["client-id"], "slug": "devantler-tech-engineering",
		"privateKey": values["private-key"], "clientSecret": values["client-secret"],
		"webhookSecret": strings.TrimSpace(values["webhook-secret"].(string)), "signInProvider": "399000000000000001"}
	if !reflect.DeepEqual(got, want) {
		t.Error("the App's file does not hold exactly the seven values the portal reads")
	}
	for name, value := range values {
		if strings.Contains(settings, strings.TrimSpace(value.(string))) {
			t.Errorf("the settings must name the App's file, never carry its %s", name)
		}
	}
	// The page has a switch of its own, which the maintainer has not decided yet.
	if strings.Contains(settings, "PORTAL_REPOSITORIES_FLAG=") {
		t.Error("the App's record must not turn on the page for repositories")
	}
}

// The portal, public site included, refuses to start with an unusable file. So with anything
// missing or malformed the settings are the same as without the App, and the file is empty.
func TestGitHubAppStaysOutUntilEverythingIsThere(t *testing.T) {
	without, file := renderGitHubApp(t, "", "")
	if strings.Contains(without, "PORTAL_GITHUB_APP_") || file != "" {
		t.Fatal("the App is set up without a stored record")
	}
	cases := map[string][2]string{
		"no record":                   {"", publishedSignIn},
		"empty record":                {`{}`, publishedSignIn},
		"not JSON":                    {"text", publishedSignIn},
		"JSON list":                   {`["text"]`, publishedSignIn},
		"JSON null":                   {`null`, publishedSignIn},
		"no directory record":         {githubAppRecord(nil), ""},
		"sign-in not published":       {githubAppRecord(nil), `{"token":"synthetic-token","org-id":"123456789"}`},
		"sign-in empty":               {githubAppRecord(nil), `{"github-sign-in":""}`},
		"sign-in not an ID":           {githubAppRecord(nil), `{"github-sign-in":"PLACEHOLDER"}`},
		"app ID with letters":         {githubAppRecord(map[string]any{"app-id": "12ab"}), publishedSignIn},
		"app ID zero":                 {githubAppRecord(map[string]any{"app-id": "0"}), publishedSignIn},
		"client ID with a space":      {githubAppRecord(map[string]any{"client-id": "Iv23 li"}), publishedSignIn},
		"client secret on two lines":  {githubAppRecord(map[string]any{"client-secret": "one\ntwo"}), publishedSignIn},
		"webhook secret too short":    {githubAppRecord(map[string]any{"webhook-secret": strings.Repeat("a", 31)}), publishedSignIn},
		"private key without its end": {githubAppRecord(map[string]any{"private-key": "-----BEGIN RSA PRIVATE KEY-----\nZm9v\n"}), publishedSignIn},
		"private key on one line":     {githubAppRecord(map[string]any{"private-key": "Zm9vYmFy"}), publishedSignIn},
	}
	for name := range githubAppValues() {
		cases["without "+name] = [2]string{githubAppRecord(map[string]any{name: nil}), publishedSignIn}
		cases["empty "+name] = [2]string{githubAppRecord(map[string]any{name: ""}), publishedSignIn}
		cases["list as "+name] = [2]string{githubAppRecord(map[string]any{name: []string{"a", "b"}}), publishedSignIn}
	}
	for name, records := range cases {
		t.Run(name, func(t *testing.T) {
			settings, file := renderGitHubApp(t, records[0], records[1])
			if settings != without {
				t.Error("an incomplete App changed the portal's settings")
			}
			if file != "" {
				t.Error("an incomplete App left something in its file")
			}
		})
	}
}

func TestGitHubAppReadsOnlyItsRecordAndThePublishedSignIn(t *testing.T) {
	want := map[string][2]string{
		"github_app_record":     {"apps/business-site/github-app", "SecretStore"},
		"portal_zitadel_record": {"apps/business-site/portal-zitadel", "ClusterSecretStore"},
	}
	for _, item := range field(t, manifest(t, runtimeSecret), "spec", "data").([]any) {
		entry := item.(map[string]any)
		key, _ := entry["secretKey"].(string)
		source, known := want[key]
		if !known {
			if field(t, entry, "remoteRef", "key") == "apps/business-site/github-app" {
				t.Errorf("%s also reads the App's record", key)
			}
			continue
		}
		delete(want, key)
		_, namesProperty := entry["remoteRef"].(map[string]any)["property"]
		if namesProperty || field(t, entry, "remoteRef", "key") != source[0] ||
			field(t, entry, "sourceRef", "storeRef", "name") != "openbao" ||
			field(t, entry, "sourceRef", "storeRef", "kind") != source[1] {
			t.Errorf("%s does not read its whole record through the approved store", key)
		}
	}
	if len(want) != 0 {
		t.Fatalf("missing inputs: %v", want)
	}
}

// keepGitHubSignIn runs the setup's own function against a made-up Secret.
func keepGitHubSignIn(t *testing.T, kept, id, patchMode string) (map[string]string, string, error) {
	t.Helper()
	encode := func(value string) string { return base64.StdEncoding.EncodeToString([]byte(value)) }
	data := map[string]string{"token": encode("synthetic-token"), "org-id": encode("123456789")}
	if kept != "" {
		data["github-sign-in"] = encode(kept)
	}
	initial, err := json.Marshal(map[string]any{"data": data})
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "secret.json")
	if err := os.WriteFile(file, initial, 0o600); err != nil {
		t.Fatal(err)
	}
	harness := `set -euo pipefail
changes=()
portal_token_secret=business-portal-zitadel-token
state=$1 patch_mode=$3
fail() { printf '%s\n' "$1" >&2; exit 1; }
secret_json() { [[ $1 == "$portal_token_secret" ]] || fail 'wrong source'; cat "$state"; }
patch_secret() {
  [[ $2 == "$portal_token_secret" ]] || fail 'wrong destination'
  [[ $patch_mode != ignore ]] || return 0
  jq -s '.[0] * .[1]' "$state" <(printf '%s' "$1") > "$state.next"
  mv "$state.next" "$state"
}
`
	cmd := exec.Command("bash", "-s", "--", file, id, patchMode)
	cmd.Stdin = strings.NewReader(harness + producerFunction(t, "keep_portal_github_sign_in") +
		"\nkeep_portal_github_sign_in \"$2\"\nprintf 'changes=%s' \"${#changes[@]}\"\n")
	output, runErr := cmd.CombinedOutput()
	final, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal(final, &result); err != nil {
		t.Fatal(err)
	}
	decoded := map[string]string{}
	for name, value := range result.Data {
		plain, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			t.Fatal(err)
		}
		decoded[name] = string(plain)
	}
	return decoded, string(output), runErr
}

func TestSetupRecordsTheGitHubSignInCustomersUse(t *testing.T) {
	const id = "399000000000000001"
	untouched := map[string]string{"token": "synthetic-token", "org-id": "123456789"}
	recorded := maps.Clone(untouched)
	recorded["github-sign-in"] = id
	for name, tc := range map[string]struct{ kept, changes string }{
		"first run": {"", "changes=1"}, "another sign-in": {"123", "changes=1"}, "already recorded": {id, "changes=0"},
	} {
		t.Run(name, func(t *testing.T) {
			data, output, err := keepGitHubSignIn(t, tc.kept, id, "apply")
			if err != nil || output != tc.changes || !reflect.DeepEqual(data, recorded) {
				t.Fatalf("the sign-in was not recorded beside the rest: %v: %s", err, output)
			}
		})
	}
	for name, tc := range map[string][2]string{"no ID": {"", "apply"}, "not an ID": {"null", "apply"}, "write not kept": {id, "ignore"}} {
		t.Run(name, func(t *testing.T) {
			data, _, err := keepGitHubSignIn(t, "", tc[0], tc[1])
			if err == nil || !reflect.DeepEqual(data, untouched) {
				t.Fatal("the setup went on without a recorded sign-in")
			}
		})
	}
	// Both ways of setting up the sign-in record the one that is then in force.
	flow := producerFunction(t, "reconcile_portal_github")
	for _, call := range []string{
		"reconcile_shared_instance_login on \"$shared_customer_idp\"\n    keep_portal_github_sign_in \"$shared_customer_idp\"",
		"keep_portal_github_sign_in \"$legacy_customer_idp\"\n  fi",
	} {
		if strings.Count(flow, call) != 1 {
			t.Errorf("the setup does not record the sign-in in force with %q", call)
		}
	}
}
