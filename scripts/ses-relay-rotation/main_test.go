package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type awsFixture func(*http.Request) (*http.Response, error)

func (f awsFixture) Do(request *http.Request) (*http.Response, error) { return f(request) }

const (
	fixtureAccount = "123456789012"
	fixtureRole    = "arn:aws:iam::123456789012:role/operators/relay"
	fixtureCaller  = "arn:aws:sts::123456789012:assumed-role/relay/ses-relay-rotation-preflight"
	fixtureUser    = "relay"
	fixtureKey     = "serving-key-fixture"
	fixtureToken   = "projected-token-fixture"
)

func TestPreflightUsesWorkloadIdentityAndRequiresOneFreeKeySlot(t *testing.T) {
	t.Parallel()

	const (
		unverifiedIdentity = "relay preflight could not verify the projected AWS identity"
		noCapacity         = "relay preflight requires exactly one key in a complete inventory"
		unverifiedKey      = "relay preflight could not verify the current serving key"
		unreadableKeys     = "relay preflight could not read the key inventory"
	)
	active := keyMetadata(fixtureUser, fixtureKey, "Active")
	for _, test := range []struct {
		name        string
		caller      string
		inventory   string
		truncated   bool
		denyList    bool
		wantErr     string
		wantIAMCall bool
	}{
		{name: "serving key and a free slot", caller: fixtureCaller, inventory: active, wantIAMCall: true},
		{name: "wrong role", caller: strings.Replace(fixtureCaller, "/relay/", "/different/", 1), wantErr: unverifiedIdentity},
		{name: "wrong account", caller: strings.Replace(fixtureCaller, fixtureAccount, "999999999999", 1), wantErr: unverifiedIdentity},
		{name: "wrong session", caller: strings.Replace(fixtureCaller, sessionName, "different", 1), wantErr: unverifiedIdentity},
		{name: "no key", caller: fixtureCaller, wantErr: noCapacity, wantIAMCall: true},
		{name: "second key occupies the slot", caller: fixtureCaller, inventory: active + keyMetadata(fixtureUser, "other-key", "Inactive"),
			wantErr: noCapacity, wantIAMCall: true},
		{name: "incomplete page", caller: fixtureCaller, inventory: active, truncated: true, wantErr: noCapacity, wantIAMCall: true},
		{name: "inactive serving key", caller: fixtureCaller, inventory: keyMetadata(fixtureUser, fixtureKey, "Inactive"),
			wantErr: unverifiedKey, wantIAMCall: true},
		{name: "mismatched serving key", caller: fixtureCaller, inventory: keyMetadata(fixtureUser, "other-key", "Active"),
			wantErr: unverifiedKey, wantIAMCall: true},
		{name: "mismatched user", caller: fixtureCaller, inventory: keyMetadata("other-user", fixtureKey, "Active"),
			wantErr: unverifiedKey, wantIAMCall: true},
		{name: "access denied", caller: fixtureCaller, denyList: true, wantErr: unreadableKeys, wantIAMCall: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			config := fixtureConfig(t)
			var actions []string
			client := awsFixture(func(request *http.Request) (*http.Response, error) {
				if err := request.ParseForm(); err != nil {
					t.Error("AWS request form could not be parsed")
					return nil, err
				}
				if request.URL.Scheme != "https" {
					t.Error("AWS request did not use HTTPS")
				}
				action := request.Form.Get("Action")
				actions = append(actions, action)
				switch action {
				case "AssumeRoleWithWebIdentity":
					if request.URL.Host != "sts.eu-central-1.amazonaws.com" ||
						request.Form.Get("RoleArn") != fixtureRole ||
						request.Form.Get("RoleSessionName") != "ses-relay-rotation-preflight" ||
						request.Form.Get("WebIdentityToken") != fixtureToken ||
						request.Header.Get("Authorization") != "" {
						t.Error("STS did not exchange only the projected token for the expected role")
					}
					expires := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
					return awsResponse(http.StatusOK, fmt.Sprintf(`<AssumeRoleWithWebIdentityResponse><AssumeRoleWithWebIdentityResult>
						<Credentials><AccessKeyId>fixture-session-key</AccessKeyId><SecretAccessKey>fixture-signing-value</SecretAccessKey>
						<SessionToken>fixture-session</SessionToken><Expiration>%s</Expiration></Credentials>
						</AssumeRoleWithWebIdentityResult></AssumeRoleWithWebIdentityResponse>`, expires)), nil
				case "GetCallerIdentity":
					assertSignedSession(t, request, "sts.eu-central-1.amazonaws.com")
					return awsResponse(http.StatusOK, fmt.Sprintf(`<GetCallerIdentityResponse><GetCallerIdentityResult>
						<Account>%s</Account><Arn>%s</Arn></GetCallerIdentityResult></GetCallerIdentityResponse>`, fixtureAccount, test.caller)), nil
				case "ListAccessKeys":
					assertSignedSession(t, request, "iam.amazonaws.com")
					if request.Form.Get("UserName") != fixtureUser || request.Form.Get("MaxItems") != "2" {
						t.Error("key inventory did not target the expected IAM user")
					}
					if test.denyList {
						return awsResponse(http.StatusForbidden, "<ErrorResponse><Error><Code>AccessDenied</Code>"+
							"<Message>private provider error detail</Message></Error></ErrorResponse>"), nil
					}
					return awsResponse(http.StatusOK, fmt.Sprintf(`<ListAccessKeysResponse><ListAccessKeysResult>
						<IsTruncated>%t</IsTruncated><AccessKeyMetadata>%s</AccessKeyMetadata>
						</ListAccessKeysResult></ListAccessKeysResponse>`, test.truncated, test.inventory)), nil
				default:
					t.Errorf("unexpected AWS action %q", action)
					return nil, errors.New("unexpected AWS action")
				}
			})
			err := preflight(t.Context(), config, client)
			if test.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || err.Error() != test.wantErr {
				t.Fatal("preflight did not fail with the expected sanitized reason")
			}
			wantActions := "AssumeRoleWithWebIdentity,GetCallerIdentity"
			if test.wantIAMCall {
				wantActions += ",ListAccessKeys"
			}
			if strings.Join(actions, ",") != wantActions {
				t.Fatalf("unexpected AWS actions %v", actions)
			}
		})
	}
}

func TestPreflightRejectsMissingInputsBeforeCallingAWS(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name   string
		change func(*relayConfig)
		want   string
	}{
		{"missing token path", func(config *relayConfig) { config.tokenFile = "" }, "requires a region, token file"},
		{"missing projected token", func(config *relayConfig) { config.tokenFile += ".absent" }, "could not verify the projected AWS identity"},
		{"nonrole ARN", func(config *relayConfig) { config.roleARN = strings.Replace(config.roleARN, ":role/", ":user/", 1) }, "requires an IAM role ARN"},
		{"missing current key", func(config *relayConfig) { config.currentKeyFile += ".absent" }, "could not read the current key ID"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			config := fixtureConfig(t)
			test.change(&config)
			client := awsFixture(func(*http.Request) (*http.Response, error) {
				t.Error("preflight contacted AWS without its required inputs")
				return nil, errors.New("unexpected AWS call")
			})
			if err := preflight(t.Context(), config, client); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatal("preflight did not reject missing inputs")
			}
		})
	}
}

func fixtureConfig(t *testing.T) relayConfig {
	t.Helper()
	dir := t.TempDir()
	config := relayConfig{
		region:         "eu-central-1",
		roleARN:        fixtureRole,
		tokenFile:      filepath.Join(dir, "token"),
		iamUser:        fixtureUser,
		currentKeyFile: filepath.Join(dir, "current"),
	}
	if err := os.WriteFile(config.tokenFile, []byte(fixtureToken), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config.currentKeyFile, []byte(fixtureKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return config
}

func keyMetadata(user, key, status string) string {
	return fmt.Sprintf("<member><UserName>%s</UserName><AccessKeyId>%s</AccessKeyId><Status>%s</Status></member>", user, key, status)
}

func awsResponse(status int, content string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {"text/xml"}},
		Body:       io.NopCloser(strings.NewReader(content)),
	}
}

func assertSignedSession(t *testing.T, request *http.Request, host string) {
	t.Helper()
	if request.URL.Host != host || request.Header.Get("X-Amz-Security-Token") != "fixture-session" ||
		!strings.Contains(request.Header.Get("Authorization"), "Credential=fixture-session-key/") {
		t.Error("AWS did not receive the exchanged role session")
	}
}
