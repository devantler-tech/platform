package tenanthealth_test

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"
	"text/template"
)

// The model proxy's IDs are stored all together or not at all. The template gets
// only toJson: External Secrets leaves out some Sprig functions, such as fail,
// and a template that names one never pushes (platform#7417).
func TestModelProxyIDsArePushedAllOrNothing(t *testing.T) {
	var source string
	for _, object := range tenantStageResources(t, tenantStage(t, "infrastructure-tenants")) {
		metadata, _ := object["metadata"].(map[string]any)
		if object["kind"] != "PushSecret" || metadata["name"] != "model-proxy-anthropic-federation" {
			continue
		}
		spec, _ := object["spec"].(map[string]any)
		target, _ := spec["template"].(map[string]any)
		data, _ := target["data"].(map[string]any)
		source, _ = data["ids"].(string)
	}
	if source == "" {
		t.Fatal("the stage must render the push of the model proxy's IDs")
	}
	parsed, err := template.New("ids").Option("missingkey=error").Funcs(template.FuncMap{
		"toJson": func(value string) (string, error) {
			encoded, err := json.Marshal(value)
			return string(encoded), err
		},
	}).Parse(source)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{
		"ORGANIZATION_ID": "organization", "WORKSPACE_ID": "workspace",
		"SERVICE_ACCOUNT_ID": "account", "FEDERATION_RULE_ID": "rule",
	}
	var rendered strings.Builder
	if err := parsed.Execute(&rendered, ids); err != nil {
		t.Fatal(err)
	}
	var record map[string]string
	if err := json.Unmarshal([]byte(rendered.String()), &record); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"organization_id": "organization", "workspace_id": "workspace",
		"service_account_id": "account", "federation_rule_id": "rule",
	}
	if !maps.Equal(record, want) {
		t.Fatalf("complete IDs: got %v, want %v", record, want)
	}
	for key := range ids {
		incomplete := maps.Clone(ids)
		incomplete[key] = ""
		rendered.Reset()
		if err := parsed.Execute(&rendered, incomplete); err != nil {
			t.Fatal(err)
		}
		if json.Valid([]byte(rendered.String())) {
			t.Errorf("an empty %s must leave no record to push", key)
		}
	}
}
