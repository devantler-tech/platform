package main

import (
	"context"
	"errors"
	"net/http"
	"time"
)

const pairedFixtureBootstrapActor = "/auth/v1/users/me"

var errPairedFixtureCredentialRejected = errors.New("provider refused the fictional bootstrap credential")

func (p pairedFixtureProvider) retireBootstrap(ctx context.Context, run string) error {
	org, id, err := p.fixtureBootstrapActor(ctx, run)
	if err != nil {
		return err
	}
	// The initial machine has no purpose in a restored fixture. Remove only
	// that exact machine, while its sole temporary credential still works.
	if _, err := p.request(ctx, http.MethodDelete, "/v2/users/"+id, org, nil); err != nil {
		return refusal{"fictional-bootstrap-removal"}
	}
	return p.verifyBootstrapRejected(ctx, org)
}

func (p pairedFixtureProvider) fixtureBootstrapActor(ctx context.Context, run string) (string, string, error) {
	org, err := p.authorizedOrganization(ctx, run)
	if err != nil {
		return "", "", err
	}
	caller, err := p.request(ctx, http.MethodGet, pairedFixtureBootstrapActor, org, nil)
	id := str(caller, "user", "id")
	if err != nil || !digits.MatchString(id) || str(caller, "user", "userName") != "fixture-bootstrap" ||
		str(caller, "user", "machine", "name") != "Fixture bootstrap" || str(caller, "user", "details", "resourceOwner") != org {
		return "", "", refusal{"fictional-bootstrap-identity"}
	}
	return org, id, nil
}

func (p pairedFixtureProvider) verifyBootstrapRejected(ctx context.Context, org string) error {
	bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	poll := time.NewTicker(250 * time.Millisecond)
	defer poll.Stop()
	for {
		_, err := p.request(bounded, http.MethodGet, pairedFixtureBootstrapActor, org, nil)
		switch {
		case errors.Is(err, errPairedFixtureCredentialRejected):
			return nil
		case err != nil && !errors.Is(err, errPairedFixtureGatewayStarting):
			return refusal{"fictional-bootstrap-verify"}
		}
		select {
		case <-poll.C:
		case <-bounded.Done():
			return refusal{"fictional-bootstrap-verify"}
		}
	}
}
