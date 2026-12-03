package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const pairedFixtureOrganizationPath = "/admin/v1/orgs/default"

var errPairedFixtureGatewayStarting = errors.New("fictional provider gateway is starting")

type pairedFixtureUsers struct {
	Run          string              `json:"run"`
	Issuer       string              `json:"issuer"`
	Organization string              `json:"org"`
	Users        []pairedFixtureUser `json:"users"`
}

type pairedFixtureUser struct {
	ID      string    `json:"id"`
	Created time.Time `json:"creation"`
	Subject string    `json:"subject"`
}

type pairedFixtureProvider struct {
	client   *http.Client
	endpoint string
	issuer   string
	token    string
	password string
}

// The source container must already serve the fixed fixture host. A dedicated
// CA and the run's expected organization are checked before provisioning.
func newPairedFixtureProvider(run, directory string) (pairedFixtureProvider, error) {
	if !digits.MatchString(run) || !filepath.IsAbs(directory) {
		return pairedFixtureProvider{}, errRefused
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return pairedFixtureProvider{}, errRefused
	}
	defer func() { _ = root.Close() }()

	ca, caErr := pairedFixtureSeedFile(root, "source-ca.crt")
	token, tokenErr := pairedFixtureSeedFile(root, "source-owner.pat")
	password, passwordErr := pairedFixtureSeedFile(root, "source-user-password")
	certs := x509.NewCertPool()
	if caErr != nil || tokenErr != nil || passwordErr != nil || !certs.AppendCertsFromPEM([]byte(ca)) ||
		len(token) < 16 || len(token) > 4096 || strings.ContainsAny(token, " \t\r\n\x00") ||
		len(password) < 20 || len(password) > 200 || strings.ContainsAny(password, "\r\n\x00") {
		return pairedFixtureProvider{}, errRefused
	}
	host := pairedFixtureHost(pairedIdentityServiceName, run)
	issuer := "https://" + host
	return pairedFixtureProvider{
		client: &http.Client{
			Transport:     &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: certs, ServerName: host}},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		endpoint: issuer, issuer: issuer, token: token, password: password,
	}, nil
}

func pairedFixtureHost(service, run string) string {
	return service + "." + pairedRestoreNamespace + run + ".svc.cluster.local"
}

func pairedFixtureSeedFile(root *os.Root, name string) (string, error) {
	raw, err := pairedFixtureSeedBytes(root, name)
	return strings.TrimSpace(string(raw)), err
}

func pairedFixtureSeedBytes(root *os.Root, name string) ([]byte, error) {
	file, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, errRefused
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	const limit = 16 << 10
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return nil, errRefused
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || len(data) > limit {
		return nil, errRefused
	}
	return data, nil
}

func (p pairedFixtureProvider) seed(ctx context.Context, run string) (pairedFixtureUsers, error) {
	org, err := p.authorizedOrganization(ctx, run)
	if err != nil {
		return pairedFixtureUsers{}, err
	}
	result := pairedFixtureUsers{Run: run, Issuer: p.issuer, Organization: org}
	for _, name := range []string{"fictional-delete", "fictional-control"} {
		user, err := p.createUser(ctx, org, name)
		if err != nil || len(result.Users) == 1 && user.ID == result.Users[0].ID {
			return pairedFixtureUsers{}, refusal{"fictional-user"}
		}
		if err := p.provePassword(ctx, org, user.ID); err != nil {
			return pairedFixtureUsers{}, refusal{"fictional-session"}
		}
		result.Users = append(result.Users, user)
	}
	return result, nil
}

func (p pairedFixtureProvider) authorizedOrganization(ctx context.Context, run string) (string, error) {
	if !digits.MatchString(run) || p.issuer != "https://"+pairedFixtureHost(pairedIdentityServiceName, run) {
		return "", refusal{"fixture-issuer"}
	}
	discovery, err := p.request(ctx, http.MethodGet, "/.well-known/openid-configuration", "", nil)
	if err != nil || str(discovery, "issuer") != p.issuer {
		return "", refusal{"fixture-issuer"}
	}
	org, err := p.organization(ctx, run)
	if err != nil {
		return "", refusal{"fictional-organization"}
	}
	return org, nil
}

// ZITADEL's native readiness can pass before its internal gRPC gateway finishes
// reconnecting. Wait only for this read-only check, never retry account writes.
func (p pairedFixtureProvider) organization(ctx context.Context, run string) (string, error) {
	bounded, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	poll := time.NewTicker(time.Second)
	defer poll.Stop()
	for {
		result, err := p.request(bounded, http.MethodGet, pairedFixtureOrganizationPath, "", nil)
		if !errors.Is(err, errPairedFixtureGatewayStarting) {
			id := str(result, "org", "id")
			if err != nil || !digits.MatchString(id) || str(result, "org", "name") != "Paired restore fixture "+run {
				return "", errRefused
			}
			return id, nil
		}
		select {
		case <-poll.C:
		case <-bounded.Done():
			return "", errRefused
		}
	}
}

func (p pairedFixtureProvider) createUser(ctx context.Context, org, username string) (pairedFixtureUser, error) {
	result, err := p.request(ctx, http.MethodPost, "/v2/users/human", org, object{
		"username": username, "organization": object{"orgId": org},
		"profile":  object{"givenName": "Fictional", "familyName": "Customer"},
		"email":    object{"email": username + "@example.test", "isVerified": true},
		"password": object{"password": p.password, "changeRequired": false},
	})
	id := str(result, "userId")
	if err != nil || !digits.MatchString(id) {
		return pairedFixtureUser{}, errRefused
	}
	user, err := p.request(ctx, http.MethodGet, "/v2/users/"+id, org, nil)
	created, dateErr := time.Parse(time.RFC3339Nano, str(user, "user", "details", "creationDate"))
	if err != nil || dateErr != nil || created.IsZero() || str(user, "user", "details", "resourceOwner") != org {
		return pairedFixtureUser{}, errRefused
	}
	return pairedFixtureUser{ID: id, Created: created, Subject: pairedFixtureSubject(id)}, nil
}

// Dex's persisted subject is the protobuf user ID and connector ID pair.
func pairedFixtureSubject(id string) string {
	const connector = "customer-zitadel"
	subject := []byte{10, byte(len(id))}
	subject = append(subject, id...)
	subject = append(subject, 18, byte(len(connector)))
	subject = append(subject, connector...)
	return base64.RawURLEncoding.EncodeToString(subject)
}

func (p pairedFixtureProvider) provePassword(ctx context.Context, org, id string) error {
	session, err := p.request(ctx, http.MethodPost, "/v2/sessions", org, object{
		"checks": object{"user": object{"userId": id}, "password": object{"password": p.password}}, "lifetime": "120s",
	})
	sessionID := str(session, "sessionId")
	if err != nil || !digits.MatchString(sessionID) {
		return errRefused
	}
	path := "/v2/sessions/" + sessionID
	proof, getErr := p.request(ctx, http.MethodGet, path, org, nil)
	_, closeErr := p.request(ctx, http.MethodDelete, path, org, nil)
	verified, dateErr := time.Parse(time.RFC3339Nano, str(proof, "session", "factors", "password", "verifiedAt"))
	if str(session, "sessionToken") == "" || getErr != nil || closeErr != nil || dateErr != nil || verified.IsZero() ||
		str(proof, "session", "factors", "user", "id") != id {
		return errRefused
	}
	return nil
}

func (p pairedFixtureProvider) request(ctx context.Context, method, path, org string, body object) (object, error) {
	var data []byte
	if body != nil {
		var err error
		data, err = json.Marshal(body)
		if err != nil {
			return nil, errRefused
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, p.endpoint+path, bytes.NewReader(data))
	if err != nil {
		return nil, errRefused
	}
	req.Host = strings.TrimPrefix(p.issuer, "https://")
	if path != "/.well-known/openid-configuration" {
		req.Header.Set("Authorization", "Bearer "+p.token)
	}
	if org != "" {
		req.Header.Set("x-zitadel-orgid", org)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if strings.HasPrefix(path, "/zitadel.") {
		req.Header.Set("Connect-Protocol-Version", "1")
	}
	res, err := p.client.Do(req)
	if err != nil {
		return nil, errRefused
	}
	defer func() { _ = res.Body.Close() }()
	if method == http.MethodGet && (path == pairedFixtureOrganizationPath || path == pairedFixtureBootstrapActor) &&
		res.StatusCode == http.StatusServiceUnavailable {
		return nil, errPairedFixtureGatewayStarting
	}
	if method == http.MethodGet && path == pairedFixtureBootstrapActor && res.StatusCode == http.StatusUnauthorized {
		return nil, errPairedFixtureCredentialRejected
	}
	if method == http.MethodGet && strings.HasPrefix(path, pairedFixtureActionTargets+"/") &&
		res.StatusCode == http.StatusForbidden {
		return nil, errPairedFixtureActionForbidden
	}
	if res.StatusCode == http.StatusNotFound && method == http.MethodPost &&
		(path == pairedFixtureReadProject || path == pairedFixtureReadOIDCApp) {
		return nil, errPairedFixtureProjectionStarting
	}
	if res.StatusCode < http.StatusOK || res.StatusCode >= http.StatusMultipleChoices {
		return nil, errRefused
	}
	const limit = 64 << 10
	raw, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	var result object
	if err != nil || len(raw) > limit || len(raw) != 0 && json.Unmarshal(raw, &result) != nil {
		return nil, errRefused
	}
	return result, nil
}
