package portaldirectory

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"text/template"
	"text/template/parse"

	"gopkg.in/yaml.v3"
)

func manifest(t *testing.T, name string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "..", name))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

func field(t *testing.T, doc map[string]any, keys ...string) any {
	t.Helper()
	var value any = doc
	for _, key := range keys {
		mapping, ok := value.(map[string]any)
		if !ok {
			t.Fatalf("%s is not a mapping", key)
		}
		value = mapping[key]
	}
	return value
}

func render(t *testing.T, source string) string {
	t.Helper()
	return renderWithInputs(t, source, nil)
}

func renderWithInputs(t *testing.T, source string, overrides map[string]string) string {
	t.Helper()
	inputs := map[string]string{
		"portal_web_password":           "synthetic-password",
		"portal_zitadel_org_id":         "123456789",
		"portal_zitadel_token":          "synthetic-token",
		"company_stripe_key":            "rk_test_fixture",
		"company_stripe_webhook_secret": "whsec_fixture",
		"company_stripe_tax_rate":       "txr_fixture",
	}
	maps.Copy(inputs, overrides)
	output, err := execute(source, inputs)
	if err != nil {
		t.Fatal(err)
	}
	return output
}

// templateFuncs are the External Secrets v2 (sprig) functions the templates
// use, with sprig's semantics: fromJson yields nil for input that is not JSON,
// get yields "" for a missing key, also on a nil map, and fails on anything but
// a map, dict makes an empty map, trim and toJson do what they say, toString formats any other value with %v, and kindIs compares the
// reflect kind ("invalid" for nil).
var templateFuncs = template.FuncMap{
	"kindIs": func(kind string, value any) bool { return reflect.ValueOf(value).Kind().String() == kind },
	"regexMatch": func(pattern, value string) bool {
		matched, _ := regexp.MatchString(pattern, value)
		return matched
	},
	"fromJson": func(value string) any {
		var output any
		if err := json.Unmarshal([]byte(value), &output); err != nil {
			return nil
		}
		return output
	},
	"dict": func() map[string]any { return map[string]any{} },
	"trim": strings.TrimSpace,
	"toJson": func(value any) string {
		output, err := json.Marshal(value)
		if err != nil {
			return ""
		}
		return string(output)
	},
	"get": func(values map[string]any, key string) any {
		if value, ok := values[key]; ok {
			return value
		}
		return ""
	},
	"toString": func(value any) string {
		switch v := value.(type) {
		case string:
			return v
		case []byte:
			return string(v)
		case error:
			return v.Error()
		case fmt.Stringer:
			return v.String()
		default:
			return fmt.Sprintf("%v", v)
		}
	},
}

// numinaRecord is the invoice key record as External Secrets reads it whole.
func numinaRecord(key string) string {
	record, _ := json.Marshal(map[string]string{"api-key": key})
	return string(record)
}

// execute renders like External Secrets' v2 engine: string values, a missing
// field reference is an error, and index returns "" for a missing key.
func execute(source string, inputs map[string]string) (string, error) {
	tpl, err := template.New("runtime").Funcs(templateFuncs).Option("missingkey=error").Parse(source)
	if err != nil {
		return "", err
	}
	var output bytes.Buffer
	if err := tpl.Execute(&output, inputs); err != nil {
		return "", err
	}
	return output.String(), nil
}

func TestRemovalFilesAreEmptyAndInactive(t *testing.T) {
	doc := manifest(t, "k8s/bases/apps/tenants/business-site/external-secret-runtime.yaml")
	data := field(t, doc, "spec", "target", "template", "data").(map[string]any)
	for _, file := range []string{"portal-removal-guard", "portal-removal-writer", "portal-removal-journal"} {
		if data[file] != "{}" {
			t.Errorf("expected an empty %s file", file)
		}
	}
	settings := render(t, data["portal-settings"].(string))
	if strings.Contains(settings, "PORTAL_ACCOUNT_REMOVAL_") || strings.Contains(settings, "PORTAL_ACCOUNT_EXPIRY_") {
		t.Fatal("account removal must stay off until the protected rehearsal and registration pass")
	}
}

func TestRuntimeSettingsEnableTheCustomerDirectory(t *testing.T) {
	doc := manifest(t, "k8s/bases/apps/tenants/business-site/external-secret-runtime.yaml")
	source, ok := field(t, doc, "spec", "target", "template", "data", "portal-settings").(string)
	if !ok {
		t.Fatal("missing runtime settings template")
	}
	if strings.Contains(source, "portalCustomerDirectoryEnabled") {
		t.Fatal("production settings still contain the temporary customer directory switch")
	}
	settings := render(t, source)
	for _, expected := range []string{
		"PORTAL_ZITADEL_URL=https://accounts.devantler.tech\n",
		"PORTAL_ZITADEL_ORG_ID=123456789\n",
		"PORTAL_ZITADEL_TOKEN_PROJECTION_FILE=/run/webapp-inputs/portal-zitadel-token\n",
		"PORTAL_SMTP_USERNAME_FILE=/run/webapp-inputs/smtp-username\n",
		"PORTAL_SMTP_PASSWORD_FILE=/run/webapp-inputs/smtp-password\n",
	} {
		if !strings.Contains(settings, expected) {
			t.Errorf("production settings omitted %q", expected)
		}
	}
	for _, retired := range []string{"PORTAL_CLIENT_PREVIEW_", "PORTAL_SUPPORT_FLAG"} {
		if strings.Contains(settings, retired) {
			t.Errorf("production settings still contain %q", retired)
		}
	}
	if !strings.Contains(settings, "PORTAL_OIDC_CLIENT_ID=business-portal\n") {
		t.Fatal("production settings omitted existing sign-in configuration")
	}
}

// The maintainer switched on requests and quotes for test customers, request
// cancellation before ordering and company-funded orders in the fixed company
// workspace. Customer orders paid by Numina invoice, bound to the live company,
// come only with a stored key. Card billing still requires a separate decision.
// Project progress is on because the terms say customers can follow their project
// (business-site#1713). An agent decided it under the maintainer's standing direction.
// The code download is on because the terms promise customers their code (business-site#901).
// The website check is on so that we can try it on our own example site before a customer relies on it (business-site#2081).
// The news page is on because the price list sells a news section that customers update themselves (business-site#1987).
func TestRuntimeSettingsSwitchOnOnlyTheDecidedCapabilities(t *testing.T) {
	doc := manifest(t, "k8s/bases/apps/tenants/business-site/external-secret-runtime.yaml")
	source, ok := field(t, doc, "spec", "target", "template", "data", "portal-settings").(string)
	if !ok {
		t.Fatal("missing runtime settings template")
	}
	const on = `{"defaultVariant":"on","variants":[{"name":"on","value":true}]}`
	const liveCompany = "8c0b3f83-3fcd-4e09-9601-f87c34f565ad"
	decided := []string{
		"PORTAL_IDENTITY_FLAG", "PORTAL_ISSUE_REPORTS_FLAG", "PORTAL_HOSTING_NOTICES_FLAG", "PORTAL_REQUESTS_FLAG", "PORTAL_CUSTOMER_INTRODUCTION_FLAG", "PORTAL_TRIAGE_FLAG",
		"PORTAL_PROPOSALS_FLAG", "PORTAL_PROPOSAL_SHARING_FLAG", "PORTAL_PROPOSAL_ACCEPTANCE_FLAG", "PORTAL_DELIVERY_WINDOW_FLAG", "PORTAL_UPDATE_TERMS_FLAG", "PORTAL_PACE_PURCHASES_FLAG",
		"PORTAL_REQUEST_CANCELLATION_FLAG", "PORTAL_INTERNAL_ORDERING_FLAG", "PORTAL_INTERNAL_REGISTRATION_FLAG", "PORTAL_PROJECT_PROGRESS_FLAG", "PORTAL_PROJECT_CODE_FLAG", "PORTAL_PROJECT_HANDOVER_FLAG", "PORTAL_PROJECT_SNAPSHOT_FLAG", "PORTAL_PROJECT_CONTENT_INVENTORY_FLAG", "PORTAL_NEWS_FLAG", "PORTAL_OPENING_HOURS_FLAG", "PORTAL_WEBSITE_MATERIALS_FLAG",
		"PORTAL_COMPANY_STRIPE_TEST_FLAG", "PORTAL_REVIEW_PREFERENCES_FLAG",
		"PORTAL_PACE_WORK_FLAG", "PORTAL_HOSTED_WEBSITE_CHECK_FLAG",
	}
	for _, tc := range []struct {
		name    string
		inputs  map[string]string
		want    []string
		company string
	}{
		{"without a stored key", nil, decided, ""},
		{"with a stored key", map[string]string{"numina_record": numinaRecord("numi_fixture")}, append(slices.Clone(decided), "PORTAL_INVOICE_BILLING_FLAG"), liveCompany},
		{"with a complete live Stripe record", map[string]string{"stripe_record": stripeRecord("rk_live_fixture", "whsec_fixture", "txr_fixture")}, append(slices.Clone(decided), "PORTAL_CARD_BILLING_FLAG", "PORTAL_EU_SALES_FLAG"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := map[string]string{}
			company := ""
			for _, line := range strings.Split(renderWithInputs(t, source, tc.inputs), "\n") {
				name, value, _ := strings.Cut(line, "=")
				if name == "PORTAL_NUMINA_COMPANY_ID" {
					company = value
				}
				if !strings.HasPrefix(name, "PORTAL_") || !strings.HasSuffix(name, "_FLAG") {
					continue
				}
				if _, repeated := got[name]; repeated {
					t.Errorf("%s is set twice", name)
				}
				got[name] = value
			}
			for _, name := range tc.want {
				if got[name] != on {
					t.Errorf("%s is %q, want it on", name, got[name])
				}
				delete(got, name)
			}
			for name := range got {
				t.Errorf("%s is set without a decision", name)
			}
			if company != tc.company {
				t.Errorf("PORTAL_NUMINA_COMPANY_ID is %q, want %q", company, tc.company)
			}
		})
	}
}

func TestCompanyTestPaymentUsesOnlyItsDedicatedVaultRecord(t *testing.T) {
	doc := manifest(t, "k8s/bases/apps/tenants/business-site/external-secret-runtime.yaml")
	const record = "apps/business-site/stripe-test"
	want := map[string]string{"company_stripe_key": "api-key", "company_stripe_webhook_secret": "webhook-secret", "company_stripe_tax_rate": "tax-rate-id"}
	items, ok := field(t, doc, "spec", "data").([]any)
	if !ok {
		t.Fatal("missing ExternalSecret data")
	}
	for _, item := range items {
		entry := item.(map[string]any)
		key, _ := entry["secretKey"].(string)
		if property, selected := want[key]; selected {
			if field(t, entry, "remoteRef", "key") != record || field(t, entry, "remoteRef", "property") != property ||
				field(t, entry, "sourceRef", "storeRef", "name") != "openbao" || field(t, entry, "sourceRef", "storeRef", "kind") != "SecretStore" {
				t.Errorf("%s does not read the intended property through the tenant's namespaced store", key)
			}
			delete(want, key)
		} else if field(t, entry, "remoteRef", "key") == record {
			t.Errorf("unexpected reader for the company Stripe test record: %s", key)
		}
	}
	if len(want) != 0 {
		t.Fatalf("missing company Stripe test inputs: %v", want)
	}
	for file, input := range map[string]string{
		"portal-company-stripe-key": "rk_test_fixture", "portal-company-stripe-webhook-secret": "whsec_fixture",
	} {
		source := field(t, doc, "spec", "target", "template", "data", file).(string)
		if render(t, source) != input {
			t.Errorf("%s reads the wrong credential", file)
		}
	}
}

func TestCompanyTestPaymentStartsOnlyWithWellFormedInputs(t *testing.T) {
	doc := manifest(t, "k8s/bases/apps/tenants/business-site/external-secret-runtime.yaml")
	source := field(t, doc, "spec", "target", "template", "data", "portal-settings").(string)
	settings := render(t, source)
	for _, expected := range []string{
		"PORTAL_COMPANY_STRIPE_KEY_FILE=/run/webapp-inputs/portal-company-stripe-key\n",
		"PORTAL_COMPANY_STRIPE_WEBHOOK_SECRET_FILE=/run/webapp-inputs/portal-company-stripe-webhook-secret\n",
		"PORTAL_COMPANY_STRIPE_TAX_RATE=txr_fixture\n",
	} {
		if !strings.Contains(settings, expected) {
			t.Errorf("company settings omitted %q", expected)
		}
	}
	for name, overrides := range map[string]map[string]string{
		"live key":           {"company_stripe_key": "rk_live_fixture"},
		"unrestricted key":   {"company_stripe_key": "sk_test_fixture"},
		"empty endpoint key": {"company_stripe_webhook_secret": "whsec_"},
		"malformed tax ID":   {"company_stripe_tax_rate": "txr_fixture\nPORTAL_CARD_BILLING_FLAG=unexpected"},
	} {
		t.Run(name, func(t *testing.T) {
			settings := renderWithInputs(t, source, overrides)
			if strings.Contains(settings, "PORTAL_COMPANY_STRIPE_") || strings.Contains(settings, "PORTAL_CARD_BILLING_FLAG") || !strings.Contains(settings, "PORTAL_IDENTITY_FLAG=") {
				t.Fatal("invalid Stripe test details changed enabled runtime settings")
			}
		})
	}
}

func TestRuntimeTokenAndOrganizationUseTheApprovedExactRecord(t *testing.T) {
	doc := manifest(t, "k8s/bases/apps/tenants/business-site/external-secret-runtime.yaml")
	if got := field(t, doc, "spec", "target", "template", "data", "portal-zitadel-token"); got != "{{ .portal_zitadel_token }}" {
		t.Fatalf("wrong projected token template: %v", got)
	}
	want := map[string]string{"portal_zitadel_token": "token", "portal_zitadel_org_id": "org-id"}
	items, ok := field(t, doc, "spec", "data").([]any)
	if !ok {
		t.Fatal("missing ExternalSecret data")
	}
	for _, item := range items {
		entry := item.(map[string]any)
		key, _ := entry["secretKey"].(string)
		property, selected := want[key]
		if !selected {
			continue
		}
		if field(t, entry, "remoteRef", "key") != "apps/business-site/portal-zitadel" ||
			field(t, entry, "remoteRef", "property") != property ||
			field(t, entry, "sourceRef", "storeRef", "name") != "openbao" ||
			field(t, entry, "sourceRef", "storeRef", "kind") != "ClusterSecretStore" {
			t.Errorf("%s does not read the approved record and shared store", key)
		}
		delete(want, key)
	}
	if len(want) != 0 {
		t.Fatalf("missing remote inputs: %v", want)
	}
}

func TestIdentityPushPublishesTheMatchingOrganization(t *testing.T) {
	doc := manifest(t, "k8s/bases/apps/customer-identity/push-secret-portal-zitadel-token.yaml")
	items := field(t, doc, "spec", "data").([]any)
	if len(items) != 3 {
		t.Fatal("the exact record must contain its token, proved organization and GitHub sign-in")
	}
	want := map[string]bool{"token": true, "org-id": true, "github-sign-in": true}
	for _, item := range items {
		match := field(t, item.(map[string]any), "match").(map[string]any)
		key, _ := match["secretKey"].(string)
		if !want[key] || field(t, match, "remoteRef", "property") != key ||
			field(t, match, "remoteRef", "remoteKey") != "apps/business-site/portal-zitadel" {
			t.Fatalf("unexpected push mapping: %v", key)
		}
		delete(want, key)
	}
}

// The portal's Numina invoice key (business-site server/BILLING.md) is read
// from its owner-maintained record through the tenant's namespaced store. The
// whole record is read and its api-key property picked out in the template, so
// an absent record, or one without that exact property, leaves the projected
// file empty, and the runtime Secret, every other file and the pods are
// unaffected. Only api-key reaches the file.
func TestInvoiceKeyReadsOnlyItsRecordAndMayBeAbsent(t *testing.T) {
	doc := manifest(t, "k8s/bases/apps/tenants/business-site/external-secret-runtime.yaml")
	if field(t, doc, "spec", "target", "deletionPolicy") != "Merge" {
		t.Fatal("an absent invoice key record would fail the whole runtime Secret")
	}
	items, ok := field(t, doc, "spec", "data").([]any)
	if !ok {
		t.Fatal("missing ExternalSecret data")
	}
	readers := 0
	for _, item := range items {
		entry := item.(map[string]any)
		key, _ := entry["secretKey"].(string)
		if key != "numina_record" && field(t, entry, "remoteRef", "key") != "apps/business-site/numina" {
			continue
		}
		readers++
		remoteRef, _ := entry["remoteRef"].(map[string]any)
		_, namesProperty := remoteRef["property"]
		if key != "numina_record" || field(t, entry, "remoteRef", "key") != "apps/business-site/numina" ||
			namesProperty ||
			field(t, entry, "sourceRef", "storeRef", "name") != "openbao" ||
			field(t, entry, "sourceRef", "storeRef", "kind") != "SecretStore" {
			t.Errorf("%s does not read the whole invoice key record through the tenant's namespaced store", key)
		}
	}
	if readers != 1 {
		t.Fatalf("want exactly one reader of the invoice key record, got %d", readers)
	}
	source, ok := field(t, doc, "spec", "target", "template", "data", "numina-api-key").(string)
	if !ok {
		t.Fatal("the invoice key file is not reserved")
	}
	for _, tc := range []struct{ name, record, want string }{
		{"the stored key", `{"api-key":"numi_fixture"}`, "numi_fixture"},
		{"only the key of a record with other properties", `{"api-key":"numi_fixture","note":"other"}`, "numi_fixture"},
		{"one line ending as stored", `{"api-key":"numi_fixture\n"}`, "numi_fixture\n"},
		{"a misnamed property", `{"api_key":"numi_fixture"}`, ""},
		{"an empty record", `{}`, ""},
		{"a bare JSON string", `"numi_fixture"`, ""},
		{"a JSON list", `["numi_fixture"]`, ""},
		{"JSON null", `null`, ""},
		{"a null key", `{"api-key":null}`, ""},
		{"a number", `{"api-key":123}`, ""},
		{"not JSON", `numi_fixture`, ""},
	} {
		got, err := execute(source, map[string]string{"numina_record": tc.record})
		if err != nil || got != tc.want {
			t.Errorf("%s: the invoice key file rendered %d bytes (%v), want %d", tc.name, len(got), err, len(tc.want))
		}
	}
	if got, err := execute(source, map[string]string{}); err != nil || got != "" {
		t.Errorf("an absent record must leave the invoice key file empty, got %d bytes (%v)", len(got), err)
	}
}

// The portal's live Stripe key and webhook secret follow the invoice key's
// rules: one namespaced reader of the whole record, and an absent or malformed
// record leaves both files empty.
func TestLiveStripeFilesReadOnlyTheirRecordAndMayBeAbsent(t *testing.T) {
	doc := manifest(t, "k8s/bases/apps/tenants/business-site/external-secret-runtime.yaml")
	const record = "apps/business-site/stripe"
	readers := 0
	for _, item := range field(t, doc, "spec", "data").([]any) {
		entry := item.(map[string]any)
		key, _ := entry["secretKey"].(string)
		if key != "stripe_record" && field(t, entry, "remoteRef", "key") != record {
			continue
		}
		readers++
		_, namesProperty := entry["remoteRef"].(map[string]any)["property"]
		if key != "stripe_record" || field(t, entry, "remoteRef", "key") != record || namesProperty ||
			field(t, entry, "sourceRef", "storeRef", "name") != "openbao" ||
			field(t, entry, "sourceRef", "storeRef", "kind") != "SecretStore" {
			t.Errorf("%s does not read the whole live Stripe record through the tenant's namespaced store", key)
		}
	}
	if readers != 1 {
		t.Fatalf("want exactly one reader of the live Stripe record, got %d", readers)
	}
	const complete = `{"api-key":"rk_live_fixture","webhook-secret":"whsec_fixture","tax-rate-id":"txr_fixture"}`
	for file, want := range map[string]string{"stripe-api-key": "rk_live_fixture", "stripe-webhook-secret": "whsec_fixture"} {
		source, ok := field(t, doc, "spec", "target", "template", "data", file).(string)
		if !ok {
			t.Fatalf("%s is not reserved", file)
		}
		if got, err := execute(source, map[string]string{"stripe_record": complete}); err != nil || got != want {
			t.Errorf("%s reads the wrong property (%v)", file, err)
		}
		if got, err := execute(source, map[string]string{}); err != nil || got != "" {
			t.Errorf("an absent record must leave %s empty (%v)", file, err)
		}
		for _, malformed := range []string{`{}`, `null`, `"text"`, `["text"]`, "text", `{"api_key":"a","webhook_secret":"b"}`, `{"api-key":null,"webhook-secret":1}`} {
			if got, err := execute(source, map[string]string{"stripe_record": malformed}); err != nil || got != "" {
				t.Errorf("%s with record %s rendered %d bytes (%v), want none", file, malformed, len(got), err)
			}
		}
	}
}

// Merge skips any absent record, so every input except the invoice key, the live Stripe
// record and what the GitHub App needs keeps a plain reference: its absence still fails the render, and External Secrets
// keeps the last good Secret instead of writing an incomplete one.
func TestOnlyTheOptionalRecordsMayBeAbsent(t *testing.T) {
	doc := manifest(t, "k8s/bases/apps/tenants/business-site/external-secret-runtime.yaml")
	templates, ok := field(t, doc, "spec", "target", "template", "data").(map[string]any)
	if !ok {
		t.Fatal("missing runtime template")
	}
	inputs := map[string]string{}
	for _, item := range field(t, doc, "spec", "data").([]any) {
		key, _ := item.(map[string]any)["secretKey"].(string)
		inputs[key] = "fixture"
	}
	inputs["company_stripe_key"], inputs["company_stripe_webhook_secret"], inputs["company_stripe_tax_rate"] = "rk_test_fixture", "whsec_fixture", "txr_fixture"
	inputs["numina_record"] = `{"api-key":"numi_fixture"}`
	inputs["stripe_record"] = `{"api-key":"rk_live_fixture","webhook-secret":"whsec_fixture"}`
	inputs["github_app_record"], inputs["portal_zitadel_record"] = githubAppRecord(nil), `{"github-sign-in":"399000000000000001"}`
	optional := map[string]bool{"numina_record": true, "stripe_record": true, "github_app_record": true, "portal_zitadel_record": true}
	renderAll := func(inputs map[string]string) error {
		for file, source := range templates {
			if _, err := execute(source.(string), inputs); err != nil {
				return fmt.Errorf("%s: %w", file, err)
			}
		}
		return nil
	}
	if err := renderAll(inputs); err != nil {
		t.Fatalf("complete inputs must render: %v", err)
	}
	for key := range inputs {
		without := maps.Clone(inputs)
		delete(without, key)
		err := renderAll(without)
		if optional[key] && err != nil {
			t.Errorf("an absent %s must not fail the runtime Secret: %v", key, err)
		}
		if !optional[key] && err == nil {
			t.Errorf("an absent %s would silently publish an incomplete runtime Secret", key)
		}
	}
	for _, record := range []string{`{}`, `{"api_key":"numi_fixture"}`, "not json", `"numi_fixture"`, `["numi_fixture"]`, `null`} {
		withRecord := maps.Clone(inputs)
		withRecord["numina_record"] = record
		if err := renderAll(withRecord); err != nil {
			t.Errorf("an invoice key record without api-key must not fail the runtime Secret: %v", err)
		}
	}
}

// index returns "" for a name nothing declares, so a template reading a
// renamed or misspelled input would render empty without any error. Every
// name a template reads must be a declared input.
func TestTemplatesReadOnlyDeclaredInputs(t *testing.T) {
	doc := manifest(t, "k8s/bases/apps/tenants/business-site/external-secret-runtime.yaml")
	declared := map[string]bool{}
	for _, item := range field(t, doc, "spec", "data").([]any) {
		key, _ := item.(map[string]any)["secretKey"].(string)
		declared[key] = true
	}
	templates, ok := field(t, doc, "spec", "target", "template", "data").(map[string]any)
	if !ok {
		t.Fatal("missing runtime template")
	}
	read := 0
	for file, source := range templates {
		tpl, err := template.New(file).Funcs(templateFuncs).Parse(source.(string))
		if err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		for _, name := range templateInputs(tpl.Root) {
			read++
			if !declared[name] {
				t.Errorf("%s reads %q, which no data entry declares", file, name)
			}
		}
	}
	if read == 0 {
		t.Fatal("found no template inputs: the walk examined nothing")
	}
}

// templateInputs lists the names a template reads as .name or index . "name".
func templateInputs(node parse.Node) []string {
	var names []string
	switch n := node.(type) {
	case *parse.ListNode:
		if n != nil {
			for _, child := range n.Nodes {
				names = append(names, templateInputs(child)...)
			}
		}
	case *parse.ActionNode:
		names = templateInputs(n.Pipe)
	case *parse.IfNode:
		names = append(append(templateInputs(n.Pipe), templateInputs(n.List)...), templateInputs(n.ElseList)...)
	case *parse.RangeNode:
		names = append(append(templateInputs(n.Pipe), templateInputs(n.List)...), templateInputs(n.ElseList)...)
	case *parse.WithNode:
		names = append(append(templateInputs(n.Pipe), templateInputs(n.List)...), templateInputs(n.ElseList)...)
	case *parse.PipeNode:
		if n != nil {
			for _, cmd := range n.Cmds {
				names = append(names, templateInputs(cmd)...)
			}
		}
	case *parse.CommandNode:
		if len(n.Args) == 3 {
			fn, isIdent := n.Args[0].(*parse.IdentifierNode)
			_, isDot := n.Args[1].(*parse.DotNode)
			key, isString := n.Args[2].(*parse.StringNode)
			if isIdent && fn.Ident == "index" && isDot && isString {
				return []string{key.Text}
			}
		}
		for _, arg := range n.Args {
			names = append(names, templateInputs(arg)...)
		}
	case *parse.FieldNode:
		names = []string{n.Ident[0]}
	}
	return names
}

// The portal refuses to start when a named key file is empty, so only a
// well-formed key names it, binds it to the live company, sets the sales
// account and switches invoice billing on. Anything else leaves the settings
// exactly as without a key. The shape check is loose: Numina documents only the
// numi_ prefix, and the portal checks the key's company and scopes at startup.
func TestInvoiceBillingStartsOnlyWithAWellFormedKey(t *testing.T) {
	doc := manifest(t, "k8s/bases/apps/tenants/business-site/external-secret-runtime.yaml")
	source := field(t, doc, "spec", "target", "template", "data", "portal-settings").(string)
	const on = `{"defaultVariant":"on","variants":[{"name":"on","value":true}]}`
	for name, key := range map[string]string{
		"key":               "numi_fixture",
		"key with LF":       "numi_fixture\n",
		"key with CRLF":     "numi_fixture\r\n",
		"underscore suffix": "numi_Fixture-key_2",
		"other visible":     "numi_fixture.key+2/3=",
		"longest":           "numi_" + strings.Repeat("a", 512),
	} {
		t.Run(name, func(t *testing.T) {
			settings := renderWithInputs(t, source, map[string]string{"numina_record": numinaRecord(key)})
			for _, expected := range []string{
				"PORTAL_NUMINA_TOKEN_FILE=/run/webapp-inputs/numina-api-key\n",
				"PORTAL_NUMINA_COMPANY_ID=8c0b3f83-3fcd-4e09-9601-f87c34f565ad\n",
				"PORTAL_NUMINA_SALES_ACCOUNT=1010\n",
				"PORTAL_INVOICE_BILLING_FLAG=" + on + "\n",
			} {
				if !strings.Contains(settings, expected) {
					t.Errorf("invoice settings omitted %q", expected)
				}
			}
			if strings.Contains(settings, key) {
				t.Error("the settings file must name the key file, never carry the key")
			}
		})
	}
	without := render(t, source)
	if strings.Contains(without, "NUMINA") || strings.Contains(without, "PORTAL_INVOICE_BILLING_FLAG") {
		t.Fatal("invoice billing is on without a stored key")
	}
	records := map[string]string{
		"empty record":      `{}`,
		"misnamed property": `{"api_key":"numi_fixture"}`,
		"number":            `{"api-key":123}`,
		"nested value":      `{"api-key":{"value":"numi_fixture"}}`,
		"list value":        `{"api-key":["numi_fixture"]}`,
		"not a JSON record": "numi_fixture",
		"bare JSON string":  `"numi_fixture"`,
		"JSON list":         `["numi_fixture"]`,
		"JSON null":         `null`,
		"null key":          `{"api-key":null}`,
	}
	for name, key := range map[string]string{
		"empty":             "",
		"prefix only":       "numi_",
		"too long":          "numi_" + strings.Repeat("a", 513),
		"another provider":  "sk_live_fixture",
		"leading space":     " numi_fixture",
		"inner space":       "numi_fixture key",
		"tab":               "numi_fixture\tkey",
		"non-ASCII":         "numi_fixtüre",
		"two line endings":  "numi_fixture\n\n",
		"injected setting":  "numi_fixture\nPORTAL_CARD_BILLING_FLAG=" + on,
		"injected after LF": "numi_fixture\n#",
	} {
		records[name] = numinaRecord(key)
	}
	for name, record := range records {
		t.Run(name, func(t *testing.T) {
			if renderWithInputs(t, source, map[string]string{"numina_record": record}) != without {
				t.Fatal("a malformed key changed the portal settings")
			}
		})
	}
}

// stripeRecord is the live card record as External Secrets reads it whole.
func stripeRecord(key, webhook, taxRate string) string {
	record, err := json.Marshal(map[string]string{"api-key": key, "webhook-secret": webhook, "tax-rate-id": taxRate})
	if err != nil {
		panic(err)
	}
	return string(record)
}

func TestCardBillingStartsOnlyWithACompleteLiveRecord(t *testing.T) {
	doc := manifest(t, "k8s/bases/apps/tenants/business-site/external-secret-runtime.yaml")
	source := field(t, doc, "spec", "target", "template", "data", "portal-settings").(string)
	const on = `{"defaultVariant":"on","variants":[{"name":"on","value":true}]}`
	const key, webhook, rate = "rk_live_fixture", "whsec_fixtureSecret", "txr_fixtureRate"
	for name, record := range map[string]string{
		"values":           stripeRecord(key, webhook, rate),
		"values with LF":   stripeRecord(key+"\n", webhook+"\n", rate),
		"values with CRLF": stripeRecord(key+"\r\n", webhook+"\r\n", rate),
	} {
		t.Run(name, func(t *testing.T) {
			settings := renderWithInputs(t, source, map[string]string{"stripe_record": record})
			for _, expected := range []string{
				"PORTAL_STRIPE_KEY_FILE=/run/webapp-inputs/stripe-api-key\n",
				"PORTAL_STRIPE_WEBHOOK_SECRET_FILE=/run/webapp-inputs/stripe-webhook-secret\n",
				"PORTAL_STRIPE_TAX_RATE=" + rate + "\n",
				"PORTAL_CARD_BILLING_FLAG=" + on + "\n",
				"PORTAL_EU_SALES_FLAG=" + on + "\n",
			} {
				if strings.Count(settings, expected) != 1 {
					t.Errorf("card settings do not hold %q once", expected)
				}
			}
			if strings.Contains(settings, key) || strings.Contains(settings, webhook) {
				t.Error("the settings file must name the key files, never carry their values")
			}
		})
	}
	without := render(t, source)
	if strings.Contains(without, "PORTAL_STRIPE_") || strings.Contains(without, "PORTAL_CARD_BILLING_FLAG") || strings.Contains(without, "PORTAL_EU_SALES_FLAG") {
		t.Fatal("card billing or EU sales is on without a stored record")
	}
	for name, record := range map[string]string{
		"empty record":         `{}`,
		"not a JSON record":    key,
		"JSON list":            `["` + key + `"]`,
		"JSON null":            `null`,
		"only the key":         `{"api-key":"` + key + `"}`,
		"no tax rate":          `{"api-key":"` + key + `","webhook-secret":"` + webhook + `"}`,
		"nested key":           `{"api-key":["` + key + `"],"webhook-secret":"` + webhook + `","tax-rate-id":"` + rate + `"}`,
		"test key":             stripeRecord("rk_test_fixture", webhook, rate),
		"full secret key":      stripeRecord("sk_live_fixture", webhook, rate),
		"prefix only":          stripeRecord("rk_live_", webhook, rate),
		"leading space":        stripeRecord(" "+key, webhook, rate),
		"empty webhook":        stripeRecord(key, "", rate),
		"key as webhook":       stripeRecord(key, key, rate),
		"empty tax rate":       stripeRecord(key, webhook, ""),
		"tax rate line ending": stripeRecord(key, webhook, rate+"\n"),
		"injected key":         stripeRecord(key+"\nPORTAL_X_FLAG="+on, webhook, rate),
		"injected webhook":     stripeRecord(key, webhook+"\n#", rate),
		"injected tax rate":    stripeRecord(key, webhook, rate+"\nPORTAL_X_FLAG="+on),
	} {
		t.Run(name, func(t *testing.T) {
			if renderWithInputs(t, source, map[string]string{"stripe_record": record}) != without {
				t.Fatal("an incomplete or malformed record changed the portal settings")
			}
		})
	}
}
