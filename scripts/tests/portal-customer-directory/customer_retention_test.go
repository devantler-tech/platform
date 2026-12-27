package portaldirectory

import (
	"encoding/json"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The website's daily check of closed customer sign-ins (platform#8761) gets its own
// read-only logins, a Secret with exactly the three files it accepts, and a network
// rule for exactly three targets. scripts/tests/test-customer-retention-login.sh
// proves what the database login may read.

const retentionTenant = "k8s/bases/apps/tenants/business-site/"

func retentionRecord(values map[string]string) string {
	record, _ := json.Marshal(values)
	return string(record)
}

func retentionFiles(t *testing.T, inputs map[string]string) map[string]string {
	t.Helper()
	doc := manifest(t, retentionTenant+"external-secret-customer-retention.yaml")
	files := map[string]string{}
	for name, source := range field(t, doc, "spec", "target", "template", "data").(map[string]any) {
		output, err := execute(source.(string), inputs)
		if err != nil {
			t.Fatalf("%s does not render: %v", name, err)
		}
		files[name] = output
	}
	if got := slices.Sorted(maps.Keys(files)); !slices.Equal(got, []string{"ca.crt", "reader-token", "settings"}) {
		t.Fatalf("the check accepts exactly ca.crt, reader-token and settings, not %v", got)
	}
	return files
}

// retentionSettings reads the settings as the check does: KEY=value lines, no key twice.
func retentionSettings(t *testing.T, settings string) map[string]string {
	t.Helper()
	values := map[string]string{}
	for line := range strings.Lines(settings) {
		line = strings.TrimSuffix(line, "\n")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, found := strings.Cut(line, "=")
		if _, repeated := values[key]; !found || repeated || strings.TrimSpace(line) != line {
			t.Fatalf("the check refuses this line of %s", key)
		}
		values[key] = value
	}
	return values
}

// requireRetentionDatabase reads the address as the check does: its own login, the portal
// database, and full TLS verification against the mounted certificate, nothing else.
func requireRetentionDatabase(t *testing.T, address, password string) {
	t.Helper()
	database, err := url.Parse(address)
	if err != nil || database.User == nil {
		t.Fatal("the check cannot read its database address")
	}
	got, present := database.User.Password()
	if !present || got != password {
		t.Fatalf("database password = %q, want %q", got, password)
	}
	database.User = url.User(database.User.Username())
	const want = "postgres://portal_customer_retention@business-site-portal-db-rw.business-site.svc:5432/portal" +
		"?sslmode=verify-full&sslrootcert=/run/customer-retention/ca.crt"
	if database.String() != want {
		t.Fatalf("database address = %s, want %s", database, want)
	}
}

func TestRetentionSecretHoldsExactlyTheThreeFiles(t *testing.T) {
	// Characters that would end the password too early if they were not escaped.
	const password = "fictional+p@ss/word?"
	files := retentionFiles(t, map[string]string{
		"ca": "fictional-ca\n",
		"record": retentionRecord(map[string]string{
			"database-password": password, "token": "fictional-token",
			"org-id": "123", "control-id": "456",
		}),
	})
	if files["ca.crt"] != "fictional-ca\n" || files["reader-token"] != "fictional-token" {
		t.Fatalf("wrong certificate or token file: %q", files)
	}
	want := map[string]string{
		"PORTAL_OIDC_ISSUER":                   "https://login.devantler.tech",
		"PORTAL_OPERATOR_SUBJECTS":             "CiRjM2JjNGNjNS00NDNmLTRjODYtODRhZS01MTZlMzYyOTY0NTESEGN1c3RvbWVyLXppdGFkZWw",
		"PORTAL_ZITADEL_URL":                   "https://accounts.devantler.tech",
		"PORTAL_ZITADEL_ORG_ID":                "123",
		"PORTAL_ZITADEL_TOKEN_PROJECTION_FILE": "/run/customer-retention/reader-token",
		"PORTAL_RETENTION_CONTROL_ID":          "456",
	}
	got := retentionSettings(t, files["settings"])
	requireRetentionDatabase(t, got["PORTAL_DATABASE_URL"], password)
	delete(got, "PORTAL_DATABASE_URL")
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("settings = %v, want %v", got, want)
	}
	// The check compares people with the same operator, sign-in service and directory
	// as the portal, so these three must follow the portal's own settings.
	portal := render(t, field(t, manifest(t, retentionTenant+"external-secret-runtime.yaml"),
		"spec", "target", "template", "data", "portal-settings").(string))
	for _, key := range []string{"PORTAL_OIDC_ISSUER", "PORTAL_OPERATOR_SUBJECTS", "PORTAL_ZITADEL_URL"} {
		if !strings.Contains("\n"+portal, "\n"+key+"="+want[key]+"\n") {
			t.Errorf("%s differs from the portal's own settings", key)
		}
	}
}

func TestRetentionSecretStaysReadyWithoutItsRecord(t *testing.T) {
	complete := map[string]string{"database-password": "fictional", "token": "fictional-token", "org-id": "123", "control-id": "456"}
	without := func(key string) map[string]string {
		values := maps.Clone(complete)
		delete(values, key)
		return values
	}
	for name, values := range map[string]map[string]string{
		"no record": nil, "empty record": {}, "no password": without("database-password"),
		"no token": without("token"), "no organization": without("org-id"), "no control": without("control-id"),
	} {
		t.Run(name, func(t *testing.T) {
			inputs := map[string]string{} // Merge skips a record that does not exist.
			if values != nil {
				inputs["record"] = retentionRecord(values)
			}
			files := retentionFiles(t, inputs)
			settings := retentionSettings(t, files["settings"])
			if len(settings) != 7 || files["ca.crt"] != "" || files["reader-token"] != values["token"] ||
				settings["PORTAL_ZITADEL_ORG_ID"] != values["org-id"] || settings["PORTAL_RETENTION_CONTROL_ID"] != values["control-id"] {
				t.Fatalf("a missing value must stay empty, so that the check refuses it: %q", files)
			}
			requireRetentionDatabase(t, settings["PORTAL_DATABASE_URL"], values["database-password"])
		})
	}
}

func TestRetentionSecretReadsOnlyItsOwnRecordAndTheCertificate(t *testing.T) {
	doc := manifest(t, retentionTenant+"external-secret-customer-retention.yaml")
	want := []any{
		map[string]any{"secretKey": "record", "remoteRef": map[string]any{"key": "apps/business-site/customer-retention"}},
		map[string]any{"secretKey": "ca", "remoteRef": map[string]any{"key": "apps/business-site/portal-db-ca", "property": "ca"}},
	}
	if got := field(t, doc, "spec", "data"); !reflect.DeepEqual(got, want) {
		t.Fatalf("inputs = %v, want %v", got, want)
	}
	if spec := field(t, doc, "spec").(map[string]any); spec["dataFrom"] != nil {
		t.Fatal("the Secret must not take whole records as files")
	}
	target := field(t, doc, "spec", "target").(map[string]any)
	if target["name"] != "business-site-customer-retention" || target["deletionPolicy"] != "Merge" ||
		field(t, target, "template").(map[string]any)["mergePolicy"] != nil {
		t.Fatalf("a missing record must leave the check's own Secret ready: %v", target)
	}
	// Everything that fills the record: the directory reader and the database login.
	pushed := map[string]string{}
	for _, name := range []string{
		"k8s/bases/apps/customer-identity/push-secret-customer-retention-zitadel-token.yaml",
		retentionTenant + "push-secret-portal-db-customer-retention.yaml",
	} {
		doc := manifest(t, name)
		source := field(t, doc, "spec", "selector", "secret", "name").(string)
		for _, item := range field(t, doc, "spec", "data").([]any) {
			match := field(t, item.(map[string]any), "match").(map[string]any)
			if field(t, match, "remoteRef", "remoteKey") != "apps/business-site/customer-retention" {
				t.Fatalf("%s writes to another record", name)
			}
			pushed[field(t, match, "remoteRef", "property").(string)] = source + "/" + match["secretKey"].(string)
		}
	}
	if want := map[string]string{
		"token":             "customer-retention-zitadel-token/token",
		"org-id":            "customer-retention-zitadel-token/org-id",
		"control-id":        "customer-retention-zitadel-token/control-id",
		"database-password": "business-site-portal-db-customer-retention/password",
	}; !maps.Equal(pushed, want) {
		t.Fatalf("the record is filled from %v, want %v", pushed, want)
	}
	// A PushSecret fails on a key its Secret does not have, and would hold back a
	// release. So the Secret starts with a placeholder for each of them.
	placeholders := field(t, manifest(t, "k8s/bases/apps/customer-identity/secret-customer-retention-zitadel-token.yaml"), "stringData")
	if want := map[string]any{"token": "PLACEHOLDER", "org-id": "PLACEHOLDER", "control-id": "PLACEHOLDER"}; !reflect.DeepEqual(placeholders, want) {
		t.Fatalf("placeholders = %v, want %v", placeholders, want)
	}
}

func TestRetentionCheckReachesExactlyThreeTargets(t *testing.T) {
	const check = "business-site-customer-retention"
	port := func(number string, protocols ...string) []any {
		var ports []any
		for _, protocol := range protocols {
			ports = append(ports, map[string]any{"port": number, "protocol": protocol})
		}
		return ports
	}
	labels := func(pairs ...string) []any {
		match := map[string]any{}
		for i := 0; i < len(pairs); i += 2 {
			match[pairs[i]] = pairs[i+1]
		}
		return []any{map[string]any{"matchLabels": match}}
	}
	want := map[string]any{
		"endpointSelector": map[string]any{"matchLabels": map[string]any{"app.kubernetes.io/name": check}},
		"egress": []any{
			map[string]any{"toEndpoints": labels("cnpg.io/cluster", "business-site-portal-db"), "toPorts": []any{map[string]any{"ports": port("5432", "TCP")}}},
			map[string]any{"toFQDNs": []any{map[string]any{"matchName": "accounts.devantler.tech"}}, "toPorts": []any{map[string]any{"ports": port("443", "TCP")}}},
			map[string]any{
				"toEndpoints": labels("k8s:io.kubernetes.pod.namespace", "kube-system", "k8s-app", "kube-dns"),
				"toPorts": []any{map[string]any{"ports": port("53", "UDP", "TCP"),
					"rules": map[string]any{"dns": []any{map[string]any{"matchPattern": "*"}}}}},
			},
		},
	}
	if got := field(t, manifest(t, retentionTenant+"cilium-network-policy-customer-retention.yaml"), "spec"); !reflect.DeepEqual(got, want) {
		t.Fatalf("network rule = %v, want %v", got, want)
	}
	// Policies add up, so no other one here may open more for the check's pods.
	paths, err := filepath.Glob(filepath.Join("..", "..", "..", retentionTenant, "*.yaml"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("cannot list the tenant's manifests: %v", err)
	}
	var selecting []string
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Kind string `yaml:"kind"`
			Spec struct {
				EndpointSelector any `yaml:"endpointSelector"`
			} `yaml:"spec"`
		}
		if err := yaml.Unmarshal(data, &doc); err != nil {
			t.Fatal(err)
		}
		if doc.Kind != "CiliumNetworkPolicy" {
			continue
		}
		selector, _ := json.Marshal(doc.Spec.EndpointSelector)
		if strings.Contains(string(selector), check) || !strings.Contains(string(selector), `:`) {
			selecting = append(selecting, filepath.Base(path))
		}
	}
	if !slices.Equal(selecting, []string{"cilium-network-policy-customer-retention.yaml"}) {
		t.Fatalf("policies for the check's pods: %v", selecting)
	}
	ingress := field(t, manifest(t, retentionTenant+"cilium-network-policy-portal-db.yaml"), "spec", "ingress").([]any)[0].(map[string]any)
	if from, _ := json.Marshal(ingress["fromEndpoints"]); !strings.Contains(string(from), `"`+check+`"`) ||
		!reflect.DeepEqual(ingress["toPorts"], []any{map[string]any{"ports": port("5432", "TCP")}}) {
		t.Fatal("the portal database must admit the check on 5432 and nothing more")
	}
}
