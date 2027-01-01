// Added only to a disposable copy of the pinned Business Site server.
package identity

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"slices"
	"testing"
	"time"
)

func TestPlatformClientWorkIdentity(t *testing.T) {
	raw, err := os.ReadFile(os.Getenv("CLIENT_WORK_PROFILE"))
	if err != nil {
		t.Fatal(err)
	}
	var profile struct {
		Issuer, Audience, Subject, ProofFile, Origin string
		ProofLifetimeSeconds                         int64
		Grants                                       []string
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&profile) != nil || decoder.Decode(new(any)) != io.EOF {
		t.Fatal("expected only the reviewed profile fields")
	}
	if profile.Issuer != "urn:devantler-tech:client-work" || profile.Subject != "client-turn" ||
		profile.Audience != "urn:devantler-tech:portal:work" || profile.ProofLifetimeSeconds != 120 ||
		profile.ProofFile != "/run/client-work/proof" || profile.Origin != "https://portal.devantler.tech" ||
		!slices.Equal(profile.Grants, []string{workerClaimAction, workerCurrentAction, workerRenewAction, workerReleaseAction}) {
		t.Fatal("unexpected client worker profile")
	}

	// Generate only a disposable signing pair with the server's own fixture.
	worker := newWorkerPolicyFixture(t, profile.Subject, profile.Grants...)
	worker.entry.Issuer, worker.entry.Audience = profile.Issuer, profile.Audience
	issued := time.Now().Unix()
	proof := worker.token(t, map[string]any{"iat": issued, "exp": issued + profile.ProofLifetimeSeconds})
	load := func(setting string) *workerAccess {
		a, err := parseWorkers(workerFixtureBroker, workerFixtureBrowser, setting)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	ctx := t.Context()
	all := load(worker.policy(t))
	p, err := all.verify(ctx, proof)
	if err != nil || all.allowed(ctx, p, "portal.view") || all.allowed(ctx, p, "invitations.create") {
		t.Fatal("worker proof failed or gained administrative authority")
	}
	for i, action := range profile.Grants {
		worker.entry.Grants = slices.Delete(slices.Clone(profile.Grants), i, i+1)
		if !all.allowed(ctx, p, action) || load(worker.policy(t)).allowed(ctx, p, action) {
			t.Fatalf("%s did not depend on its own grant", action)
		}
	}
	if _, err := load("[]").verify(ctx, proof); err != ErrDenied {
		t.Fatal("removing the registration left its unexpired proof usable")
	}
}
