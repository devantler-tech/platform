package main

import (
	"context"
	"strings"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	apiv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/api/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

type actorResolver interface {
	ResolveAgentIdentity(context.Context, *apiv1.ResolveAgentIdentityRequest, ...grpc.CallOption) (*apiv1.ResolveAgentIdentityResponse, error)
}

type actorBinding struct {
	namespace, agent, uid, revision string
}

func (b actorBinding) valid() bool {
	return b.namespace != "" && b.agent != "" && b.uid != "" && b.revision != ""
}

func (b actorBinding) matches(identity *apiv1.ResolveAgentIdentityResponse) bool {
	agent := identity.GetAgent()
	return b.valid() && identity.GetSessionId() != "" &&
		agent.GetNamespace() == b.namespace && agent.GetName() == b.agent &&
		agent.GetUid() == b.uid && identity.GetRuntimeRevision() == b.revision
}

func resolveActor(ctx context.Context, resolver actorResolver, token, audience string) *apiv1.ResolveAgentIdentityResponse {
	if token == "" || len(token) > 128<<10 || strings.ContainsAny(token, " \t\r\n\x00") {
		return nil
	}
	actorContext := metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer "+token))
	identity, err := resolver.ResolveAgentIdentity(actorContext, &apiv1.ResolveAgentIdentityRequest{})
	if err != nil || identity.GetSessionId() == "" || identity.GetRuntimeRevision() == "" {
		return nil
	}
	// The TLS-authenticated controller has verified this exact token's
	// signature, issuer, lookup audience, and time claims.
	parsed, err := jwt.ParseSigned(token, []jose.SignatureAlgorithm{jose.ES256})
	var claims jwt.Claims
	if err != nil || parsed.UnsafeClaimsWithoutVerification(&claims) != nil || !claims.Audience.Contains(audience) {
		return nil
	}
	return identity
}
