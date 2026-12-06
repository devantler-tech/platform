package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"testing"

	"github.com/devantler-tech/platform/kagent-runtime-services/internal/actorauth"
	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	apiv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/api/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

const fixtureExecutionID = "019a4620-b570-4f70-8ca9-c4f3e51a0ce1"

func actorTokenFixture(t *testing.T, audiences ...string) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: key}, nil)
	if err != nil {
		t.Fatal(err)
	}
	token, err := jwt.Signed(signer).Claims(jwt.Claims{Audience: jwt.Audience(audiences)}).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func fixtureIdentity(binding actorauth.Binding, session string) *apiv1.ResolveAgentIdentityResponse {
	return &apiv1.ResolveAgentIdentityResponse{
		Agent:     &apiv1.AgentIdentity{Namespace: binding.Namespace, Name: binding.Agent, Uid: binding.UID},
		SessionId: session, RuntimeRevision: binding.Revision,
	}
}

type fixtureActorResolver map[string]*apiv1.ResolveAgentIdentityResponse

func (f fixtureActorResolver) ResolveAgentIdentity(ctx context.Context, _ *apiv1.ResolveAgentIdentityRequest, _ ...grpc.CallOption) (*apiv1.ResolveAgentIdentityResponse, error) {
	outgoing, _ := metadata.FromOutgoingContext(ctx)
	auth := outgoing.Get("authorization")
	if len(auth) == 1 {
		for token, actor := range f {
			if auth[0] == "Bearer "+token {
				return actor, nil
			}
		}
	}
	return nil, errors.New("unverified fixture Actor")
}

type fixtureSchedule struct {
	t        *testing.T
	response *apiv1.ListScheduledRunExecutionsResponse
}

func (f *fixtureSchedule) ListScheduledRunExecutions(ctx context.Context, request *apiv1.ListScheduledRunExecutionsRequest, _ ...grpc.CallOption) (*apiv1.ListScheduledRunExecutionsResponse, error) {
	headers, _ := metadata.FromOutgoingContext(ctx)
	if len(headers.Get("authorization")) > 0 {
		f.t.Error("Actor credential reached the schedule reader")
	}
	if request.GetScheduledRunId() != "scheduled-only" || request.GetPage().GetLimit() < 1 {
		f.t.Error("reader queried beyond its allowed schedule")
	}
	return f.response, nil
}
