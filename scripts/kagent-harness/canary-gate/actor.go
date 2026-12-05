package main

import (
	"context"
	"strings"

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

func resolveActor(ctx context.Context, resolver actorResolver, verify actorTokenVerifier, token string) *apiv1.ResolveAgentIdentityResponse {
	if token == "" || len(token) > 128<<10 || strings.ContainsAny(token, " \t\r\n\x00") {
		return nil
	}
	actorContext := metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer "+token))
	identity, err := resolver.ResolveAgentIdentity(actorContext, &apiv1.ResolveAgentIdentityRequest{})
	if err != nil || identity.GetSessionId() == "" || identity.GetRuntimeRevision() == "" {
		return nil
	}
	// Only tokens accepted by the controller reach the second verifier.
	// It verifies the signature and the gate's audience independently.
	if !verify(ctx, token) {
		return nil
	}
	return identity
}
