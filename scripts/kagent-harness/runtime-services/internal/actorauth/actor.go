package actorauth

import (
	"context"
	"strings"

	apiv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/api/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

// Resolver resolves a kagent Actor token to the Agent and Session bound to it.
type Resolver interface {
	ResolveAgentIdentity(context.Context, *apiv1.ResolveAgentIdentityRequest, ...grpc.CallOption) (*apiv1.ResolveAgentIdentityResponse, error)
}

// Binding identifies one deployed Agent revision allowed to use a service.
type Binding struct {
	Namespace string `json:"namespace"`
	Agent     string `json:"agent"`
	UID       string `json:"uid"`
	Revision  string `json:"revision"`
}

// Valid reports whether the binding specifies every required identity field.
func (b Binding) Valid() bool {
	return b.Namespace != "" && b.Agent != "" && b.UID != "" && b.Revision != ""
}

// Matches reports whether a Session belongs to this Agent and runtime revision.
func (b Binding) Matches(identity *apiv1.ResolveAgentIdentityResponse) bool {
	agent := identity.GetAgent()
	return b.Valid() && identity.GetSessionId() != "" &&
		agent.GetNamespace() == b.Namespace && agent.GetName() == b.Agent &&
		agent.GetUid() == b.UID && identity.GetRuntimeRevision() == b.Revision
}

// Resolve returns the controller identity only after independent verification of the Actor token.
func Resolve(ctx context.Context, resolver Resolver, verify Verifier, token string) *apiv1.ResolveAgentIdentityResponse {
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
