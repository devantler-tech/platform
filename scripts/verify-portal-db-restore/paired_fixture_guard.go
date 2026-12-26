package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"
)

const (
	pairedFixtureGuardService  = "guard-restore"
	pairedFixtureActionTargets = "/v2/actions/targets"
)

var errPairedFixtureActionForbidden = errors.New("provider refused instance action authority")

type pairedFixtureGuardRegistration struct {
	TargetID string `json:"targetId"`
	Endpoint string `json:"endpoint"`
}

type pairedFixtureGuardReader struct {
	Issuer       string                         `json:"issuer"`
	Organization string                         `json:"customerOrganization"`
	Instance     string                         `json:"instance"`
	SigningKey   string                         `json:"signingKey"`
	ReaderToken  string                         `json:"readerToken"`
	Registration pairedFixtureGuardRegistration `json:"registration"`
}

type pairedFixtureGuardWriter struct {
	ControlID string `json:"controlId"`
	Token     string `json:"token"`
}

type pairedFixtureGuardAuthorities struct {
	Reader pairedFixtureGuardReader `json:"reader"`
	Writer pairedFixtureGuardWriter `json:"writer"`
}

func pairedFixtureGuardEndpoint(run string) string {
	return "https://" + pairedFixtureHost(pairedFixtureGuardService, run) + "/check"
}

func readPairedFixtureArchiveUsers(root *os.Root, receipt pairedFixtureSourceReceipt) (pairedFixtureUsers, error) {
	raw, err := pairedFixtureSeedBytes(root, "users.json")
	if err != nil || pairedPolicyDigest(raw) != receipt.UsersSHA256 {
		return pairedFixtureUsers{}, refusal{"fixture-user-authority"}
	}
	users, err := readPairedFixtureUsers(receipt.Run, bytes.NewReader(raw))
	if err != nil {
		return pairedFixtureUsers{}, refusal{"fixture-user-authority"}
	}
	return users, nil
}

func (p pairedFixtureProvider) provisionGrantGuard(ctx context.Context, run, instance, expectedOrg, control string) (pairedFixtureGuardAuthorities, error) {
	if !digits.MatchString(instance) || !digits.MatchString(control) {
		return pairedFixtureGuardAuthorities{}, refusal{"fixture-guard-scope"}
	}
	org, bootstrapID, err := p.fixtureBootstrapActor(ctx, run)
	if err != nil || org != expectedOrg || control == bootstrapID {
		return pairedFixtureGuardAuthorities{}, refusal{"fixture-guard-bootstrap"}
	}
	target, err := p.registerFixtureGuard(ctx, run, org)
	if err != nil {
		return pairedFixtureGuardAuthorities{}, err
	}
	_, reader, err := p.mintFixtureGuardToken(ctx, org, "fixture-removal-reader", "/admin/v1/members", "IAM_OWNER_VIEWER")
	if err != nil || reader == p.token {
		return pairedFixtureGuardAuthorities{}, refusal{"fixture-guard-reader"}
	}
	writerID, writer, err := p.mintFixtureGuardToken(ctx, org, "fixture-removal-writer", "/management/v1/orgs/me/members", "ORG_USER_MANAGER")
	if err != nil || writer == reader || writer == p.token || writerID == control {
		return pairedFixtureGuardAuthorities{}, refusal{"fixture-guard-writer"}
	}
	if !p.verifyFixtureWriterScope(ctx, writer, org, control, target.Registration.TargetID) {
		return pairedFixtureGuardAuthorities{}, refusal{"fixture-guard-writer-scope"}
	}
	if err := p.installFixtureGuardExecutions(ctx, org, target.Registration.TargetID); err != nil {
		return pairedFixtureGuardAuthorities{}, err
	}
	target.Issuer, target.Organization, target.Instance, target.ReaderToken = p.issuer, org, instance, reader
	// The portal proves that an account is gone by a search that must still find
	// the removal service's own machine account.
	return pairedFixtureGuardAuthorities{Reader: target, Writer: pairedFixtureGuardWriter{ControlID: writerID, Token: writer}}, nil
}

func readPairedFixtureGuard(root *os.Root, users pairedFixtureUsers, digest string) (pairedFixtureGuardAuthorities, error) {
	if len(users.Users) != 2 {
		return pairedFixtureGuardAuthorities{}, refusal{"fixture-user-authority"}
	}
	data, err := pairedFixtureSeedBytes(root, "guard-authorities.json")
	var authorities pairedFixtureGuardAuthorities
	if err != nil || pairedPolicyDigest(data) != digest || !readPairedRestoreInput(bytes.NewReader(data), &authorities) {
		return pairedFixtureGuardAuthorities{}, refusal{"fixture-guard-authority"}
	}
	reader, writer := authorities.Reader, authorities.Writer
	if reader.Issuer != users.Issuer || reader.Organization != users.Organization || !digits.MatchString(writer.ControlID) ||
		writer.ControlID == users.Users[0].ID || writer.ControlID == users.Users[1].ID ||
		!digits.MatchString(reader.Instance) || !digits.MatchString(reader.Registration.TargetID) ||
		reader.Registration.Endpoint != pairedFixtureGuardEndpoint(users.Run) ||
		!validFixtureGuardCredential(reader.SigningKey) || !validFixtureGuardCredential(reader.ReaderToken) ||
		!validFixtureGuardCredential(writer.Token) || reader.ReaderToken == writer.Token {
		return pairedFixtureGuardAuthorities{}, refusal{"fixture-guard-scope"}
	}
	return authorities, nil
}

func (p pairedFixtureProvider) registerFixtureGuard(ctx context.Context, run, org string) (pairedFixtureGuardReader, error) {
	endpoint := pairedFixtureGuardEndpoint(run)
	created, err := p.request(ctx, http.MethodPost, pairedFixtureActionTargets, org, object{
		"name": "Held recovery fixture guard", "endpoint": endpoint, "timeout": "5s",
		"restWebhook": object{"interruptOnError": true},
	})
	id, key := str(created, "id"), str(created, "signingKey")
	if err != nil || !digits.MatchString(id) || !validFixtureGuardCredential(key) {
		return pairedFixtureGuardReader{}, refusal{"fixture-guard-target"}
	}
	return pairedFixtureGuardReader{SigningKey: key, Registration: pairedFixtureGuardRegistration{TargetID: id, Endpoint: endpoint}}, nil
}

func (p pairedFixtureProvider) mintFixtureGuardToken(ctx context.Context, org, name, membership, role string) (string, string, error) {
	created, err := p.request(ctx, http.MethodPost, "/management/v1/users/machine", org, object{"userName": name, "name": name})
	user := str(created, "userId")
	if err != nil || !digits.MatchString(user) {
		return "", "", errRefused
	}
	if _, err := p.request(ctx, http.MethodPost, membership, org, object{"userId": user, "roles": []string{role}}); err != nil {
		return "", "", errRefused
	}
	expires := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	minted, err := p.request(ctx, http.MethodPost, "/management/v1/users/"+user+"/pats", org, object{"expirationDate": expires})
	token := str(minted, "token")
	if err != nil || !validFixtureGuardCredential(token) {
		return "", "", errRefused
	}
	return user, token, nil
}

func validFixtureGuardCredential(credential string) bool {
	return len(credential) >= 16 && len(credential) <= 4096 && !strings.ContainsAny(credential, " \t\r\n\x00")
}

func (p pairedFixtureProvider) verifyFixtureWriterScope(ctx context.Context, token, org, customer, target string) bool {
	p.token = token
	account, err := p.request(ctx, http.MethodGet, "/v2/users/"+customer, org, nil)
	if err != nil || str(account, "user", "userId") != customer || str(account, "user", "details", "resourceOwner") != org {
		return false
	}
	_, err = p.request(ctx, http.MethodGet, pairedFixtureActionTargets+"/"+target, org, nil)
	return errors.Is(err, errPairedFixtureActionForbidden)
}

func (p pairedFixtureProvider) installFixtureGuardExecutions(ctx context.Context, org, target string) error {
	for _, method := range pairedFixtureGuardedMethods {
		if _, err := p.request(ctx, http.MethodPut, "/v2/actions/executions", org, object{
			"condition": object{"request": object{"method": method}}, "targets": []string{target},
		}); err != nil {
			return refusal{"fixture-guard-execution"}
		}
	}
	return nil
}
