package main

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestBookkeeperReceiptRoutingUsesVerifiedInboundMail(t *testing.T) {
	dir := receiptRoutingInputs(t, "1.2.1", "true")
	v, err := loadInputs(dir)
	if err != nil {
		t.Fatal(err)
	}
	v.MaintainerAliases = []string{"receipts"}
	objects := planObjectsFor(t, v)
	scripts := objects["SieveSystemScript"].Value
	stage := objects["MtaStageData"].Value["script"]
	wantStage := map[string]any{
		"match": map[string]any{
			"0": map[string]any{"if": "authenticated_as != ''", "then": "'reply-threading'"},
			"1": map[string]any{"if": "listener == 'smtp-inbound'", "then": "'bookkeeper-receipt-routing'"},
		},
		"else": "'strip-bookkeeper-receipt-header'",
	}
	if !reflect.DeepEqual(stage, wantStage) {
		t.Fatalf("unexpected receipt script selection: %v", stage)
	}
	for _, name := range []string{"reply-threading", "bookkeeper-receipt-routing", "strip-bookkeeper-receipt-header"} {
		script, ok := scripts[name].(map[string]any)
		if !ok || script["isActive"] != true ||
			!strings.Contains(script["contents"].(string), `deleteheader "X-Bookkeeper-Supplier-Verified";`) {
			t.Fatalf("%s does not remove a supplied receipt marker", name)
		}
	}
	if !strings.HasSuffix(scripts["reply-threading"].(map[string]any)["contents"].(string), replyThreadingBody) {
		t.Fatal("enabled receipt routing changes how replies are threaded")
	}
	inbound := scripts["bookkeeper-receipt-routing"].(map[string]any)["contents"].(string)
	for _, check := range []string{
		`envelope :is "to" ["maintainer@example.test","receipts@example.test"]`,
		`"${env.dmarc.result}" "pass"`,
		`"${env.spam.is_spam}" "0"`,
		`is_intersect(env.dkim.domains, [receipt_domain])`,
		`eval "add_header('X-Bookkeeper-Supplier-Verified', receipt_domain)";`,
	} {
		if !strings.Contains(inbound, check) {
			t.Fatalf("inbound receipt script lacks %q", check)
		}
	}
	if strings.Contains(inbound, `addheader "X-Bookkeeper-Supplier-Verified"`) {
		t.Fatal("inbound receipt marking must not reserialize the signed message")
	}
}

func TestBookkeeperReceiptRoutingRejectsInvalidSettings(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version string
		value   string
	}{
		{name: "unknown runtime", version: "", value: "true"},
		{name: "null", version: "1.2.1", value: "null"},
		{name: "string", version: "1.2.1", value: `"true"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := loadInputs(receiptRoutingInputs(t, tc.version, tc.value)); err == nil {
				t.Fatal("invalid receipt routing setting was accepted")
			}
		})
	}
}

func TestCheckReportsBookkeeperReceiptRoutingDrift(t *testing.T) {
	dir := receiptRoutingInputs(t, "1.2.1", "true")
	v, err := loadInputs(dir)
	if err != nil {
		t.Fatal(err)
	}
	writeCheckInput(t, dir, "maintainer-aliases", "former-a@example.test")
	live := newStoredServerWithInputs(t, v, func(storedObjects) {})
	status, log := runCheck(dir, live.URL)
	if status != checkMatches {
		t.Fatalf("the declared receipt routing reported drift: %s", log)
	}

	missing := newStoredServerWithInputs(t, v, func(stored storedObjects) {
		delete(stored["SieveSystemScript"], "strip-bookkeeper-receipt-header")
	})
	status, log = runCheck(dir, missing.URL)
	if status != checkDrift || !strings.HasPrefix(log, "Email configuration drift in SieveSystemScript:") {
		t.Fatalf("missing receipt sanitizer was not reported: status %d, %s", status, log)
	}
}

func receiptRoutingInputs(t *testing.T, version, value string) string {
	t.Helper()
	dir := inputsFor(t, version)
	path := filepath.Join(dir, "settings.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data = bytes.Replace(data, []byte("{"), []byte(`{"bookkeeperReceiptRouting":`+value+","), 1)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return dir
}
