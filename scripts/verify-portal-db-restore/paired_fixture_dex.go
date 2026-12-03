package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	pairedFixtureCreateProject = "/zitadel.project.v2.ProjectService/CreateProject"
	pairedFixtureReadProject   = "/zitadel.project.v2.ProjectService/GetProject"
	pairedFixtureCreateOIDCApp = "/zitadel.application.v2.ApplicationService/CreateApplication"
	pairedFixtureReadOIDCApp   = "/zitadel.application.v2.ApplicationService/GetApplication"
	pairedFixtureDexAppName    = "Paired restore fixture sign-in"
	pairedFixtureCodeGrant     = "OIDC_GRANT_TYPE_AUTHORIZATION_CODE"
	pairedFixtureCodeResponse  = "OIDC_RESPONSE_TYPE_CODE"
	pairedFixtureBasicAuth     = "OIDC_AUTH_METHOD_TYPE_BASIC"
	pairedFixtureWebApp        = "OIDC_APP_TYPE_WEB"
)

var pairedFixtureClientID = regexp.MustCompile(`^[a-zA-Z0-9._@-]{1,200}$`)
var errPairedFixtureProjectionStarting = errors.New("fictional provider projection is starting")

type pairedFixtureDexCredentials struct {
	ClientID     string `json:"clientId"`
	ClientSecret string `json:"clientSecret"`
	Redirect     string `json:"redirect"`
}

func (c pairedFixtureDexCredentials) valid() bool {
	return pairedFixtureClientID.MatchString(c.ClientID) && len(c.ClientSecret) >= 20 && len(c.ClientSecret) <= 2048 &&
		!strings.ContainsAny(c.ClientSecret, "\r\n\x00")
}

func readPairedFixtureDexCredential(root *os.Root, run, digest string) (pairedFixtureDexCredentials, error) {
	data, err := pairedFixtureSeedBytes(root, "dex-client.json")
	sum := sha256.Sum256(data)
	var credential pairedFixtureDexCredentials
	callback := "https://" + pairedFixtureHost(pairedFixtureDexServiceName, run) + "/callback"
	if err != nil || !digits.MatchString(run) || hex.EncodeToString(sum[:]) != digest ||
		!readPairedRestoreInput(bytes.NewReader(data), &credential) || !credential.valid() || credential.Redirect != callback {
		return pairedFixtureDexCredentials{}, refusal{"fixture-broker-credential"}
	}
	return credential, nil
}

func (p pairedFixtureProvider) provisionDexClient(ctx context.Context, run string) (pairedFixtureDexCredentials, error) {
	org, err := p.authorizedOrganization(ctx, run)
	if err != nil {
		return pairedFixtureDexCredentials{}, err
	}
	project, err := p.createDexProject(ctx, run, org)
	if err != nil {
		return pairedFixtureDexCredentials{}, refusal{"fictional-dex-project"}
	}
	callback := "https://" + pairedFixtureHost(pairedFixtureDexServiceName, run) + "/callback"
	credentials, err := p.createDexApp(ctx, org, project, callback)
	if err != nil {
		return pairedFixtureDexCredentials{}, err
	}
	return credentials, nil
}

func (p pairedFixtureProvider) createDexProject(ctx context.Context, run, org string) (string, error) {
	name := "Paired restore fixture " + run
	response, err := p.request(ctx, http.MethodPost, pairedFixtureCreateProject, org, object{
		"organizationId": org, "name": name, "projectAccessRequired": true,
	})
	project := str(response, "projectId")
	if err != nil || !digits.MatchString(project) {
		return "", errRefused
	}
	readback, err := p.readCreatedDexObject(ctx, pairedFixtureReadProject, org, object{"projectId": project})
	if err != nil || str(readback, "project", "projectId") != project || str(readback, "project", "organizationId") != org ||
		str(readback, "project", "name") != name || value(readback, "project", "projectAccessRequired") != true {
		return "", errRefused
	}
	return project, nil
}

func (p pairedFixtureProvider) createDexApp(ctx context.Context, org, project, callback string) (pairedFixtureDexCredentials, error) {
	reply, err := p.request(ctx, http.MethodPost, pairedFixtureCreateOIDCApp, org, object{
		"projectId": project, "name": pairedFixtureDexAppName, "oidcConfiguration": object{
			"redirectUris": []string{callback}, "responseTypes": []string{pairedFixtureCodeResponse},
			"grantTypes": []string{pairedFixtureCodeGrant}, "applicationType": pairedFixtureWebApp,
			"authMethodType": pairedFixtureBasicAuth, "loginVersion": object{"loginV1": object{}},
		},
	})
	appID := str(reply, "applicationId")
	clientID := str(reply, "oidcConfiguration", "clientId")
	secret := str(reply, "oidcConfiguration", "clientSecret")
	credential := pairedFixtureDexCredentials{ClientID: clientID, ClientSecret: secret, Redirect: callback}
	if err != nil || !digits.MatchString(appID) || !credential.valid() {
		return pairedFixtureDexCredentials{}, refusal{"fictional-dex-app-create"}
	}
	readback, err := p.readCreatedDexObject(ctx, pairedFixtureReadOIDCApp, org, object{"applicationId": appID})
	if err != nil {
		return pairedFixtureDexCredentials{}, refusal{"fictional-dex-app-read"}
	}
	if str(readback, "application", "applicationId") != appID ||
		str(readback, "application", "projectId") != project || str(readback, "application", "name") != pairedFixtureDexAppName ||
		str(readback, "application", "state") != "APPLICATION_STATE_ACTIVE" || !matchesFixtureDexApp(readback, clientID, callback) {
		return pairedFixtureDexCredentials{}, refusal{"fictional-dex-app-binding"}
	}
	return credential, nil
}

// A successful native write can precede its read projection. Only the exact
// read of the returned object can wait. A refused write is never repeated.
func (p pairedFixtureProvider) readCreatedDexObject(ctx context.Context, path, org string, body object) (object, error) {
	bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	poll := time.NewTicker(250 * time.Millisecond)
	defer poll.Stop()
	for {
		result, err := p.request(bounded, http.MethodPost, path, org, body)
		if !errors.Is(err, errPairedFixtureProjectionStarting) {
			return result, err
		}
		select {
		case <-poll.C:
		case <-bounded.Done():
			return nil, errRefused
		}
	}
}

func matchesFixtureDexApp(readback object, clientID, callback string) bool {
	cfg, ok := value(readback, "application", "oidcConfiguration").(map[string]any)
	if !ok || str(cfg, "clientId") != clientID || value(cfg, "loginVersion", "loginV1") == nil ||
		cfg["developmentMode"] != nil && cfg["developmentMode"] != false {
		return false
	}
	// The zero-valued web and secret-basic enums may be absent from protobuf JSON.
	if method := cfg["authMethodType"]; method != nil && method != pairedFixtureBasicAuth {
		return false
	}
	if appType := cfg["applicationType"]; appType != nil && appType != pairedFixtureWebApp {
		return false
	}
	for field, expected := range map[string]string{
		"redirectUris": callback, "responseTypes": pairedFixtureCodeResponse, "grantTypes": pairedFixtureCodeGrant,
	} {
		got, ok := cfg[field].([]any)
		if !ok || len(got) != 1 || got[0] != expected {
			return false
		}
	}
	return true
}

// Reserving the run's private output before provisioning prevents a concurrent
// or repeated invocation from minting an extra client. A failed operation
// leaves an empty reservation and requires a fresh disposable source.
func writePairedFixtureDexCredential(directory string, provision func() (pairedFixtureDexCredentials, error)) error {
	if !filepath.IsAbs(directory) {
		return errRefused
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return errRefused
	}
	defer func() { _ = root.Close() }()
	file, err := root.OpenFile("paired-fixture-dex.json", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return errRefused
	}
	defer func() { _ = file.Close() }()
	credential, err := provision()
	if err != nil {
		return err
	}
	if json.NewEncoder(file).Encode(credential) != nil || file.Sync() != nil {
		return errRefused
	}
	return nil
}
