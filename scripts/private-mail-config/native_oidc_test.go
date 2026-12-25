package main

import (
	"encoding/json"
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func nativeOIDCInputs(t *testing.T, issuer string) (inputs, error) {
	t.Helper()
	flags := flag.NewFlagSet("native-oidc", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var names deploymentNames
	names.register(flags)
	if err := flags.Parse([]string{"--runtime-version=1.2.1", "--web-hostname=mail.platform.example.test", "--webmail-hostname=webmail.platform.example.test", "--oidc-issuer=" + issuer}); err != nil {
		return inputs{}, err
	}
	v := fixture()
	names.apply(&v)
	return v, nil
}

func TestNativeOIDCPlanKeepsStrictDirectoryAndIndependentRecovery(t *testing.T) {
	const issuer = "https://dex.platform.example.test"
	const client = "company-mail-admin"
	v, err := nativeOIDCInputs(t, issuer)
	if err != nil {
		t.Fatal(err)
	}
	plan := planObjectsFor(t, v)
	if plan["Authentication"].Value["directoryId"] != "#mail-oidc-directory" {
		t.Fatal("the serving plan must bind the configured directory by its exact ID")
	}
	directory := plan["Directory"].Value["mail-oidc-directory"].(map[string]any)
	if directory["issuerUrl"] != issuer || directory["claimUsername"] != "mail_account" ||
		directory["allowInvalidCerts"] != false || directory["skipAudienceValidation"] != false ||
		directory["allowIdTokenClaims"] != false || directory["opaqueTokenValidation"] != "none" || directory["unscopedTokens"] != "reject" ||
		!policyMatches(map[string]any{client: true, "company-mail-webmail": true}, directory["acceptedAudiences"], "acceptedAudiences") {
		t.Fatal("the serving directory is not restricted to the declared issuer and audience")
	}
	web := plan["Application"].Value["webadmin"].(map[string]any)
	if web["oauthClientId"] != client || !policyMatches(map[string]any{"urn:stalwart:oauth:scope:full": true}, web["oauthScopes"], "oauthScopes") {
		t.Fatal("the installed application does not identify its public client and native recovery scope")
	}
	native := plan["OAuthClient"].Value["mail-oidc-recovery"].(map[string]any)
	if native["clientId"] != client || native["secret"] != nil ||
		!policyMatches(map[string]any{"https://mail.platform.example.test/admin/oauth/callback": true, "https://mail.platform.example.test/account/oauth/callback": true}, native["redirectUris"], "redirectUris") {
		t.Fatal("native recovery must use the same public client with exact callbacks")
	}
	baseline := fixture()
	baseline.RuntimeVersion = "1.2.1"
	recovery := planObjectsFor(t, baseline)
	if recovery["Authentication"].Value["directoryId"] != nil || recovery["Application"].Value["webadmin"].(map[string]any)["oauthClientId"] != nil {
		t.Fatal("recovery baseline delegated account authentication")
	}
	if _, exists := recovery["Directory"]; exists {
		t.Fatal("recovery baseline must not need the external provider")
	}
}

func TestOIDCSetupOmitsAccountPasswords(t *testing.T) {
	dir := bootstrapInputs(t)
	for _, name := range []string{"administrator-password", "maintainer-password", "agent-password"} {
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := loadDeploymentInputs(dir, deploymentNames{}); err == nil {
		t.Fatal("local recovery accepted missing account passwords")
	}
	names := deploymentNames{
		runtimeVersion:  runtimeVersionOption{value: "1.2.1"},
		webHostname:     hostnameOption{value: "mail.platform.example.test"},
		webmailHostname: hostnameOption{value: "webmail.platform.example.test"},
		oidcIssuer:      oidcIssuerOption{value: "https://dex.platform.example.test"},
	}
	for _, test := range []struct {
		name      string
		populated bool
	}{
		{name: "fresh store"},
		{name: "populated store", populated: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			v, err := loadDeploymentInputs(dir, names)
			if err != nil {
				t.Fatal(err)
			}
			if test.populated {
				v.accountIDs = map[string]string{v.Administrator: "a1", v.Maintainer: "a2", v.Agent: "a3"}
			}
			raw, err := render(v)
			if err != nil {
				t.Fatal(err)
			}
			plan, err := planOperations(raw)
			if err != nil {
				t.Fatal(err)
			}
			managed := map[string]bool{v.Administrator: false, v.Maintainer: false, v.Agent: false}
			checkAccount := func(account map[string]any) {
				name, _ := account["name"].(string)
				if _, exists := managed[name]; !exists {
					return
				}
				managed[name] = true
				for key := range account {
					if key == "credentials" || strings.HasPrefix(key, "credentials/") {
						t.Fatal("OIDC setup would change account credentials")
					}
				}
			}
			for _, operation := range plan {
				if operation.Object != "Account" {
					continue
				}
				if test.populated {
					checkAccount(operation.Value)
					continue
				}
				for _, account := range operation.Value {
					checkAccount(account.(map[string]any))
				}
			}
			for name, declared := range managed {
				if !declared {
					t.Errorf("missing managed account %q", name)
				}
			}
		})
	}
}

func TestNativeOIDCRefusesForeignIssuerAndOlderSchema(t *testing.T) {
	for _, issuer := range []string{
		"http://dex.platform.example.test", "https://dex.platform.example.test:8443", "https://dex.platform.example.test/oauth", "https://dex.foreign.test", "https://dex.platform.example.test?tenant=elsewhere",
	} {
		if v, err := nativeOIDCInputs(t, issuer); err == nil {
			if _, err := render(v); err == nil {
				t.Fatalf("unsafe issuer accepted: %s", issuer)
			}
		}
	}
	v, err := nativeOIDCInputs(t, "https://dex.platform.example.test")
	if err != nil {
		t.Fatal(err)
	}
	v.RuntimeVersion = "0.16.27"
	if _, err := render(v); err == nil {
		t.Fatal("legacy Stalwart accepted a native OIDC plan")
	}
}

func TestNativeOIDCRequiresDistinctAdministrationAndWebmailHosts(t *testing.T) {
	v, err := nativeOIDCInputs(t, "https://dex.platform.example.test")
	if err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"", v.webHostname} {
		v.webmailHostname = host
		if _, err := render(v); err == nil {
			t.Fatalf("accepted native OIDC without a separate webmail host: %q", host)
		}
	}
}

func TestNativeOIDCReadbackRequiresExactAudienceAndScope(t *testing.T) {
	for _, field := range []string{"acceptedAudiences", "oauthScopes"} {
		want := map[string]any{"declared": true}
		if !policyMatches(want, want, field) || policyMatches(want, map[string]any{"declared": true, "extra": true}, field) {
			t.Fatalf("%s is not compared exactly", field)
		}
	}
}

func TestNativeOIDCReadbackBindsTheExactDirectoryReference(t *testing.T) {
	const plan = `{"@type":"upsert","object":"Directory","matchOn":["description"],"value":{"mail-oidc-directory":{"@type":"Oidc","description":"Company Email identity provider","acceptedAudiences":{"company-mail-admin":true}}}}
{"@type":"update","object":"Authentication","value":{"directoryId":"#mail-oidc-directory"}}`
	for _, storedID := range []string{"stored-directory", "another-directory"} {
		t.Run(storedID, func(t *testing.T) {
			s := newStoredServer(t, "1.2.1", func(objects storedObjects) {
				objects["Directory"] = map[string]map[string]any{"stored-directory": {
					"id": "stored-directory", "@type": "Oidc", "description": "Company Email identity provider", "acceptedAudiences": map[string]bool{"company-mail-admin": true},
				}}
				objects["Authentication"]["singleton"]["directoryId"] = storedID
			})
			m := recoveryManagement(s.URL, fixture().administratorPassword)
			if err := m.verify(t.Context(), []byte(plan)); (err == nil) != (storedID == "stored-directory") {
				t.Fatalf("directory reference check got %v for %s", err, storedID)
			}
		})
	}
}

func TestNativeOIDCInventoryRefusesAnUnrelatedClient(t *testing.T) {
	for _, candidate := range []string{"company-mail-admin", "external"} {
		app := applicationInventoryFixture()
		app["resourceUrl"] = "https://github.com/stalwartlabs/webui/releases/download/v2/webui.zip"
		app["oauthClientId"] = candidate
		raw, err := json.Marshal(withApplicationInventory(inventoryFixture(), app))
		if err != nil {
			t.Fatal(err)
		}
		v1 := strings.NewReplacer(`"enabled"`, `"enable"`, `"tlsImplicit"`, `"implicitTls"`).Replace(string(raw))
		if err := validateInventoryFor([]byte(v1), "1.2.1"); (err == nil) != (candidate == "company-mail-admin") {
			t.Fatalf("native inventory check got %v for %s", err, candidate)
		}
	}
}

func TestLocalRecoveryClearsAnInstalledNativeApplicationScope(t *testing.T) {
	app := applicationInventoryFixture()
	app["resourceUrl"] = "https://github.com/stalwartlabs/webui/releases/download/v2/webui.zip"
	app["oauthClientId"] = "company-mail-admin"
	inventory := receivingInventory(nil, nil)
	// Retain the complete recipient census following the application response.
	methods := inventory["methodResponses"].([]any)
	withApp := withApplicationInventory(inventoryFixture(), app)["methodResponses"].([]any)
	methods[7], methods[8] = withApp[7], withApp[8]
	raw, err := json.Marshal(inventory)
	if err != nil {
		t.Fatal(err)
	}
	var log strings.Builder
	path, output := aliasInputs(t, aliasesSettings, inventory)
	writeCheckInput(t, path, "listener-inventory.json", strings.NewReplacer(`"enabled"`, `"enable"`, `"tlsImplicit"`, `"implicitTls"`).Replace(string(raw)))
	if command([]string{"--input-dir=" + path, "--output-file=" + output, "--runtime-version=1.2.1"}, &log) != 0 {
		t.Fatalf("local recovery refused a managed native OAuth application: %s", &log)
	}
	data, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	operations, err := planOperations(data)
	if err != nil {
		t.Fatal(err)
	}
	for _, operation := range operations {
		if operation.Object == "Application" {
			fields := operation.Value["webadmin"].(map[string]any)
			if fields["oauthClientId"] != nil || !policyMatches(map[string]any{}, fields["oauthScopes"], "oauthScopes") {
				t.Fatal("local recovery did not clear the installed application's OAuth fields")
			}
			return
		}
	}
	t.Fatal("no recovery operation for the installed application")
}
